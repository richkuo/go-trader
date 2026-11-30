import math
import re
import statistics
import sys
from typing import Optional

from backtester import RESTING_TP_TIER_CLOSES, RESTING_TP_UNSUPPORTED_CLOSE

DRIFT_SUMMARY_SCHEMA_VERSION = 1
LABELS = ("no_trades", "consistent", "drift", "refused", "unverified", "incomplete", "summary_incomplete")

PAPER_FUNDING_ORDER_PREFIX = "paper_funding:"
QUOTE_FUNDING_DETAILS_SUFFIX = "(quote owner)"

EXIT_CLASS_STOP = "stop"
EXIT_CLASS_TIER = "take_profit_tier"
EXIT_CLASS_SIGNAL = "signal"
EXIT_CLASS_CLOSE_EVALUATOR = "close_evaluator"
EXIT_CLASS_FORCED = "forced"

TIER_EVALUATOR_NAMES = tuple(RESTING_TP_TIER_CLOSES) + (RESTING_TP_UNSUPPORTED_CLOSE,)
HL_SYNC_TP_FILL = re.compile(r"^hl_sync_tp[0-9]+_fill$")
BOOKED_STOP_REASONS = frozenset({
    "stop_loss", "hl_sync_stop_loss", "liquidation_clamp_sl_immediate", "manual_close_rearm_sl_immediate",
    "post_tp_stop_loss_immediate", "protection_sync_sl_immediate", "stop_loss_atr_immediate",
    "stop_loss_immediate", "stop_loss_pct_immediate", "trailing_stop_loss_immediate",
    "trailing_stop_loss_paper", "stop_loss_atr_paper", "stop_loss_pct_paper",
})
BOOKED_FORCED_REASONS = frozenset({"circuit_breaker", "kill_switch"})
BOOKED_SIGNAL_PATH_CLASSES = (EXIT_CLASS_SIGNAL, EXIT_CLASS_CLOSE_EVALUATOR, EXIT_CLASS_TIER)
SIMULATED_STOP_REASONS = frozenset({"sl", "signal_sl"})
SIMULATED_SIGNAL_REASONS = frozenset({"signal", "column_close_fraction"})

EXIT_CLASS_TABLE = {
    "booked": {
        "stop": sorted(BOOKED_STOP_REASONS),
        "take_profit_tier": ["<tier evaluator name>[:...]", "hl_sync_tp<N>_fill"],
        "forced": sorted(BOOKED_FORCED_REASONS),
        "signal|close_evaluator|take_profit_tier": ["signal"],
    },
    "simulated": {
        "stop": sorted(SIMULATED_STOP_REASONS),
        "take_profit_tier": list(TIER_EVALUATOR_NAMES),
        "signal": sorted(SIMULATED_SIGNAL_REASONS),
        "close_evaluator": ["<a configured close evaluator name that is not a tier evaluator>"],
    },
    "rule": "a booked reason maps to a set of classes and a simulated reason to one class; the pair agrees when the "
            "simulated class is in the booked set. Booked 'signal' is the live signal execution path, which books "
            "strategy signal closes and close-evaluator closes alike, so it accepts any of those simulated classes. "
            "An absent reason is unavailable and an unmapped reason is unclassified; both leave the denominator.",
}

EXECUTION_SPLIT_REASONS = ("time_not_aligned", "side_unknown", "side_mismatch", "raw_price_unavailable",
                           "price_not_finite")

PRICE_MEDIAN_SAMPLE = ("the execution_price components whose split status is available: time-aligned, with equal "
                       "known sides, finite booked and effective prices and a positive finite simulated raw price")

METRIC_FEE = "fee_cost_difference_usd"
METRIC_FUNDING = "funding_cash_difference_usd"
METRIC_EXECUTION = "execution_residual_usd"
SCOPE_GAP_RULES = {
    "legacy_fee_embedded": "a legacy close holds its exchange fee inside its unclassified amount, so the booked fee "
                           "total leaves that fee out while the simulated fee total keeps it",
    "funding_row_amount_ambiguous": "a funding row whose amounts disagree moves its whole delta, fee and funding "
                                    "included, into its unclassified amount, so the booked fee and funding totals "
                                    "leave it out while the simulated totals keep theirs",
    "row_amount_unavailable": "a row without a finite fee or realized PnL moves its whole delta into its "
                              "unclassified amount, so its fee and any funding cannot be split from it",
}


def _scope_gap_metrics(label: str, kind) -> tuple:
    if label == "legacy_fee_embedded":
        return (METRIC_FEE, METRIC_EXECUTION)
    if label == "funding_row_amount_ambiguous":
        return (METRIC_FEE, METRIC_FUNDING, METRIC_EXECUTION)
    if label == "row_amount_unavailable":
        if kind == "funding":
            return (METRIC_FEE, METRIC_FUNDING, METRIC_EXECUTION)
        return (METRIC_FEE, METRIC_EXECUTION)
    return ()


def booked_scope_gaps(in_records: list, booked_terms: dict) -> tuple:
    groups = {}
    for r in in_records:
        t = booked_terms[r["event_key"]]
        affected = _scope_gap_metrics(t["label"], r["kind"])
        if not affected:
            continue
        g = groups.setdefault(t["label"], {"label": t["label"], "rows": 0, "amounts": [], "event_keys": [],
                                           "metrics": set()})
        g["rows"] += 1
        g["amounts"].append(t["x"])
        g["event_keys"].append(r["event_key"])
        g["metrics"].update(affected)
    gaps, reasons = [], {}
    for label in sorted(groups):
        g = groups[label]
        metrics = sorted(g["metrics"])
        gaps.append({"label": label, "rows": g["rows"], "amount_usd": math.fsum(g["amounts"]),
                     "event_keys": sorted(g["event_keys"]), "metrics": metrics, "rule": SCOPE_GAP_RULES[label]})
        for m in metrics:
            reasons.setdefault(m, []).append(label)
    return gaps, {m: sorted(v) for m, v in sorted(reasons.items())}


def _is_number(v) -> bool:
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)


def _sum_bound(values) -> float:
    values = list(values)
    return len(values) * sys.float_info.epsilon * math.fsum(abs(v) for v in values)


def _reason_name(reason) -> str:
    return str(reason or "").split(":", 1)[0]


def _ratio(num, den) -> Optional[float]:
    if not _is_number(num) or not _is_number(den) or den == 0:
        return None
    return num / den


def _stat(values: list, unit: str, method: str, fn) -> dict:
    return {"value": fn(values) if values else None, "samples": len(values), "unit": unit, "method": method}


def _median(values: list) -> float:
    return float(statistics.median(values))


def _p90_nearest_rank(values: list) -> float:
    ordered = sorted(values)
    return float(ordered[max(0, math.ceil(0.9 * len(ordered)) - 1)])


def classify_booked_row(r: dict) -> dict:
    delta = r["ledger_delta"]
    fee, rp = r["fee"], r["realized_pnl"]
    g = f = u = x = 0.0
    label = None
    if not _is_number(delta):
        return {"g": 0.0, "f": 0.0, "u": 0.0, "x": 0.0, "label": "ledger_delta_unavailable", "available": False}
    if not (_is_number(fee) and _is_number(rp)):
        x, label = delta, "row_amount_unavailable"
    elif r["kind"] == "funding":
        u, f = delta + fee, fee
        if abs(u - rp) > 4 * sys.float_info.epsilon * max(1.0, abs(delta) + abs(fee) + abs(rp)):
            g = f = u = 0.0
            x, label = delta, "funding_row_amount_ambiguous"
    elif r["pnl_gross"]:
        g, f = rp, fee
    elif r["is_close"]:
        x, label = delta, "legacy_fee_embedded"
    else:
        f = fee
    rest = delta - (g - f + u + x)
    if abs(rest) > 4 * sys.float_info.epsilon * max(1.0, abs(delta) + abs(g) + abs(f) + abs(u) + abs(x)):
        x += rest
        label = label or "row_accounting_residual"
    return {"g": g, "f": f, "u": u, "x": x, "label": label, "available": True}


def _simulated_terms(e: dict) -> dict:
    return {"g": e.get("gross_realized") or 0.0, "f": e.get("fee_charged") or 0.0, "u": e.get("funding_cash") or 0.0}


def _booked_funding_binding(ev: Optional[dict], position_id) -> Optional[str]:
    if ev is None or not position_id:
        return None
    oid = _evidence_value(ev, "exchange_order_id")
    details = _evidence_value(ev, "details")
    if isinstance(oid, str) and oid.startswith(PAPER_FUNDING_ORDER_PREFIX):
        return "paper_funding_order_id"
    if isinstance(details, str) and details.strip().endswith(QUOTE_FUNDING_DETAILS_SUFFIX):
        return "quote_owner_details"
    return None


def _evidence_value(ev: dict, field: str):
    item = ev.get(field)
    if not isinstance(item, dict) or item.get("status") != "available":
        return None
    return item.get("value")


def _signed_adverse_bps(price, benchmark, action) -> Optional[float]:
    if not (_is_number(price) and _is_number(benchmark)) or benchmark <= 0:
        return None
    sign = 1.0 if action == "buy" else (-1.0 if action == "sell" else None)
    if sign is None:
        return None
    return sign * (price - benchmark) / benchmark * 1e4 + 0.0


def _action(value) -> Optional[str]:
    a = str(value or "").strip().lower()
    return a if a in ("buy", "sell") else None


def execution_split(comp: dict, booked_rec: dict, sim_ev: dict) -> dict:
    b_action = _action(booked_rec.get("action"))
    s_action = _action(sim_ev.get("action"))
    b_px, eff, raw = booked_rec.get("price"), sim_ev.get("effective_price"), sim_ev.get("raw_price")
    out = {
        "booked_event_key": comp["booked_event_key"], "simulated_event_id": comp["simulated_event_id"],
        "component": "exit" if booked_rec.get("kind") == "close" else "entry",
        "booked_action": b_action, "simulated_action": s_action,
        "time_delta_seconds": comp.get("time_delta_seconds"), "time_aligned": bool(comp.get("time_ok")),
        "booked_price": b_px, "simulated_effective_price": eff, "simulated_raw_price": raw,
        "booked_minus_effective_usd": (b_px - eff) if _is_number(b_px) and _is_number(eff) else None,
        "booked_minus_raw_bps": None, "effective_minus_raw_bps": None, "booked_minus_effective_bps": None,
        "status": "unavailable", "reason": None,
    }
    if not comp.get("time_ok"):
        out["reason"] = "time_not_aligned"
    elif b_action is None or s_action is None:
        out["reason"] = "side_unknown"
    elif b_action != s_action:
        out["reason"] = "side_mismatch"
    elif not (_is_number(raw) and raw > 0):
        out["reason"] = "raw_price_unavailable"
    elif not (_is_number(b_px) and _is_number(eff)):
        out["reason"] = "price_not_finite"
    else:
        sign = 1.0 if b_action == "buy" else -1.0
        out.update(
            booked_minus_raw_bps=sign * (b_px - raw) / raw * 1e4 + 0.0,
            effective_minus_raw_bps=sign * (eff - raw) / raw * 1e4 + 0.0,
            booked_minus_effective_bps=sign * (b_px - eff) / raw * 1e4 + 0.0,
            status="available",
        )
    return out


def _booked_exit_classes(reason) -> Optional[tuple]:
    if reason is None or (isinstance(reason, str) and not reason.strip()):
        return None
    text = str(reason)
    if text == "signal":
        return BOOKED_SIGNAL_PATH_CLASSES
    if text in BOOKED_STOP_REASONS:
        return (EXIT_CLASS_STOP,)
    if text in BOOKED_FORCED_REASONS:
        return (EXIT_CLASS_FORCED,)
    if _reason_name(text) in TIER_EVALUATOR_NAMES or HL_SYNC_TP_FILL.match(text):
        return (EXIT_CLASS_TIER,)
    return ()


def _simulated_exit_class(reason, close_names: tuple) -> Optional[str]:
    name = _reason_name(reason)
    if not name:
        return None
    if name in SIMULATED_STOP_REASONS:
        return EXIT_CLASS_STOP
    if name in TIER_EVALUATOR_NAMES:
        return EXIT_CLASS_TIER
    if name in SIMULATED_SIGNAL_REASONS:
        return EXIT_CLASS_SIGNAL
    if name in close_names:
        return EXIT_CLASS_CLOSE_EVALUATOR
    return ""


def exit_agreement(matched: list, booked_positions: dict, sim_positions: dict, synthetic: list,
                   close_names: tuple, qty_tol: float) -> dict:
    terminal = {e.get("position_local_id") for e in synthetic if e.get("kind") == "terminal_liquidation"}
    rows, excluded = [], []
    for pair in matched:
        bp = booked_positions[pair["booked_position_id"]]
        sp = sim_positions[pair["simulated_position_id"]]
        ids = {"booked_position_id": bp["position_id"], "simulated_position_id": sp["position_local_id"]}
        b_closes = [e for e in bp["_events"] if e["relation"] == "in" and e["kind"] == "close"]
        s_closes = [e for e in sp["_events"] if e["kind"] == "close" and not e.get("synthetic")]
        if bp["crosses_interval_end"] or abs(bp["residual_qty"]) > qty_tol:
            excluded.append({**ids, "reason": "booked_partly_exited" if b_closes else "booked_open_at_interval_end"})
            continue
        if not b_closes:
            excluded.append({**ids, "reason": "booked_no_close_in_interval"})
            continue
        if sp["position_local_id"] in terminal:
            excluded.append({**ids, "reason": "simulated_final_close_synthetic"})
            continue
        if abs(sp["residual_qty"]) > qty_tol or not s_closes:
            excluded.append({**ids, "reason": "simulated_open_at_interval_end"})
            continue
        b_final = sorted(b_closes, key=lambda e: (e["ts"], e["event_key"]))[-1]
        s_final = sorted(s_closes, key=lambda e: e["seq"])[-1]
        b_classes = _booked_exit_classes(b_final["close_reason"])
        s_class = _simulated_exit_class(s_final.get("reason"), close_names)
        if b_classes is None or s_class is None:
            status = "unavailable"
        elif not b_classes or not s_class:
            status = "unclassified"
        else:
            status = "agreed" if s_class in b_classes else "disagreed"
        rows.append({**ids, "booked_event_key": b_final["event_key"], "booked_reason": b_final["close_reason"],
                     "booked_classes": list(b_classes) if b_classes else b_classes,
                     "simulated_event_id": s_final["event_id"], "simulated_reason": s_final.get("reason"),
                     "simulated_class": s_class, "status": status})
    eligible = len(rows)
    agreed = sum(1 for r in rows if r["status"] == "agreed")
    compared = sum(1 for r in rows if r["status"] in ("agreed", "disagreed"))
    return {
        "sample": "matched pairs whose booked position closed fully inside the interval and whose simulated final "
                  "close is a real, non-synthetic close",
        "class_table": EXIT_CLASS_TABLE,
        "pairs": rows,
        "excluded": excluded,
        "counts": {"matched_pairs": len(matched), "eligible": eligible, "compared": compared, "agreed": agreed,
                   "disagreed": compared - agreed,
                   "unavailable": sum(1 for r in rows if r["status"] == "unavailable"),
                   "unclassified": sum(1 for r in rows if r["status"] == "unclassified"),
                   "excluded": len(excluded)},
        "agreement_rate": _ratio(agreed, compared),
        "coverage": _ratio(compared, eligible),
    }


def _is_paper_partition(partition) -> bool:
    return partition == "paper" or (isinstance(partition, str) and partition.startswith("paper:"))


def pair_funding(matched: list, booked: dict, doc_events: dict, sim_funding: list, partition: str,
                 booked_terms: dict) -> dict:
    bound_b, unbound_b = {}, []
    for r in booked["funding_in"]:
        t = booked_terms[r["event_key"]]
        binding = _booked_funding_binding(doc_events.get(r["event_key"]), r["position_id"])
        if binding is None:
            unbound_b.append({"event_key": r["event_key"], "amount": t["u"]})
        else:
            bound_b.setdefault(r["position_id"], []).append({"event_key": r["event_key"], "amount": t["u"],
                                                            "binding": binding, "label": t["label"]})
    bound_s = {}
    for e in sim_funding:
        if e.get("position_local_id"):
            bound_s.setdefault(e["position_local_id"], []).append(e.get("funding_cash") or 0.0)
    zero_proven = _is_paper_partition(partition) and not unbound_b
    rows = []
    for pair in matched:
        b_rows = bound_b.get(pair["booked_position_id"], [])
        s_vals = bound_s.get(pair["simulated_position_id"], [])
        if any(x["label"] for x in b_rows):
            booked_val = None
            reason = "a producer-bound funding row of this position has an unclassified amount"
        elif b_rows:
            booked_val, reason = math.fsum(x["amount"] for x in b_rows), None
        elif zero_proven:
            booked_val, reason = 0.0, None
        elif not _is_paper_partition(partition):
            booked_val = None
            reason = "no producer-bound booked funding row for this position; outside paper zero is not proven"
        else:
            booked_val = None
            reason = ("no producer-bound booked funding row for this position, and an unbound in-interval funding "
                      "row exists, so zero is not proven")
        sim_val = math.fsum(s_vals)
        rows.append({"booked_position_id": pair["booked_position_id"],
                     "simulated_position_id": pair["simulated_position_id"],
                     "booked": booked_val, "booked_rows": [x["event_key"] for x in b_rows],
                     "simulated": sim_val, "simulated_events": len(s_vals),
                     "difference": (booked_val - sim_val) if booked_val is not None else None,
                     "booked_reason": reason})
    b_total = math.fsum(booked_terms[r["event_key"]]["u"] for r in booked["funding_in"])
    s_total = math.fsum(e.get("funding_cash") or 0.0 for e in sim_funding)
    b_pairs = math.fsum(r["booked"] for r in rows if r["booked"] is not None)
    s_pairs = math.fsum(r["simulated"] for r in rows)
    gap_rows = sorted(
        (r["event_key"], booked_terms[r["event_key"]]["label"]) for r in booked["funding_in"]
        if METRIC_FUNDING in _scope_gap_metrics(booked_terms[r["event_key"]]["label"], r["kind"]))
    gaps = [{"event_key": k, "label": label} for k, label in gap_rows]
    b_remainder = b_total - b_pairs
    if gaps:
        b_total = b_remainder = None
    return {
        "binding_rule": "a booked funding row is position-bound only by producer evidence: a position id plus an "
                        "exchange_order_id starting 'paper_funding:' or details ending '(quote owner)'; a simulated "
                        "funding event is bound by position_local_id; wallet orphan funding stays outside",
        "pairs": rows,
        "strategy_totals": {"booked": b_total, "simulated": s_total,
                            "difference": None if b_total is None else b_total - s_total},
        "unbound_remainder": {"booked": b_remainder, "simulated": s_total - s_pairs,
                              "booked_unbound_rows": [x["event_key"] for x in unbound_b]},
        "booked_scope_gaps": gaps,
        "booked_null_rule": "the booked strategy total, the difference and the booked unbound remainder are null "
                            "when an in-interval booked funding row is listed in booked_scope_gaps, because that "
                            "row's funding cannot be split from its unclassified amount while the simulated total "
                            "keeps its own funding",
        "zero_proven_for_unbound_pairs": zero_proven,
        "wallet_orphan_funding": "excluded",
    }


def reconcile(booked: dict, matched: list, unmatched_b: list, unmatched_s: list, simulated: Optional[dict],
              sim_env: Optional[dict], net_difference, tol: dict, booked_terms: dict) -> dict:
    in_records = [r for r in booked["records"] if r["relation"] == "in"]
    pos_by_id = {p["position_id"]: p for p in booked["positions"]}
    b_group = {}
    for pair in matched:
        for k in pos_by_id[pair["booked_position_id"]]["in_interval_event_keys"]:
            b_group[k] = "matched"
    for u in unmatched_b:
        for k in u["event_keys"]:
            b_group[k] = "unmatched"
    totals = {"matched": [], "unmatched": [], "remaining": []}
    fees_b, fund_b, x_b, g_b = [], [], [], []
    unclassified = []
    for r in in_records:
        t = booked_terms[r["event_key"]]
        totals[b_group.get(r["event_key"], "remaining")].append(t["g"])
        g_b.append(t["g"])
        fees_b.append(t["f"])
        fund_b.append(t["u"])
        if t["x"] or t["label"]:
            x_b.append(t["x"])
            unclassified.append({"event_key": r["event_key"], "amount": t["x"], "label": t["label"]})
    totals["remaining"].extend(x_b)
    out = {
        "basis": "booked net and simulated net already include their own fees and funding; each contribution "
                 "below uses non-fee, non-funding amounts, the fee cost difference is subtracted once (a rebate "
                 "is a negative fee), the funding cash difference is added once, and descriptive slippage is not "
                 "a term",
        "identity": "net_difference = matched + unmatched + remaining - fee_cost_difference + "
                    "funding_cash_difference",
        "booked": {"non_fee_non_funding": math.fsum(g_b), "fees": math.fsum(fees_b), "funding": math.fsum(fund_b),
                   "unclassified": math.fsum(x_b)},
        "unclassified_components": unclassified,
        "simulated": None, "net_difference": None, "terms": None, "residual": None, "tolerance": None,
        "conserved": None, "status": "unavailable", "reason": "simulation_not_run",
    }
    if simulated is None or sim_env is None or not _is_number(net_difference):
        return out
    s_group = {}
    for pair in matched:
        s_group[pair["simulated_position_id"]] = "matched"
    for u in unmatched_s:
        s_group[u["simulated_position_id"]] = "unmatched"
    s_g = {"matched": [], "unmatched": [], "remaining": []}
    fees_s, fund_s, g_s = [], [], []
    seen = set()
    for e in sim_env["events"]:
        if e["kind"] == "terminal_liquidation":
            continue
        seen.add(e["event_id"])
        t = _simulated_terms(e)
        group = "remaining"
        if e["kind"] not in ("funding", "seed_inventory"):
            group = s_group.get(e["position_local_id"], "remaining")
        s_g[group].append(t["g"])
        g_s.append(t["g"])
        fees_s.append(t["f"])
        fund_s.append(t["u"])
    terms = {
        "matched": math.fsum(totals["matched"]) - math.fsum(s_g["matched"]),
        "unmatched": math.fsum(totals["unmatched"]) - math.fsum(s_g["unmatched"]),
        "remaining": math.fsum(totals["remaining"]) - math.fsum(s_g["remaining"]),
        "fee_cost_difference": math.fsum(fees_b) - math.fsum(fees_s),
        "funding_cash_difference": math.fsum(fund_b) - math.fsum(fund_s),
    }
    total = (terms["matched"] + terms["unmatched"] + terms["remaining"] - terms["fee_cost_difference"]
             + terms["funding_cash_difference"])
    residual = net_difference - total
    everything = [*g_b, *fees_b, *fund_b, *x_b, *g_s, *fees_s, *fund_s, net_difference]
    bound = _sum_bound(everything) + 1e-12
    tolerance = max(tol["money_absolute"], bound)
    out.update({
        "simulated": {"non_fee_non_funding": math.fsum(g_s), "fees": math.fsum(fees_s), "funding": math.fsum(fund_s),
                      "events": len(seen)},
        "net_difference": net_difference,
        "terms": terms,
        "remaining_includes": "booked ambiguous, unresolved, not-comparable and outside-interval rows, booked "
                              "unclassified amounts, simulated ambiguous positions and non-terminal synthetic events "
                              "such as seed_inventory",
        "residual": residual,
        "tolerance": {"value": tolerance, "money_absolute": tol["money_absolute"], "numerical_bound": bound},
        "conserved": abs(residual) <= tolerance,
        "status": "available",
        "reason": None,
    })
    return out


def build_drift_summary(*, doc: dict, booked: dict, simulated: Optional[dict], sim_env: Optional[dict],
                        matched: list, ambiguous: list, unmatched_b: list, unmatched_s: list,
                        strategy_totals: dict, conservation: dict, tol: dict, outcome: str, strict_success: bool,
                        mode: str, interval: dict, close_names: tuple, approximations: list) -> dict:
    doc_events = {e["event_key"]: e for e in doc["events"]}
    records = {r["event_key"]: r for r in booked["records"]}
    in_records = [r for r in booked["records"] if r["relation"] == "in"]
    booked_terms = {r["event_key"]: classify_booked_row(r) for r in in_records}
    net_difference = (strategy_totals.get("deltas") or {}).get("net")
    recon = reconcile(booked, matched, unmatched_b, unmatched_s, simulated, sim_env, net_difference, tol,
                      booked_terms)

    booked_positions = {p["position_id"]: p for p in booked["positions"]}
    sim_positions = {p["position_local_id"]: p for p in (simulated or {}).get("positions") or []}
    sim_events = {e["event_id"]: e for e in (sim_env or {}).get("events") or []}
    exits = exit_agreement(matched, booked_positions, sim_positions, (simulated or {}).get("synthetic") or [],
                           close_names, tol["quantity_absolute"]) if simulated is not None else None
    funding = pair_funding(matched, booked, doc_events, (simulated or {}).get("funding") or [],
                           doc["selection"]["partition"], booked_terms) if simulated is not None else None

    splits = []
    entry_times, entry_px, exit_px = [], [], []
    for pair in matched:
        for comp in pair["components"]:
            b, s = records[comp["booked_event_key"]], sim_events[comp["simulated_event_id"]]
            split = execution_split(comp, b, s)
            split["booked_position_id"] = pair["booked_position_id"]
            splits.append(split)
            diff = None
            if split["status"] == "available":
                diff = _signed_adverse_bps(b.get("price"), s.get("effective_price"), split["booked_action"])
            if split["component"] == "entry":
                if _is_number(comp.get("time_delta_seconds")):
                    entry_times.append(abs(comp["time_delta_seconds"]))
                if diff is not None:
                    entry_px.append(diff)
            elif diff is not None:
                exit_px.append(diff)

    comparable_b = [p for p in booked["positions"] if p["status"] == "comparable"]
    sim_count = len(sim_positions)
    population_den = max(len(comparable_b), sim_count) if simulated is not None else None
    open_notional = None
    if sim_env is not None:
        opens = [e for e in sim_env["events"] if e["kind"] in ("open", "scale_in") and not e.get("synthetic")]
        open_notional = math.fsum(abs(e["quantity"]) * e["effective_price"] for e in opens
                                  if _is_number(e.get("quantity")) and _is_number(e.get("effective_price")))
    terms = recon.get("terms") or {}
    net = recon.get("net_difference")
    execution_residual = (terms["matched"] + terms["unmatched"] + terms["remaining"]) if terms else None
    scope_gaps, scope_nulled = booked_scope_gaps(in_records, booked_terms)
    scoped = {METRIC_FEE: terms.get("fee_cost_difference"), METRIC_FUNDING: terms.get("funding_cash_difference"),
              METRIC_EXECUTION: execution_residual}
    for m in scope_nulled:
        scoped[m] = None
    metrics = {
        "scope": {"partition": doc["selection"]["partition"],
                  "process_strategy_id": doc["selection"]["process_strategy_id"],
                  "interval": interval, "mode": mode},
        "populations": {
            "booked_positions": len(comparable_b),
            "simulated_positions": sim_count if simulated is not None else None,
            "matched": len(matched),
            "ambiguous_booked": sum(len(a["booked_position_ids"]) for a in ambiguous),
            "ambiguous_simulated": sum(len(a["simulated_position_ids"]) for a in ambiguous),
            "unmatched_booked": len(unmatched_b),
            "unmatched_simulated": len(unmatched_s),
            "unresolved_booked_events": len(booked["unresolved"]),
            "booked_events_in_interval": len(in_records),
        },
        "match_rate": {"value": _ratio(len(matched), population_den), "denominator": population_den,
                       "rule": "matched pairs over the larger of comparable booked positions and simulated positions"},
        "entry_time_abs_difference_median": _stat(entry_times, "s", "median", _median),
        "entry_time_abs_difference_p90": _stat(entry_times, "s", "nearest_rank_p90", _p90_nearest_rank),
        "entry_price_difference_median": {**_stat(entry_px, "bps_of_simulated_effective_price_adverse_positive",
                                                  "median", _median), "sample": PRICE_MEDIAN_SAMPLE},
        "exit_price_difference_median": {**_stat(exit_px, "bps_of_simulated_effective_price_adverse_positive",
                                                 "median", _median), "sample": PRICE_MEDIAN_SAMPLE},
        "exit_agreement": None if exits is None else {"value": exits["agreement_rate"],
                                                      "coverage": exits["coverage"], **exits["counts"]},
        METRIC_FEE: scoped[METRIC_FEE],
        METRIC_FUNDING: scoped[METRIC_FUNDING],
        METRIC_EXECUTION: scoped[METRIC_EXECUTION],
        "booked_scope_gaps": scope_gaps,
        "scope_nulled_metrics": scope_nulled,
        "net_difference_usd": net,
        "net_difference_per_matched_pair_usd": _ratio(net, len(matched)),
        "net_difference_bps_of_simulated_opening_notional": (
            None if _ratio(net, open_notional) is None else net / open_notional * 1e4),
        "simulated_opening_notional_usd": open_notional,
        "null_rule": "null marks an unavailable metric, a zero or unproven denominator, or a fee, funding or "
                     "execution residual difference whose booked side holds a row listed in booked_scope_gaps, so "
                     "its two sides differ in scope; scope_nulled_metrics names the labels behind each such null "
                     "and reconciliation.terms keeps every term unchanged",
    }

    reasons = []
    if simulated is None:
        reasons.append("simulation_not_run")
    if not conservation.get("all_passed"):
        reasons.append("conservation_failed")
    if recon["status"] == "available" and not recon["conserved"]:
        reasons.append("reconciliation_identity_not_conserved")
    if any(not t["available"] for t in booked_terms.values()):
        reasons.append("booked_ledger_delta_unavailable")
    complete = not reasons
    empty = (simulated is not None and not in_records and not sim_env["events"])
    if outcome == "strict_success" and complete:
        label = "no_trades" if empty else "consistent"
    elif outcome == "mismatch" and simulated is not None and complete:
        label = "drift"
    elif outcome in ("refused", "unverified", "incomplete"):
        label = outcome
    else:
        label = "summary_incomplete"
    return {
        "schema_version": DRIFT_SUMMARY_SCHEMA_VERSION,
        "rule": "computed after the strict checks and the outcome; it never feeds a strict check, the outcome or "
                "the exit code",
        "comparison_outcome": outcome,
        "strict_success": strict_success,
        "summary_complete": complete,
        "incomplete_reasons": reasons,
        "label": label,
        "approximate_mode": mode != "strict",
        "approximations": ([{"feature": a.get("feature"), "category": a.get("category"),
                             "assumption": a.get("assumption")} for a in approximations]
                           if mode != "strict" else []),
        "reconciliation": recon,
        "exit_agreement": exits,
        "funding": funding,
        "execution_price": {
            "basis": "simulated_raw_price",
            "rule": "for a time-aligned component with known equal sides, a finite booked and effective price and "
                    "a positive finite simulated raw price: booked minus raw, effective minus raw and booked minus "
                    "effective, each in basis points of that raw price, positive when adverse (a higher buy or a "
                    "lower sell); this is separate from the reference-price slippage in closed-trade attribution",
            "components": splits,
            "available": sum(1 for s in splits if s["status"] == "available"),
            "unavailable": sum(1 for s in splits if s["status"] != "available"),
        },
        "metrics": metrics,
    }
