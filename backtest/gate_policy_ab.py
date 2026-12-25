#!/usr/bin/env python3
from __future__ import annotations

import argparse
import hashlib
import json
import math
import os
import sys
from types import SimpleNamespace
from typing import Optional

import numpy as np

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
if _THIS_DIR not in sys.path:
    sys.path.insert(0, _THIS_DIR)
sys.path.insert(0, os.path.join(_THIS_DIR, "..", "shared_tools"))

from eval_windows import FEE_PLATFORM, WINDOWS, dataset_key, parse_dataset_arg
from strategy_engine import engine_identity

RESULT_SCHEMA = "gate_policy_ab/v1"
INFERENCE_SCHEMA = "gate_block_bootstrap/v1"
DEFAULT_SEED = 2189
MIN_RESAMPLES = 9999
RESOLUTION_FACTOR = 20
MIN_OBSERVATIONS = 30
MIN_BLOCKS = 8
BLOCK_RULE = "ceil_cube_root"
RECONCILE_TOLERANCE = 1e-9
INFERENCE_KEYS = ("schema", "statistic", "null", "resampling", "block_rule", "min_observations",
                  "min_blocks", "seed", "resamples", "p_value", "sides", "pooling", "family_size",
                  "alpha", "resolution_factor")


def inference_settings(family_size: int, alpha: float, seed: int = DEFAULT_SEED) -> dict:
    if isinstance(family_size, bool) or not isinstance(family_size, int) or family_size < 1:
        raise ValueError("gate inference needs a positive integer family size")
    alpha = float(alpha)
    if not (0 < alpha < 1):
        raise ValueError("gate inference alpha must be in (0, 1)")
    resamples = max(MIN_RESAMPLES, math.ceil(RESOLUTION_FACTOR * family_size / alpha) - 1)
    return {
        "schema": INFERENCE_SCHEMA,
        "statistic": "abs_mean_paired_equity_increment",
        "null": "centered_zero_effect",
        "resampling": "circular_moving_block",
        "block_rule": BLOCK_RULE,
        "min_observations": MIN_OBSERVATIONS,
        "min_blocks": MIN_BLOCKS,
        "seed": int(seed),
        "resamples": int(resamples),
        "p_value": "plus_one_monte_carlo",
        "sides": "two_sided",
        "pooling": "equal_weight_datasets",
        "family_size": int(family_size),
        "alpha": alpha,
        "resolution_factor": RESOLUTION_FACTOR,
    }


def validate_inference(settings) -> dict:
    if not isinstance(settings, dict):
        raise ValueError("gate inference settings must be an object")
    missing = [k for k in INFERENCE_KEYS if k not in settings]
    extra = sorted(set(settings) - set(INFERENCE_KEYS))
    if missing or extra:
        raise ValueError(f"gate inference settings missing {missing} or unknown {extra}")
    want = inference_settings(settings["family_size"], settings["alpha"], settings["seed"])
    if int(settings["resamples"]) < want["resamples"]:
        raise ValueError(f"gate inference resamples {settings['resamples']} cannot resolve the smallest BH "
                         f"threshold (need >= {want['resamples']})")
    for key in INFERENCE_KEYS:
        if key in ("resamples",):
            continue
        if settings[key] != want[key]:
            raise ValueError(f"gate inference {key}={settings[key]!r} differs from the fixed protocol {want[key]!r}")
    return dict(settings)


def inference_digest(settings: dict) -> str:
    text = json.dumps(settings, sort_keys=True, separators=(",", ":")).encode()
    return hashlib.sha256(text).hexdigest()


def block_length(n: int) -> int:
    length = 1
    while length ** 3 < n:
        length += 1
    return length


def block_bootstrap(d, settings: dict) -> dict:
    d = np.asarray(d, dtype=float)
    n = int(len(d))
    L = block_length(n)
    blocks = n // L if L else 0
    out = {"n": n, "block_length": L, "blocks": blocks, "resamples": int(settings["resamples"]),
           "seed": int(settings["seed"])}
    if n < int(settings["min_observations"]) or blocks < int(settings["min_blocks"]):
        out.update(status="insufficient_samples", p=None, statistic=None)
        return out
    if not np.isfinite(d).all():
        out.update(status="non_finite_increments", p=None, statistic=None)
        return out
    mean = float(d.mean())
    observed = abs(mean)
    centered = d - mean
    ext = np.concatenate([centered, centered[:L - 1]]) if L > 1 else centered
    csum = np.concatenate([[0.0], np.cumsum(ext)])
    full = csum[L:L + n] - csum[:n]
    k = int(math.ceil(n / L))
    tail = n - (k - 1) * L
    part = csum[tail:tail + n] - csum[:n]
    rng = np.random.default_rng(int(settings["seed"]))
    B = int(settings["resamples"])
    tol = 1e-12 * max(1.0, observed)
    exceed = 0
    chunk = 2000
    done = 0
    while done < B:
        m = min(chunk, B - done)
        starts = rng.integers(0, n, size=(m, k))
        total = part[starts[:, k - 1]]
        if k > 1:
            total = total + full[starts[:, :k - 1]].sum(axis=1)
        exceed += int((np.abs(total / n) >= observed - tol).sum())
        done += m
    out.update(status="ok", statistic=observed, mean=mean, p=(1.0 + exceed) / (B + 1.0))
    return out


def equity_increments(trace: dict, capital: float) -> np.ndarray:
    eq = np.asarray(trace["equity"], dtype=float)
    prev = np.concatenate([[float(capital)], eq[:-1]])
    return (eq - prev) / float(capital)


def paired_series(inc: dict, cand: dict, capital: float) -> dict:
    ti, tc = inc["research_trace"], cand["research_trace"]
    problems = []
    if ti["bars"] != tc["bars"] or len(ti["equity"]) != len(ti["bars"]) or len(tc["equity"]) != len(tc["bars"]):
        problems.append("misaligned_bars")
    for name, t in (("incumbent", ti), ("candidate", tc)):
        if float(t["initial_capital"]) != float(capital):
            problems.append(f"{name}_capital_mismatch")
    if problems:
        return {"ok": False, "problems": problems}
    di = equity_increments(ti, capital)
    dc = equity_increments(tc, capital)
    d = dc - di
    ret_i = (float(ti["final_equity"]) - capital) / capital
    ret_c = (float(tc["final_equity"]) - capital) / capital
    effect = float(d.sum())
    settled = []
    for name, res in (("incumbent", inc), ("candidate", cand)):
        fc = res.get("final_capital")
        fe = float(res["research_trace"]["final_equity"])
        if fc is None or abs(float(fc) - fe) > 0.005 + 1e-9:
            settled.append(f"{name}_final_capital_mismatch")
    gap = abs(effect - (ret_c - ret_i))
    rec = {"ok": gap <= RECONCILE_TOLERANCE and not settled, "sum_increments": effect,
           "settled_return_difference": ret_c - ret_i, "gap": gap, "tolerance": RECONCILE_TOLERANCE,
           "incumbent_return": ret_i, "candidate_return": ret_c, "problems": settled}
    return {"ok": True, "d": d, "effect": effect, "reconciliation": rec,
            "incumbent_increments_sum": float(di.sum()), "candidate_increments_sum": float(dc.sum())}


def changed_admission(inc: dict, cand: dict, capital: float) -> dict:
    ei = {e["entry_date"]: e for e in inc["research_trace"]["entries"]}
    ec = {e["entry_date"]: e for e in cand["research_trace"]["entries"]}
    added = sorted(set(ec) - set(ei))
    removed = sorted(set(ei) - set(ec))
    shared = sorted(set(ei) & set(ec))

    def total(rows, keys):
        return float(sum(rows[k]["net_usd"] for k in keys)) / capital

    di = {d["bar"]: d for d in inc["research_trace"]["decisions"]}
    dc = {d["bar"]: d for d in cand["research_trace"]["decisions"]}
    flips = {}
    for bar in sorted(set(di) & set(dc)):
        if di[bar]["gate_allows"] != dc[bar]["gate_allows"]:
            label = di[bar]["gate_label"] or "?"
            flips[label] = flips.get(label, 0) + 1
    return {
        "primary": False,
        "note": "diagnostic only; the verdict reads the full-policy equity series",
        "added_entries": len(added), "removed_entries": len(removed), "shared_entries": len(shared),
        "added_net_return": total(ec, added), "removed_net_return": total(ei, removed),
        "entry_level_effect": total(ec, added) - total(ei, removed),
        "admission_flips_by_label": {k: flips[k] for k in sorted(flips)},
        "added": [{"entry_date": k, "legs": len(ec[k]["legs"]), "net_usd": ec[k]["net_usd"],
                   "gate_label": (ec[k].get("decision") or {}).get("gate_label")} for k in added],
        "removed": [{"entry_date": k, "legs": len(ei[k]["legs"]), "net_usd": ei[k]["net_usd"],
                     "gate_label": (ei[k].get("decision") or {}).get("gate_label")} for k in removed],
    }


def _arm_funding_problem(res: dict) -> Optional[str]:
    block = res.get("funding") or {}
    if str(block.get("mode") or "") != "charge":
        return "funding_mixed"
    if int(res.get("funding_unpriced_held_hours") or 0) > 0:
        return "funding_incomplete"
    return None


def _arm_summary(res: dict, capital: float) -> dict:
    t = res["research_trace"]
    return {"final_equity": t["final_equity"], "return": (t["final_equity"] - capital) / capital,
            "trades": len(res.get("trades") or []), "entries": len(t["entries"]),
            "entry_decisions": len(t["decisions"]),
            "executed_decisions": sum(1 for d in t["decisions"] if d["executed"]),
            "total_funding_pnl": res.get("total_funding_pnl")}


def prepare_window(reg, spec: dict, symbol: str, timeframe: str, window_name: str):
    import tune_evidence as te
    import exit_policy_ab as m6
    from funding_fetcher import rejoin_funding_columns
    pinned = spec["pinned"]
    win = pinned["windows"][window_name]
    ds = te.dataset(pinned, dataset_key(symbol, timeframe))
    full, scored_index, coverage = te.window_frames(ds, int(win["start_ms"]), int(win["end_ms"]),
                                                    int(spec["warmup_bars"]))
    full, info = te.attach_pinned_funding(full, ds, scored_index, "charge")
    df_signals = m6._prepare_signals(reg, spec["open_name"], spec.get("params"), full)
    df_signals = rejoin_funding_columns(df_signals, full)
    gate = dict(spec["gate"])
    span_label = f"dataset {symbol}:{timeframe}"
    gate["windows_spec"] = m6.resolve_windows_for_timeframe(gate.get("windows_spec"), timeframe, span_label)
    plan = gate.get("regime_label_windows")
    if plan and spec.get("regime_span_section"):
        from regime import resolve_regime_spans_for_candles
        from regime_label_columns import resolve_feature_windows
        section = resolve_regime_spans_for_candles(spec["regime_span_section"], timeframe, label=span_label)
        plan = resolve_feature_windows(spec.get("regime_span_strategy") or {}, section, label=span_label)
        gate["regime_label_windows"] = plan
    if not plan:
        raise ValueError("gate research needs the resolved regime label plan")
    from regime_label_columns import attach_regime_label_columns, feature_label_kwargs
    plan_tf = str(plan.get("timeframe") or "").strip().lower()
    if plan_tf and plan_tf != str(timeframe).strip().lower():
        raise ValueError(f"regime.timeframe {plan_tf!r} differs from dataset timeframe {timeframe!r}")
    df_signals, cols = attach_regime_label_columns(df_signals, plan)
    gate["regime_label_columns"] = cols
    gate["regime_feature_labels"] = feature_label_kwargs(plan)["regime_feature_labels"]
    gate["regime_enabled"] = True
    scored = df_signals.loc[scored_index]
    return scored, df_signals, gate, {"candles": coverage, "funding": info}


def run_arm(spec: dict, scored, full_signals, gate: dict, allowed: list, symbol: str, timeframe: str,
            terminal_accrual: float) -> dict:
    import exit_policy_ab as m6
    from backtester import Backtester
    arm_gate = dict(gate, allowed_regimes=list(allowed), regime_enabled=True)
    bt = Backtester(**m6._backtester_kwargs(
        spec["open_name"], spec.get("params"), spec.get("incumbent_close"), spec.get("direction"),
        spec["capital"], arm_gate, spec.get("control_stops"), spec.get("comparison_mode"),
        spec.get("perps_sizing")))
    return bt.run(scored.copy(), strategy_name=spec["open_name"], symbol=symbol, timeframe=timeframe,
                  params=spec.get("params"), save=False, indicator_frame=full_signals,
                  terminal_funding_accrual=terminal_accrual, research_trace=True)


def evaluate_cell(reg, spec: dict, symbol: str, timeframe: str, window_name: str) -> dict:
    import tune_evidence as te
    key = dataset_key(symbol, timeframe)
    cell = {"dataset": key, "window": window_name, "status": "ok", "n": None, "p": None, "effect": None}
    try:
        scored, full_signals, gate, evidence = prepare_window(reg, spec, symbol, timeframe, window_name)
    except te.EvidenceError as exc:
        cell.update(status="missing_price_evidence", error=str(exc))
        return cell
    info = evidence["funding"]
    capital = float(spec["capital"])
    inc = run_arm(spec, scored, full_signals, gate, spec["incumbent_allowed"], symbol, timeframe,
                  info["terminal_accrual"])
    cand = run_arm(spec, scored, full_signals, gate, spec["candidate_allowed"], symbol, timeframe,
                   info["terminal_accrual"])
    ready_i = inc["research_trace"]["gate_ready"]
    ready_c = cand["research_trace"]["gate_ready"]
    labels_match = inc["research_trace"]["gate_labels"] == cand["research_trace"]["gate_labels"]
    unready = [b for b, r in zip(inc["research_trace"]["bars"], ready_i) if not r]
    readiness = {"scored_bars": len(ready_i), "ready_bars": int(sum(ready_i)),
                 "first_unready": unready[0] if unready else None,
                 "labels_match": labels_match,
                 "complete": bool(ready_i) and all(ready_i) and ready_i == ready_c and labels_match}
    funding_problem = _arm_funding_problem(inc) or _arm_funding_problem(cand)
    if not funding_problem and not info["complete"]:
        funding_problem = "funding_incomplete"
    cell["evidence"] = {
        "source": "pinned", "window": window_name,
        "scored_first": str(scored.index[0]) if len(scored) else None,
        "scored_last": str(scored.index[-1]) if len(scored) else None,
        "scored_bars": int(len(scored)), "warmup_bars": int(spec["warmup_bars"]),
        "candles": evidence["candles"],
        "funding": {k: info[k] for k in ("complete", "window_coverage", "terminal_accrual", "sha256",
                                         "settled_through")},
        "gate_readiness": readiness,
    }
    cell["funding_incomplete"] = bool(funding_problem)
    cell["funding_mode"] = "charge"
    cell["arms"] = {"incumbent": _arm_summary(inc, capital), "candidate": _arm_summary(cand, capital)}
    cell["close_validation"] = {"incumbent": inc.get("close_validation"),
                                "candidate": cand.get("close_validation")}
    paired = paired_series(inc, cand, capital)
    if not paired["ok"]:
        cell.update(status="misaligned", problems=paired["problems"])
        return cell
    cell["reconciliation"] = paired["reconciliation"]
    cell["effect"] = paired["effect"]
    cell["diagnostic"] = changed_admission(inc, cand, capital)
    boot = block_bootstrap(paired["d"], spec["inference"])
    cell["n"] = boot["n"]
    cell["inference"] = {k: boot[k] for k in ("block_length", "blocks", "resamples", "seed", "statistic")}
    cell["zero_change_bars"] = int((paired["d"] == 0.0).sum())
    if funding_problem:
        cell["status"] = funding_problem
    elif not readiness["complete"]:
        cell["status"] = "missing_gate_readiness"
    elif not paired["reconciliation"]["ok"]:
        cell["status"] = "unreconciled"
    elif boot["status"] != "ok":
        cell["status"] = boot["status"]
    else:
        cell["p"] = boot["p"]
        cell["mean"] = boot["mean"]
    return cell


def _labels_arg(raw: str, name: str) -> list:
    try:
        value = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise SystemExit(f"{name} must be a JSON list of regime labels: {exc}")
    if not isinstance(value, list) or not value or not all(isinstance(v, str) and v.strip() for v in value):
        raise SystemExit(f"{name} must be a non-empty JSON list of regime labels")
    return value


def resolve_spec(args) -> dict:
    import exit_policy_ab as m6
    if args.funding != "charge":
        raise SystemExit("gate research scores priced funding only (--funding charge)")
    for flag, value in (("--baseline-digest", args.baseline_digest), ("--pinned-inputs", args.pinned_inputs),
                        ("--pinned-digest", args.pinned_digest), ("--run-id", args.run_id)):
        if not value:
            raise SystemExit(f"gate research needs {flag}")
    context = m6.load_execution_context(args)
    if context is None:
        raise SystemExit("gate research needs --execution-context")
    try:
        resolved = m6.resolve_from_baseline(args.baseline_config, args.strategy, context.get("comparison_mode"),
                                            inject_user_defaults=True, expected_digest=args.baseline_digest)
    except ValueError as exc:
        raise SystemExit(str(exc))
    m6.check_execution_context(context, resolved, args)
    regime = context["regime"]
    if not regime.get("enabled") or not resolved["regime_enabled"]:
        raise SystemExit("gate research needs regime detection on in the pinned config")
    incumbent = _labels_arg(args.incumbent_allowed_regimes, "--incumbent-allowed-regimes")
    candidate = _labels_arg(args.candidate_allowed_regimes, "--candidate-allowed-regimes")
    if incumbent != list(resolved["allowed_regimes"] or []) or incumbent != list(regime.get("allowed_regimes") or []):
        raise SystemExit("--incumbent-allowed-regimes disagrees with the pinned config and the execution context")
    plan = resolved.get("regime_label_windows") or {}
    vocab = set((plan.get("vocabularies") or {}).get("gate") or [])
    unknown = sorted(set(candidate) - vocab)
    if unknown or candidate != sorted(set(candidate)):
        raise SystemExit(f"--candidate-allowed-regimes must be sorted unique gate labels (unknown {unknown})")
    try:
        inference = validate_inference(json.loads(args.inference))
    except (ValueError, TypeError) as exc:
        raise SystemExit(f"--inference: {exc}")
    regime_section = resolved["regime_section"] or {}
    ns = SimpleNamespace(regime_period=int(regime["period"]), regime_adx_threshold=float(regime["adx_threshold"]),
                         regime_windows_json=None, regime_classifier=None, gate_window=None)
    regime_cfg = m6.resolve_regime_cfg(ns, regime_section)
    from regime import regime_config_has_spans
    spans = regime_config_has_spans(regime_section)
    gate = {
        "allowed_regimes": incumbent, "classifier": regime_cfg["classifier"],
        "period": int(regime["period"]), "adx_threshold": float(regime["adx_threshold"]),
        "windows_spec": regime.get("windows_spec"),
        "gate_window": str(resolved.get("resolved_gate_window") or "") or regime_cfg["gate_window"],
        "regime_label_windows": resolved.get("regime_label_windows"),
        "regime_gate_on_failure": resolved.get("regime_gate_on_failure") or "open",
        "regime_enabled": True,
    }
    return {
        "open_name": resolved["open_name"], "params": resolved["params"], "direction": resolved["direction"] or "long",
        "incumbent_close": resolved["incumbent_close"], "control_stops": resolved["stops"],
        "comparison_mode": context.get("comparison_mode"), "perps_sizing": resolved["perps_sizing"],
        "capital": float(args.capital), "gate": gate, "regime_span_section": regime_section if spans else None,
        "regime_span_strategy": resolved.get("baseline_strategy") if spans else None,
        "incumbent_allowed": incumbent, "candidate_allowed": candidate, "inference": inference,
        "warmup_bars": int(context["warmup_bars"]), "context": context,
    }


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description="Paired full-policy A/B of an entry regime gate change (#2189)")
    p.add_argument("--strategy", required=True, help="Config strategy id")
    p.add_argument("--registry", choices=["spot", "futures"], default="futures")
    p.add_argument("--baseline-config", dest="baseline_config", required=True)
    p.add_argument("--baseline-digest", dest="baseline_digest", default=None)
    p.add_argument("--baseline-defaults", dest="baseline_defaults", choices=["user"], default="user")
    p.add_argument("--pinned-inputs", dest="pinned_inputs", default=None)
    p.add_argument("--pinned-digest", dest="pinned_digest", default=None)
    p.add_argument("--execution-context", dest="execution_context", default=None)
    p.add_argument("--execution-context-digest", dest="execution_context_digest", default=None)
    p.add_argument("--run-id", dest="run_id", default=None)
    p.add_argument("--capital", type=float, required=True)
    p.add_argument("--windows", required=True)
    p.add_argument("--datasets", required=True)
    p.add_argument("--incumbent-allowed-regimes", dest="incumbent_allowed_regimes", required=True)
    p.add_argument("--candidate-allowed-regimes", dest="candidate_allowed_regimes", required=True)
    p.add_argument("--candidate-key", dest="candidate_key", required=True)
    p.add_argument("--inference", required=True, help="Fixed block-bootstrap settings JSON")
    p.add_argument("--funding", choices=["charge", "partial", "off"], default="charge")
    p.add_argument("--json", dest="json_out", required=True)
    return p


def main(argv: Optional[list] = None) -> int:
    import tune_evidence as te
    args = build_parser().parse_args(argv)
    if os.path.exists(args.json_out):
        raise SystemExit(f"--json {args.json_out} already exists; each worker writes a fresh result path")
    spec = resolve_spec(args)
    windows = [w.strip() for w in args.windows.split(",") if w.strip()]
    datasets = [parse_dataset_arg(d) for d in args.datasets.split(",") if d.strip()]
    unknown = [w for w in windows if w not in WINDOWS]
    if unknown:
        raise SystemExit(f"unknown windows {unknown}")
    try:
        pinned = te.load_pinned(args.pinned_inputs, args.pinned_digest)
    except te.EvidenceError as exc:
        raise SystemExit(f"--pinned-inputs: {exc}")
    if spec["context"].get("pinned_digest") != args.pinned_digest:
        raise SystemExit("--pinned-digest disagrees with the execution context")
    keys = [dataset_key(s, t) for s, t in datasets]
    if (len(set(keys)) != len(keys) or len(set(windows)) != len(windows)
            or any(w not in (pinned.get("windows") or {}) for w in windows)
            or any(k not in (pinned.get("datasets") or {}) for k in keys)):
        raise SystemExit("--pinned-inputs does not cover the requested matrix uniquely")
    spec["pinned"] = pinned
    from registry_loader import load_registry
    reg = load_registry(args.registry)
    results = {}
    for w in windows:
        cells = [evaluate_cell(reg, spec, sym, tf, w) for sym, tf in datasets]
        results[w] = {"cells": cells}
        for c in cells:
            print(f"{w} {c['dataset']}: {c['status']} n={c.get('n')} effect={c.get('effect')} p={c.get('p')}")
    from backtester import aggregate_close_validations
    validations = [v for r in results.values() for c in r["cells"]
                   for v in (c.get("close_validation") or {}).values() if v]
    identity = {
        "run_id": args.run_id, "strategy_id": args.strategy, "baseline_digest": args.baseline_digest,
        "baseline_defaults": args.baseline_defaults, "pinned_digest": args.pinned_digest,
        "execution_context_digest": args.execution_context_digest, "capital": float(args.capital),
        "windows": {w: [pinned["windows"][w]["start"], pinned["windows"][w]["end"]] for w in windows},
        "datasets": keys, "funding_mode": "charge", "fee_platform": FEE_PLATFORM,
        "incumbent_allowed_regimes": spec["incumbent_allowed"],
        "candidate_allowed_regimes": spec["candidate_allowed"],
        "candidate_key": args.candidate_key, "inference_digest": inference_digest(spec["inference"]),
    }
    payload = {"schema": RESULT_SCHEMA, "strategy_engine": engine_identity(), "identity": identity, "inference": spec["inference"],
               "funding_mode": "charge", "results": results,
               "close_validation": aggregate_close_validations(validations) if validations else None}
    fd = os.open(args.json_out, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as fh:
        json.dump(payload, fh, indent=2, default=str)
    print(f"wrote {args.json_out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
