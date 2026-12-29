#!/usr/bin/env python3
import argparse
import hashlib
import json
import math
import os
import sys
import calendar
from datetime import datetime, timezone
from typing import Optional

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

import ledger_export_contract as contract
from strategy_engine import ENGINES

INPUT_SCHEMA = "go-trader.ledger-comparison-input"
INPUT_VERSION = 7
LEGACY_INPUT_VERSION = 5
CONTROL_INPUT_VERSION = 6
ENGINE_INPUT_VERSION = 7
BUILDER = "backtest/ledger_evidence.py"
JOURNAL_ANCHOR_RULE = "journal_anchor_replay"
JOURNAL_SEED_RULE = "journal_seed_replay"
JOURNAL_RULES = (JOURNAL_ANCHOR_RULE, JOURNAL_SEED_RULE)
PROJECTION_PREFIX = "go-trader/settings-projection/v{version}\n"
DEFAULT_TOLERANCES = {
    "time_seconds": (300.0, "s"),
    "price_relative": (1e-9, "fraction"),
    "quantity_absolute": (1e-9, "base_asset"),
    "money_absolute": (1e-9, "USD"),
}
STOP_SCALAR_KEYS = ("stop_loss_atr_mult", "stop_loss_pct", "stop_loss_margin_pct", "trailing_stop_atr_mult",
                    "trailing_stop_pct")
STOP_REGIME_KEYS = ("stop_loss_atr_mult_regime", "trailing_stop_atr_mult_regime")
STOP_GEOMETRY_KEYS = ("leverage", "max_drawdown_pct", "trailing_stop_min_move_pct")
STOP_DEFAULT_KEYS = ("default_stop_loss_atr_mult", "user_close_defaults", "user_regime_atr_defaults",
                     "platform_max_drawdown_pct")
PREFIX_BREAKING_GAPS = ("dropped_input", "append_failed", "unobserved_run")
CLEAN_SHUTDOWN_GAP = "shutdown"
RETENTION_REMOVED = "retention_pruned"
RETENTION_UNPROVEN = "removed_range_not_proven"
CONTROL_REASON = "control_non_intervention_unproven"
CONTROL_RULE = "control_span_proof"
CONTROL_ACTED = "control_acted"
CONTROL_MISSING = "control_observation_missing"
CONTROL_UNCOVERED = "control_evaluation_uncovered"
CONTROL_INCOMPLETE = "control_span_incomplete"
CONTROL_CODE_PRIORITY = (CONTROL_ACTED, CONTROL_INCOMPLETE, CONTROL_UNCOVERED, CONTROL_MISSING)
ENGINE_RULE = ("the engine in effect at the window start, one bar before the interval start, and each change after it and before "
               "the interval end")
ENGINE_LEGACY_RULE = "an export before version 5 has no engine history; Python is an assumption"
ENGINE_VERIFIED = "verified"
ENGINE_ASSUMED = "assumed"
ENGINE_UNPROVEN = "unproven"
ENGINE_ROW_INTS = ("boundary_seq", "span_seq", "chain_start_seq", "evaluations", "change_count", "changes_total")
CONTROLS = ("cb_cooldown", "cb_drawdown", "cb_loss_streak", "cb_pending_close", "daily_loss", "exposure",
            "kill_switch", "kill_switch_reset", "notional", "pause")
CONTROL_ADMISSIBLE = ("clear", "no_opportunity", "disabled")
CONTROL_STATUS_CODES = {"missing": CONTROL_MISSING, "unverified": CONTROL_UNCOVERED}
CONTROL_LANE_PREFIX = "unobserved_lane:"
CONTROL_ROW_INTS = ("boundary_seq", "span_seq", "generation", "revision_seq", "from_cycle", "to_cycle", "run_start",
                    "passes", "previous_span_seq", "previous_boundary_seq")
CONTROL_ROW_TEXT = ("owner_key", "run_id", "partition", "projection_digest", "covered_from", "covered_to", "status",
                    "breaks", "controls", "boundary_digest", "previous_boundary_digest", "record_digest")


class EvidenceError(ValueError):
    pass


NS = 1_000_000_000


def parse_instant(text, label: str) -> int:
    if not isinstance(text, str) or not text.strip():
        raise EvidenceError(f"{label} is not a timestamp")
    raw = text.strip()
    if raw.endswith("Z") or raw.endswith("z"):
        raw = raw[:-1] + "+00:00"
    frac = ""
    if "." in raw:
        head, tail = raw.split(".", 1)
        i = 0
        while i < len(tail) and tail[i].isdigit():
            i += 1
        frac, raw = tail[:i], head + tail[i:]
        if not frac or len(frac) > 9:
            raise EvidenceError(f"{label} {text!r} has a malformed fraction")
    try:
        ts = datetime.fromisoformat(raw)
    except ValueError as exc:
        raise EvidenceError(f"{label} {text!r} is not a timestamp: {exc}")
    if ts.tzinfo is None:
        raise EvidenceError(f"{label} {text!r} has no UTC offset")
    secs = calendar.timegm(ts.astimezone(timezone.utc).utctimetuple())
    return secs * NS + int((frac + "000000000")[:9] or 0)


def to_ns(value) -> int:
    if isinstance(value, int) and not isinstance(value, bool):
        return value
    if hasattr(value, "value") and isinstance(getattr(value, "value"), int):
        return int(value.value)
    if isinstance(value, datetime):
        return parse_instant(value.astimezone(timezone.utc).isoformat(), "instant")
    if isinstance(value, str):
        return parse_instant(value, "instant")
    raise EvidenceError(f"cannot read {value!r} as an instant")


def iso(ns: int) -> str:
    secs, rem = divmod(ns, NS)
    text = datetime.fromtimestamp(secs, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S")
    if rem:
        text += "." + f"{rem:09d}".rstrip("0")
    return text + "Z"


def _num(v) -> bool:
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v)


def manifest_bar_seconds(manifest: dict) -> Optional[float]:
    import offline_manifest as om
    interval = manifest.get("interval") if isinstance(manifest, dict) else None
    ms = om.INTERVAL_MS.get(interval) if isinstance(interval, str) else None
    return ms / 1000.0 if ms else None


def manifest_bar_seconds_from_path(path: str) -> Optional[float]:
    try:
        with open(path, "rb") as fh:
            return manifest_bar_seconds(json.loads(fh.read()))
    except (OSError, ValueError):
        return None


def _events(doc: dict) -> list:
    out = []
    for ev in doc["events"]:
        try:
            rowid = int(ev["source_row_id"])
        except (TypeError, ValueError):
            raise EvidenceError(f"{ev.get('event_key')} has no integer source row id")
        delta = ev["ledger_delta"]["value"]
        if not _num(delta):
            raise EvidenceError(f"{ev['event_key']} has no finite ledger delta")
        out.append({"event_key": ev["event_key"], "rowid": rowid, "ts": parse_instant(ev["timestamp"], ev["event_key"]),
                    "delta": float(delta), "event": ev})
    return out


def _field(ev: dict, name: str):
    item = ev.get(name) or {}
    return item.get("value") if item.get("status") == "available" else None


def journal_cut(ev: Optional[dict], run_id: str) -> Optional[dict]:
    return max((t for t in (ev or {}).get("trims") or [] if t["run_id"] == run_id),
               key=lambda t: t["last_boundary_seq"], default=None)


def segment_cut(ev: dict, seg: dict) -> Optional[dict]:
    cut = journal_cut(ev, seg.get("run_id"))
    if cut is None or cut["last_boundary_seq"] < seg["segment_start_seq"]:
        return None
    start, last = seg["segment_start_seq"], seg["max_boundary_seq"]
    removed = start
    for t in sorted((t for t in ev["trims"] if t["run_id"] == seg["run_id"] and t["segment_start_seq"] == start),
                    key=lambda t: t["last_boundary_seq"]):
        if t["first_boundary_seq"] != removed + 1:
            raise EvidenceError(RETENTION_UNPROVEN)
        removed = t["last_boundary_seq"]
    if removed != cut["last_boundary_seq"] or seg["min_boundary_seq"] != start:
        raise EvidenceError(RETENTION_UNPROVEN)
    if last == start and seg["boundaries"] == 1:
        return None
    if removed >= last or seg["boundaries"] != last - removed + 1:
        raise EvidenceError(RETENTION_UNPROVEN)
    first_at, next_at, last_at = (parse_instant(at, "boundary_at") for at in (
        seg["first"]["boundary_at"], cut["next_boundary_at"], seg["last"]["boundary_at"]))
    if not first_at <= next_at <= last_at or removed + 1 == last and (
            cut["next_boundary_digest"] != seg["last"]["record_digest"] or next_at != last_at):
        raise EvidenceError(RETENTION_UNPROVEN)
    return cut


def _segment_record(ev: dict, seg: dict) -> dict:
    out = {"run_id": seg["run_id"], "start_seq": seg["segment_start_seq"], "first_seq": seg["min_boundary_seq"],
           "last_seq": seg["max_boundary_seq"], "first_at": parse_instant(seg["first"]["boundary_at"], "boundary_at"),
           "last_at": parse_instant(seg["last"]["boundary_at"], "boundary_at"), "digest": seg["projection_digest"],
           "revision_seq": seg["revision_seq"], "source_commit": seg["source_commit"], "first": seg["first"],
           "last": seg["last"], "raw": seg,
           "invalid": None if seg["valid"] else seg["invalid_reason"] or "segment_invalid"}
    if out["invalid"] is None:
        try:
            cut = segment_cut(ev, seg)
        except EvidenceError as exc:
            out["invalid"] = str(exc)
        else:
            if cut is not None:
                out["first_seq"], out["first_at"] = cut["next_boundary_seq"], parse_instant(cut["next_boundary_at"], "boundary_at")
    return out


def _projection_ok(rev: dict, digest: str, source: str) -> Optional[str]:
    if rev is None:
        return "revision_missing"
    if rev.get("projection_digest") != digest or rev.get("source_commit") != source:
        return "revision_unbound"
    version = rev.get("projection_version")
    raw = rev.get("projection_json")
    if not isinstance(version, int) or not isinstance(raw, str):
        return "revision_malformed"
    got = hashlib.sha256((PROJECTION_PREFIX.format(version=version) + raw).encode("utf-8")).hexdigest()
    if got != digest:
        return "projection_digest_mismatch"
    return None


def _param_value(p: dict, path: str, missing: list):
    kind = p.get("kind")
    if kind == "number":
        n = p.get("number")
        return int(n) if _num(n) and float(n).is_integer() and abs(n) < 2 ** 53 else n
    if kind == "bool":
        return p.get("bool")
    if kind == "text":
        return p.get("text")
    if kind == "null":
        return None
    missing.append(f"projection_field_unavailable:{path}.{p.get('name')}")
    return None


def _params(params, path: str, missing: list) -> dict:
    out = {}
    for p in params or []:
        out[p.get("name")] = _param_value(p, path, missing)
    return out


def _args(arguments, missing: list) -> list:
    out = []
    for a in arguments or []:
        kind = a.get("kind")
        if kind == "positional":
            out.append(a.get("value"))
        elif kind == "option":
            out.append(f"--{a.get('name')}={a.get('value')}")
        elif kind == "flag":
            out.append(f"--{a.get('name')}")
        else:
            missing.append(f"projection_field_unavailable:open.arguments[{a.get('position')}]")
            break
    return out


def _put(d: dict, key, value) -> None:
    if value is not None and value != "" and value != [] and value is not False:
        d[key] = value


def projection_segment(projection: dict, rev: dict, seg: dict, verified: bool) -> dict:
    missing = []
    st, sizing, risk = projection.get("strategy") or {}, projection.get("sizing") or {}, projection.get("risk") or {}
    stops, close = projection.get("stops") or {}, projection.get("close") or {}
    regime, opn = projection.get("regime") or {}, projection.get("open") or {}
    prov = projection.get("provenance") or {}
    strategy = {"id": st.get("strategy_id"), "type": st.get("type"), "platform": st.get("platform"),
                "script": st.get("script")}
    _put(strategy, "symbol", st.get("symbol"))
    _put(strategy, "timeframe", st.get("timeframe"))
    _put(strategy, "paper_source", st.get("paper_source"))
    if st.get("storage_strategy_id") and st.get("storage_strategy_id") != st.get("strategy_id"):
        strategy["storage_strategy_id"] = st.get("storage_strategy_id")
    strategy["args"] = _args(opn.get("arguments"), missing)
    ref = opn.get("open_strategy") or {}
    if ref.get("name"):
        strategy["open_strategy"] = {"name": ref["name"], "params": _params(ref.get("params"), "open.open_strategy.params", missing)}
    cref = close.get("close_strategy")
    if cref:
        strategy["close_strategy"] = {"name": cref.get("name"),
                                      "params": _params(cref.get("params"), "close.close_strategy.params", missing)}
    if close.get("close_profile"):
        missing.append("projection_field_unavailable:close.close_profile")
    if close.get("user_defaults"):
        missing.append("projection_field_unavailable:close.user_defaults")
    _put(strategy, "resting_tp_trade_through", close.get("resting_tp_trade_through"))
    _put(strategy, "capital", sizing.get("capital"))
    _put(strategy, "capital_pct", sizing.get("capital_pct"))
    _put(strategy, "initial_capital", sizing.get("initial_capital"))
    _put(strategy, "leverage", sizing.get("leverage"))
    _put(strategy, "sizing_leverage", sizing.get("sizing_leverage"))
    _put(strategy, "margin_per_trade_usd", sizing.get("margin_per_trade_usd"))
    _put(strategy, "risk_per_trade_pct", sizing.get("risk_per_trade_pct"))
    _put(strategy, "margin_mode", sizing.get("margin_mode"))
    _put(strategy, "allow_scale_in", sizing.get("allow_scale_in"))
    _put(strategy, "scale_in", sizing.get("scale_in"))
    _put(strategy, "max_drawdown_pct", risk.get("max_drawdown_pct"))
    strategy["circuit_breaker"] = bool(risk.get("circuit_breaker_enabled"))
    if risk.get("circuit_breaker_enabled"):
        _put(strategy, "cb_drawdown_cooldown_minutes", risk.get("cb_drawdown_cooldown_minutes"))
        _put(strategy, "cb_loss_streak_threshold", risk.get("cb_loss_streak_threshold"))
        _put(strategy, "cb_loss_streak_cooldown_minutes", risk.get("cb_loss_streak_cooldown_minutes"))
    _put(strategy, "paused", risk.get("paused"))
    _put(strategy, "hedge", risk.get("hedge"))
    for key in STOP_SCALAR_KEYS + STOP_REGIME_KEYS + ("trailing_stop_min_move_pct",):
        if stops.get(key) is not None:
            strategy[key] = stops[key]
    _put(strategy, "atr_method", stops.get("atr_method"))
    _put(strategy, "live_atr_stop", stops.get("live_atr_stop"))
    _put(strategy, "direction", opn.get("effective_direction"))
    _put(strategy, "invert_signal", opn.get("invert_signal"))
    _put(strategy, "htf_filter", opn.get("htf_filter"))
    _put(strategy, "closed_bar_decisions", opn.get("closed_bar_decisions"))
    if opn.get("interval_seconds"):
        strategy["interval_seconds"] = opn["interval_seconds"]
    _put(strategy, "allow_no_edge", opn.get("allow_no_edge"))
    if opn.get("replay_sharing") not in (None, "", "none"):
        strategy["replay_sharing"] = opn["replay_sharing"]
    _put(strategy, "replay_source_id", opn.get("replay_source_id"))
    _put(strategy, "theta_harvest", opn.get("theta_harvest"))
    _put(strategy, "futures", opn.get("futures"))
    for src, dst in (("allowed_regimes", "allowed_regimes"), ("regime_gate_on_failure", "regime_gate_on_failure"),
                     ("regime_gate_window", "regime_gate_window"), ("regime_atr_window", "regime_atr_window"),
                     ("regime_directional_window", "regime_directional_window"), ("regime_side", "regime_side"),
                     ("allow_uncertified_regime_side", "allow_uncertified_regime_side"),
                     ("directional_policy", "regime_directional_policy"),
                     ("window_divergence", "regime_window_divergence"),
                     ("profile_allocation", "regime_profile_allocation"), ("hurst_gate", "hurst_gate")):
        _put(strategy, dst, regime.get(src))
    if projection.get("unsupported"):
        for item in projection["unsupported"]:
            missing.append(f"projection_unsupported:{item}")
    source = f"settings journal revision {rev.get('revision_seq')} of owner {rev.get('owner_key')} (projection {seg['digest']})"

    def resolved(key):
        if key == "leverage":
            return sizing.get("leverage")
        if key == "max_drawdown_pct":
            return risk.get("max_drawdown_pct")
        return stops.get(key)

    raw_fields, resolved_fields = {}, {}
    for key in STOP_SCALAR_KEYS + STOP_REGIME_KEYS + STOP_GEOMETRY_KEYS:
        value = resolved(key)
        resolved_fields[key] = {"status": "verified", "source": source + f" field {key}", "value": value}
        if key == "stop_loss_atr_mult" and prov.get("stops.stop_loss_atr_mult") in (
                "configured", "absent", "applied_default", "retained"):
            explicit = prov["stops.stop_loss_atr_mult"] == "configured"
            raw_fields[key] = {"status": "verified", "source": source + " provenance stops.stop_loss_atr_mult",
                               "present": explicit, "value": value if explicit else None}
        elif key == "leverage" and prov.get("sizing.leverage") in ("configured", "applied_default"):
            explicit = prov["sizing.leverage"] == "configured" and value is not None
            raw_fields[key] = {"status": "verified", "source": source + " provenance sizing.leverage",
                               "present": explicit, "value": value if explicit else None}
        else:
            raw_fields[key] = {"status": "unverified", "source": f"projection_field_unavailable:raw.{key}",
                               "present": value is not None, "value": value}
    lev_prov = prov.get("sizing.leverage")
    origin = ({"status": "verified", "source": source + " provenance sizing.leverage",
               "value": "config" if lev_prov == "configured" else "default"}
              if lev_prov in ("configured", "applied_default") else
              {"status": "unverified", "source": "projection_field_unavailable:provenance.sizing.leverage", "value": None})
    window = regime.get("regime_atr_window")
    out = {
        "effective_from": iso(seg["first_at"]),
        "effective_to": iso(seg["last_at"]),
        "strategy": strategy,
        "regime": regime.get("resolved") or {},
        "portfolio_risk": risk.get("partition_risk") or {},
        "status": "verified" if verified and not missing else "unverified",
        "rule": "settings_journal_segment",
        "evidence": (f"journal segment {seg['run_id']}/{seg['start_seq']} boundaries {seg['first_seq']}..{seg['last_seq']} "
                     f"bound to revision {rev.get('revision_seq')}; projection digest verified"),
        "basis": "loader_resolved",
        "stop_defaults": {k: {"status": "unverified", "source": f"projection_field_unavailable:{k}", "present": False,
                              "value": None} for k in STOP_DEFAULT_KEYS},
        "atr_defaults": {"root_atr_method": {"status": "unverified", "source": "projection_field_unavailable:root_atr_method",
                                             "present": False, "value": None}},
        "stop_evidence": {"raw_fields": raw_fields, "resolved_fields": resolved_fields, "leverage_origin": origin,
                          "regime_atr_window": {"status": "unverified",
                                                "source": "projection_field_unavailable:raw.regime_atr_window",
                                                "present": bool(window), "value": window or None}},
        "projection_unavailable": sorted(set(missing)),
        "journal": {"run_id": seg["run_id"], "segment_start_seq": seg["start_seq"], "revision_seq": seg["revision_seq"],
                    "projection_digest": seg["digest"], "source_commit": seg["source_commit"]},
    }
    return out


def derive_coverage(doc: dict, start: int, end: int, bar_seconds: Optional[float]) -> dict:
    ev = contract.adopted_evidence(doc)
    reasons = []
    out = {"status": "missing", "reasons": reasons, "window_start": None, "window_end": iso(end),
           "rule": "one valid journal segment must span one bar before the interval start through the interval end",
           "covering": None, "transition": [], "segments": []}
    if bar_seconds is None or bar_seconds <= 0:
        reasons.append("warmup_bar_unknown")
        window_start = start
    else:
        window_start = start - int(round(bar_seconds * NS))
    out["window_start"] = iso(window_start)
    if ev is None:
        reasons.append("legacy_export_has_no_adopted_evidence")
        return out
    if ev["status"] != "available":
        reasons.append(ev["reason"])
        for g in ev["gaps"]:
            reasons.append(g.get("reason"))
        out["reasons"] = sorted(set(r for r in reasons if r))
        return out
    owner = ev.get("owner") or {}
    for e in owner.get("events") or []:
        if e.get("event") == "retired" and parse_instant(e.get("at"), "owner retirement") <= end:
            reasons.append("owner_retired")
    segs = []
    for raw in ev["segments"]:
        rec = _segment_record(ev, raw)
        overlaps = rec["first_at"] < end and rec["last_at"] > window_start
        out["segments"].append({"run_id": rec["run_id"], "segment_start_seq": rec["start_seq"],
                                "first_at": iso(rec["first_at"]), "last_at": iso(rec["last_at"]),
                                "valid": rec["invalid"] is None, "invalid_reason": raw["invalid_reason"] or rec["invalid"],
                                "projection_digest": rec["digest"], "overlaps_window": overlaps})
        if rec["invalid"] is not None:
            if overlaps:
                reasons.append(rec["invalid"])
            continue
        segs.append(rec)
    covering = [s for s in segs if s["first_at"] <= window_start and s["last_at"] >= end]
    overlapping = [s for s in segs if s["first_at"] < end and s["last_at"] > start]
    if covering and "owner_retired" not in reasons:
        out["status"] = "covered"
        out["covering"] = covering[0]
        out["reasons"] = []
        return out
    digests = {s["digest"] for s in overlapping}
    if len(overlapping) > 1 and len(digests) > 1:
        out["status"] = "transition"
        out["transition"] = overlapping
    for g in ev["gaps"]:
        at = parse_instant(g.get("at"), "gap time")
        if window_start <= at <= end:
            reasons.append(g.get("reason"))
    for t in ev.get("trims") or []:
        until = "last_boundary_at" if t["first_boundary_seq"] == t["segment_start_seq"] else "next_boundary_at"
        if (parse_instant(t["first_boundary_at"], "removed range") <= end
                and parse_instant(t[until], "removed range") > window_start):
            reasons.append(RETENTION_REMOVED)
    runs = {s["run_id"] for s in segs if s["first_at"] < end and s["last_at"] > window_start}
    if len(runs) > 1:
        reasons.append("restart")
    if not segs:
        reasons.append("no_sealed_boundary")
    reasons.append("no_covering_segment")
    out["reasons"] = sorted(set(r for r in reasons if r))
    return out


def _revision(ev: dict, seq) -> Optional[dict]:
    for r in ev["revisions"]:
        if r.get("revision_seq") == seq:
            return r
    return None


def derive_historical_configuration(doc: dict, coverage: dict) -> dict:
    ev = contract.adopted_evidence(doc)
    timeline = []
    reasons = list(coverage["reasons"])
    if coverage["status"] == "covered":
        seg = coverage["covering"]
        rev = _revision(ev, seg["revision_seq"])
        why = _projection_ok(rev, seg["digest"], seg["source_commit"])
        if why:
            reasons.append(why)
        else:
            timeline.append(projection_segment(json.loads(rev["projection_json"]), rev, seg, True))
            reasons.extend(timeline[-1]["projection_unavailable"])
    elif coverage["status"] == "transition":
        for seg in coverage["transition"]:
            rev = _revision(ev, seg["revision_seq"])
            why = _projection_ok(rev, seg["digest"], seg["source_commit"])
            if why:
                reasons.append(why)
                timeline = []
                break
            timeline.append(projection_segment(json.loads(rev["projection_json"]), rev, seg, False))
    status = "verified" if coverage["status"] == "covered" and timeline and timeline[0]["status"] == "verified" else (
        "transition" if coverage["status"] == "transition" and timeline else "unverified")
    return {"timeline": timeline,
            "coverage": {"status": status, "journal_coverage": coverage["status"],
                         "reasons": sorted(set(reasons)), "window_start": coverage["window_start"],
                         "window_end": coverage["window_end"], "rule": coverage["rule"],
                         "segments": coverage["segments"]},
            "source": "adopted_evidence"}


def _cut_check(ev: dict, seg: dict) -> Optional[dict]:
    for c in ev["cut_checks"]:
        if c["run_id"] == seg["run_id"] and c["boundary_seq"] == seg["start_seq"]:
            return c
    return None


def _anchor_of(seg: dict) -> dict:
    raw = seg["first"].get("cash_anchor") or ""
    try:
        return json.loads(raw) if raw else {}
    except ValueError:
        return {"status": "unknown", "reason": "anchor_unreadable"}


def _replay(base: float, events: list, after_rowid: int, until: int) -> float:
    return base + math.fsum(e["delta"] for e in events if e["rowid"] > after_rowid and e["ts"] < until)


def _cash_path_anchor(ev: dict, events: list, coverage: dict, start: int, tol: float) -> dict:
    seg = coverage.get("covering")
    if seg is None:
        return {"ok": False, "reasons": ["anchor_unknown:no_covering_segment"]}
    anchor = _anchor_of(seg)
    if anchor.get("status") != "proven":
        return {"ok": False, "reasons": [f"anchor_unknown:{anchor.get('reason') or 'unproven'}"]}
    check = _cut_check(ev, seg)
    if check is None:
        return {"ok": False, "reasons": ["anchor_unknown:cut_check_missing"]}
    reasons = []
    cut = check["anchor_cut"]
    max_row = cut["max_row_id"]
    if not check["match"]:
        reasons.append("ledger_cut_mismatch")
    if sum(1 for e in events if e["rowid"] <= max_row) != cut["rows"]:
        reasons.append("ledger_cut_mismatch")
    cutoff = parse_instant(cut["effective_cutoff"], "anchor cutoff")
    late = sorted(e["event_key"] for e in events if e["rowid"] > max_row and e["ts"] < cutoff)
    if check["late_rows"] or late or sorted(check["late_rows"]) != late:
        reasons.append("late_backdated_posting")
    if any(e["rowid"] <= max_row and e["ts"] >= start for e in events):
        reasons.append("in_cut_row_after_start")
    base = check["anchor_cash"]
    if not _num(base) or not _num(anchor.get("cash")) or base != anchor["cash"]:
        reasons.append("anchor_unknown:anchor_cash_unbound")
    out = {"ok": False, "reasons": sorted(set(reasons)), "anchor": {"run_id": seg["run_id"], "boundary_seq": seg["start_seq"],
                                                                     "cash": base, "max_row_id": max_row}}
    if reasons:
        return out
    for row, at_text in ((seg["first"], seg["first"]["boundary_at"]), (seg["last"], seg["last"]["boundary_at"])):
        at = parse_instant(at_text, "boundary_at")
        book = row.get("book_cash")
        if not _num(book) or abs(_replay(base, events, max_row, at) - book) > tol:
            out["reasons"] = ["book_cash_replay_mismatch"]
            return out
    out.update(ok=True, value=_replay(base, events, max_row, start), cut_ok=True)
    return out


def _cash_path_seed(ev: dict, events: list, coverage: dict, start: int, tol: float) -> dict:
    cash_events = sorted(ev["cash_events"], key=lambda c: (parse_instant(c["at"], "cash event"), c["run_id"], c["event_seq"]))
    if not cash_events or cash_events[0].get("reason") != "new_book_seed":
        return {"ok": False, "reasons": ["incomplete_prefix"]}
    seed = cash_events[0]
    seed_at = parse_instant(seed["at"], "seed time")
    if seed.get("proven") != 1 or seed.get("before_cash") is not None or not _num(seed.get("after_cash")):
        return {"ok": False, "reasons": ["unproven_cash_event"]}
    if any(e["ts"] < seed_at for e in events):
        return {"ok": False, "reasons": ["incomplete_prefix"]}
    for g in ev["gaps"]:
        at = parse_instant(g.get("at"), "gap time")
        if seed_at <= at < start and g.get("reason") in PREFIX_BREAKING_GAPS:
            return {"ok": False, "reasons": ["incomplete_prefix"]}
    first_seen = {}
    for kind in ("segments", "gaps", "cash_events"):
        for item in ev[kind]:
            run = item.get("run_id")
            at_text = item["first"]["boundary_at"] if kind == "segments" else item.get("at")
            at = parse_instant(at_text, "run activity")
            if seed_at <= at < start:
                first_seen[run] = min(first_seen.get(run, at), at)
    for t in ev.get("trims") or []:
        at = parse_instant(t["first_boundary_at"], "run activity")
        if seed_at <= at < start:
            first_seen[t["run_id"]] = min(first_seen.get(t["run_id"], at), at)
    runs = sorted(first_seen, key=lambda r: first_seen[r])
    for run in runs[:-1]:
        if not any(g.get("run_id") == run and g.get("reason") == CLEAN_SHUTDOWN_GAP for g in ev["gaps"]):
            return {"ok": False, "reasons": ["incomplete_prefix"]}

    def replay(until):
        cash = seed["after_cash"] + math.fsum(e["delta"] for e in events if e["ts"] < until)
        for c in cash_events[1:]:
            at = parse_instant(c["at"], "cash event")
            if at < until:
                cash += c["after_cash"] - c["before_cash"]
        return cash

    for c in cash_events[1:]:
        at = parse_instant(c["at"], "cash event")
        if at >= start:
            break
        if c.get("proven") != 1 or not _num(c.get("before_cash")) or not _num(c.get("after_cash")):
            return {"ok": False, "reasons": ["unproven_cash_event"]}
        if abs(replay(at) - c["before_cash"]) > tol:
            return {"ok": False, "reasons": ["book_cash_replay_mismatch"]}
    checked = 0
    books = [(row["boundary_at"], row.get("book_cash")) for raw in ev["segments"] if raw["valid"]
             for row in (raw["first"], raw["last"])]
    books += [(t[f"{end}_boundary_at"], float(t[f"{end}_book_cash"])) for t in ev.get("trims") or []
              if t["first_boundary_seq"] == t["segment_start_seq"] for end in ("first", "last")]
    for at_text, book in books:
        at = parse_instant(at_text, "boundary_at")
        if seed_at <= at <= start:
            checked += 1
            if not _num(book) or abs(replay(at) - book) > tol:
                return {"ok": False, "reasons": ["book_cash_replay_mismatch"]}
    if checked == 0:
        return {"ok": False, "reasons": ["book_cash_unavailable"]}
    return {"ok": True, "reasons": [], "value": replay(start), "seed": {"run_id": seed["run_id"], "event_seq": seed["event_seq"]}}


def _inventory(events: list, start: int, qty_tol: float, cut_ok: bool) -> dict:
    positions, unresolved = {}, []
    for e in events:
        if e["ts"] >= start:
            continue
        ev = e["event"]
        kind = _field(ev, "event_kind")
        if kind == "funding":
            continue
        pid = _field(ev, "position_id")
        qty = _field(ev, "quantity")
        side = (_field(ev, "side") or "").strip().lower()
        if kind not in ("non_close", "scale_in", "close") or not pid or not _num(qty) or side not in ("buy", "sell"):
            unresolved.append(e["event_key"])
            continue
        pos = positions.setdefault(pid, {"open_side": None, "qty": 0.0})
        if kind in ("non_close", "scale_in"):
            if pos["open_side"] is None:
                pos["open_side"] = side
            elif pos["open_side"] != side:
                unresolved.append(e["event_key"])
                continue
            pos["qty"] += qty
        else:
            if pos["open_side"] is None or pos["open_side"] == side:
                unresolved.append(e["event_key"])
                continue
            pos["qty"] -= qty
    non_flat = sorted(pid for pid, p in positions.items() if abs(p["qty"]) > qty_tol)
    signed = math.fsum((1.0 if p["open_side"] == "buy" else -1.0) * p["qty"] for p in positions.values()
                       if abs(p["qty"]) > qty_tol)
    reasons = []
    if not cut_ok:
        reasons.append("ledger_cut_unproven")
    if unresolved:
        reasons.append("unresolved_position_identity")
    verified = not reasons
    return {"quantity": (0.0 if not non_flat else signed) if verified else None,
            "status": "verified" if verified else "unverified",
            "rule": "booked_ledger_replay",
            "evidence": ("per-position replay of every booked event before the interval start inside a proven ledger "
                         "cut" if verified else "per-position inventory is not proven: " + ", ".join(reasons)),
            "reasons": reasons, "non_flat_positions": non_flat if verified else [],
            "unresolved_event_keys": sorted(unresolved)}


def derive_starting_state(doc: dict, coverage: dict, start: int, tolerances: dict) -> dict:
    ev = contract.adopted_evidence(doc)
    events = _events(doc)
    tol = tolerances["money_absolute"]
    if ev is None or ev["status"] != "available":
        reason = "legacy_export_has_no_adopted_evidence" if ev is None else f"anchor_unknown:{ev['reason']}"
        a = {"ok": False, "reasons": [reason]}
        b = {"ok": False, "reasons": []}
    else:
        a = _cash_path_anchor(ev, events, coverage, start, tol)
        b = {"ok": False, "reasons": []} if a["ok"] else _cash_path_seed(ev, events, coverage, start, tol)
    if a["ok"]:
        cash = {"value": a["value"], "status": "verified", "rule": JOURNAL_ANCHOR_RULE,
                "evidence": (f"journal anchor {a['anchor']['run_id']}/{a['anchor']['boundary_seq']} cash "
                             f"{a['anchor']['cash']!r} plus the ledger delta of every row after its cut and before "
                             "the interval start; the ledger cut, late rows and book cash replay are verified"),
                "rule_inputs": {"anchor": a["anchor"]}, "reasons": []}
    elif b["ok"]:
        cash = {"value": b["value"], "status": "verified", "rule": JOURNAL_SEED_RULE,
                "evidence": "proven new-book seed plus complete booked history and proven cash events before the interval start",
                "rule_inputs": {"seed": b["seed"]}, "reasons": []}
    else:
        cash = {"value": None, "status": "unverified", "rule": JOURNAL_ANCHOR_RULE,
                "evidence": "starting cash is not proven: " + ", ".join(sorted(set(a["reasons"] + b["reasons"]))),
                "rule_inputs": {}, "reasons": sorted(set(a["reasons"] + b["reasons"]))}
    inv = _inventory(events, start, tolerances["quantity_absolute"], bool(a.get("cut_ok")))
    return {
        "cash_usd": cash,
        "inventory": inv,
        "pending_decision": {"value": "none", "status": "verified", "rule": "signal_replay",
                             "evidence": "the comparator recomputes the strategy signal on the last warm-up bar from frozen candles"},
    }


def input_version_for(doc: dict) -> int:
    if doc["schema_version"] >= contract.ENGINE_EVIDENCE_VERSION:
        return ENGINE_INPUT_VERSION
    return CONTROL_INPUT_VERSION if doc["schema_version"] >= contract.CONTROL_EVIDENCE_VERSION else LEGACY_INPUT_VERSION


def _control_int(row: dict, key: str):
    v = row.get(key)
    return v if isinstance(v, int) and not isinstance(v, bool) else None


def _control_record(raw: dict, owner_key, partition: str) -> dict:
    row = raw.get("row") or {}
    boundary = raw.get("boundary")
    rec = {"row": row, "problems": []}
    bad = rec["problems"]
    for key in CONTROL_ROW_INTS:
        if _control_int(row, key) is None:
            bad.append(f"field_malformed:{key}")
    for key in CONTROL_ROW_TEXT:
        if not isinstance(row.get(key), str):
            bad.append(f"field_malformed:{key}")
    if bad:
        return rec
    rec.update(run_id=row["run_id"], span_seq=row["span_seq"], boundary_seq=row["boundary_seq"])
    try:
        rec["from"] = parse_instant(row["covered_from"], "covered_from")
        rec["to"] = parse_instant(row["covered_to"], "covered_to")
    except EvidenceError:
        bad.append("coverage_time_unreadable")
        return rec
    try:
        rec["breaks"] = json.loads(row["breaks"])
        rec["controls"] = json.loads(row["controls"])
    except ValueError:
        bad.append("record_json_unreadable")
        return rec
    if not isinstance(rec["breaks"], list) or not isinstance(rec["controls"], dict):
        bad.append("record_json_unreadable")
        return rec
    if raw.get("binding") != "bound" or not isinstance(boundary, dict):
        bad.append(f"boundary_{raw.get('binding') or 'unbound'}")
        return rec
    if owner_key is None or row["owner_key"] != owner_key:
        bad.append("foreign_owner")
    if row["partition"] != partition:
        bad.append("foreign_partition")
    checks = (("record_digest", "boundary_digest"), ("run_id", "run_id"), ("boundary_seq", "boundary_seq"),
              ("generation", "generation"), ("revision_seq", "revision_seq"),
              ("projection_digest", "projection_digest"), ("cycle", "to_cycle"), ("boundary_at", "covered_to"))
    for bkey, rkey in checks:
        if boundary.get(bkey) != row.get(rkey):
            bad.append(f"boundary_mismatch:{bkey}")
    if row["passes"] <= 0 and row["status"] == "complete":
        bad.append("complete_without_passes")
    if rec["to"] < rec["from"]:
        bad.append("coverage_reversed")
    return rec


def _control_unverified(window_start: int, end: int, code: str, reasons: list, records: list) -> dict:
    reasons = sorted(set(r for r in reasons if r))
    return {
        "status": "unverified", "rule": CONTROL_RULE, "reason": code,
        "evidence": "portfolio-control non-intervention is not proven: " + ", ".join(reasons),
        "window_start": iso(window_start), "window_end": iso(end),
        "span": {"status": "incomplete", "reasons": reasons, "records": records},
        "controls": {c: {"status": "unverified", "reason_code": code, "details": reasons} for c in CONTROLS},
    }


def derive_control_evidence(doc: dict, coverage: dict, end: int) -> dict:
    window_start = parse_instant(coverage["window_start"], "window_start")
    ev = contract.control_evidence(doc)
    if ev is None:
        return _control_unverified(window_start, end, CONTROL_INCOMPLETE, ["export_has_no_control_evidence"], [])
    if ev["status"] != "available":
        return _control_unverified(window_start, end, CONTROL_INCOMPLETE, [f"control_evidence_{ev['reason']}"], [])
    if ev.get("row_digests") != "verified":
        return _control_unverified(window_start, end, CONTROL_INCOMPLETE, ["control_row_digests_unverified"], [])
    adopted = contract.adopted_evidence(doc) or {}
    owner_row = (adopted.get("owner") or {}).get("row") or {}
    owner_key = owner_row.get("owner_key")
    if owner_key is None or ev.get("owner_key") != owner_key:
        return _control_unverified(window_start, end, CONTROL_INCOMPLETE, ["foreign_control_evidence"], [])
    partition = doc["selection"]["partition"]
    records = [_control_record(raw, owner_key, partition) for raw in ev["records"]]
    reasons = []
    for rec in records:
        if rec["problems"] and ("from" not in rec or (rec["from"] <= end and rec["to"] >= window_start)):
            reasons.extend(rec["problems"])
    if reasons:
        return _control_unverified(window_start, end, CONTROL_INCOMPLETE, reasons, [])
    span = [r for r in records if r["from"] <= end and r["to"] >= window_start]
    summary = [{"run_id": r["run_id"], "span_seq": r["span_seq"], "boundary_seq": r["boundary_seq"],
                "covered_from": r["row"]["covered_from"], "covered_to": r["row"]["covered_to"],
                "status": r["row"]["status"], "breaks": r["breaks"]} for r in span]
    if not span:
        return _control_unverified(window_start, end, CONTROL_INCOMPLETE, ["no_control_span_in_window"], summary)
    if ev.get("truncated") and min(r["from"] for r in records) > window_start:
        reasons.append("control_records_truncated")
    if len({r["run_id"] for r in span}) > 1:
        reasons.append("restart")
    span.sort(key=lambda r: (r["run_id"], r["span_seq"]))
    for prev, cur in zip(span, span[1:]):
        row = cur["row"]
        if (cur["span_seq"] != prev["span_seq"] + 1 or row["previous_span_seq"] != prev["span_seq"]
                or row["previous_boundary_seq"] != prev["boundary_seq"]
                or row["previous_boundary_digest"] != prev["row"]["boundary_digest"] or cur["from"] != prev["to"]):
            reasons.append("span_chain_gap")
    if span[0]["from"] > window_start or span[-1]["to"] < end:
        reasons.append("window_edge_uncovered")
    covering = coverage.get("covering")
    if covering is None:
        reasons.append("settings_coverage_missing")
    else:
        for r in span:
            if (r["run_id"] != covering["run_id"] or r["row"]["revision_seq"] != covering["revision_seq"]
                    or r["row"]["projection_digest"] != covering["digest"]):
                reasons.append("revision_unbound")
    lanes = []
    for r in span:
        for b in r["breaks"]:
            (lanes if str(b).startswith(CONTROL_LANE_PREFIX) else reasons).append(str(b))
        if r["row"]["status"] != "complete" and not r["breaks"]:
            reasons.append("span_incomplete")
    controls = {}
    for name in CONTROLS:
        codes, details = set(), []
        for r in span:
            agg = r["controls"].get(name)
            if not isinstance(agg, dict):
                codes.add(CONTROL_MISSING)
                details.append(f"{r['run_id']}/{r['boundary_seq']}: no {name} observation")
                continue
            for act in agg.get("actions") or []:
                try:
                    a_from = parse_instant(act.get("from"), "action from")
                    a_to = parse_instant(act.get("to"), "action to")
                except EvidenceError:
                    codes.add(CONTROL_MISSING)
                    details.append(f"{r['run_id']}/{r['boundary_seq']}: unreadable {name} action")
                    continue
                if a_from <= end and a_to >= window_start:
                    codes.add(CONTROL_ACTED)
                    details.append(f"{act.get('from')}..{act.get('to')}: {act.get('detail')}")
            status = agg.get("status")
            if status in CONTROL_STATUS_CODES:
                codes.add(CONTROL_STATUS_CODES[status])
                details.extend(f"{r['run_id']}/{r['boundary_seq']}: {status}: {why}" for why in agg.get("reasons") or [status])
            elif status not in CONTROL_ADMISSIBLE and status != "acted":
                codes.add(CONTROL_MISSING)
                details.append(f"{r['run_id']}/{r['boundary_seq']}: {name} status {status!r} is unknown")
        if reasons:
            codes.add(CONTROL_INCOMPLETE)
            details.extend(reasons)
        if lanes:
            codes.add(CONTROL_UNCOVERED)
            details.extend(lanes)
        code = next((c for c in CONTROL_CODE_PRIORITY if c in codes), None)
        controls[name] = {"status": "verified" if code is None else "unverified", "reason_code": code,
                          "details": sorted(set(details))}
    codes = [c["reason_code"] for c in controls.values() if c["reason_code"]]
    code = next((c for c in CONTROL_CODE_PRIORITY if c in codes), None)
    span_reasons = sorted(set(reasons + lanes))
    return {
        "status": "verified" if code is None else "unverified", "rule": CONTROL_RULE, "reason": code,
        "evidence": (f"{len(span)} bound, contiguous control span(s) of run {span[0]['run_id']} cover the scheduler "
                     f"passes from {iso(span[0]['from'])} through {iso(span[-1]['to'])}; every required control has an "
                     "admissible outcome" if code is None else
                     "portfolio-control non-intervention is not proven: " + ", ".join(sorted(set(codes)))),
        "window_start": iso(window_start), "window_end": iso(end),
        "span": {"status": "complete" if not span_reasons else "incomplete", "reasons": span_reasons,
                 "records": summary},
        "controls": controls,
    }


def derive_capability_evidence(doc: Optional[dict] = None, coverage: Optional[dict] = None, end: Optional[int] = None,
                               input_version: int = LEGACY_INPUT_VERSION) -> dict:
    if input_version < CONTROL_INPUT_VERSION:
        return {"portfolio_controls": {
            "status": "unverified", "rule": CONTROL_REASON, "reason": CONTROL_REASON,
            "evidence": "a cleared latch or an empty event table cannot prove that no portfolio control acted across "
                        "the interval; version 5 inputs never verify control non-intervention"}}
    return {"portfolio_controls": derive_control_evidence(doc, coverage, end)}


def derive_sections(doc: dict, start, end, bar_seconds: Optional[float], tolerances: dict,
                    input_version: Optional[int] = None) -> dict:
    start, end = to_ns(start), to_ns(end)
    if input_version is None:
        input_version = input_version_for(doc)
    coverage = derive_coverage(doc, start, end, bar_seconds)
    sections = {
        "historical_configuration": derive_historical_configuration(doc, coverage),
        "starting_state": derive_starting_state(doc, coverage, start, tolerances),
        "capability_evidence": derive_capability_evidence(doc, coverage, end, input_version),
    }
    if input_version >= ENGINE_INPUT_VERSION:
        sections["decision_engines"] = derive_decision_engines(doc, start, end, bar_seconds)
    return sections


def _engine_record(raw: dict, owner_key: str, partition: str, run_id: str) -> dict:
    row, boundary = raw["row"], raw["boundary"]
    for key in ENGINE_ROW_INTS:
        if _control_int(row, key) is None:
            raise EvidenceError("engine_record_malformed")
    if contract.journal_row_digest(contract.ENGINE_SPAN_TABLE, row) != row.get("record_digest"):
        raise EvidenceError("engine_record_altered")
    if row.get("owner_key") != owner_key or row.get("partition") != partition or row.get("run_id") != run_id:
        raise EvidenceError("foreign_engine_record")
    if boundary is None:
        raise EvidenceError("engine_boundary_missing")
    for bkey, rkey in (("record_digest", "boundary_digest"), ("owner_key", "owner_key"), ("run_id", "run_id"),
                       ("boundary_seq", "boundary_seq"), ("boundary_at", "covered_to")):
        if boundary.get(bkey) != row.get(rkey):
            raise EvidenceError("engine_boundary_mismatch")
    if row.get("status") != "complete":
        raise EvidenceError("engine_span_incomplete")
    changes = [(parse_instant(c["at"], "engine change"), c["engine"]) for c in json.loads(row["changes"])]
    if len(changes) != row["change_count"]:
        raise EvidenceError("engine_record_malformed")
    return {"row": row, "seq": row["boundary_seq"], "from": parse_instant(row["covered_from"], "covered_from"),
            "to": parse_instant(row["covered_to"], "covered_to"), "changes": changes}


def _engine_chain_timeline(ev: dict, chain: dict, owner_key: str, partition: str, cut: Optional[dict]) -> dict:
    if not chain["valid"]:
        raise EvidenceError(chain["invalid_reason"] or "engine_chain_invalid")
    run_id, start_seq = chain["run_id"], chain["chain_start_seq"]
    first = _engine_record(chain["first"], owner_key, partition, run_id)
    last = _engine_record(chain["last"], owner_key, partition, run_id)
    if cut is None or cut["last_boundary_seq"] < start_seq:
        first_seq, previous, base = start_seq, "", 0
    else:
        first_seq, previous = cut["next_boundary_seq"], cut["last_boundary_digest"]
        base = first["row"]["changes_total"] - first["row"]["change_count"]
        if (first["row"]["covered_from"] != cut["last_boundary_at"] or base < 0
                or first["row"]["boundary_digest"] != cut["next_boundary_digest"]):
            raise EvidenceError("engine_span_chain_broken")
    if (first["seq"] != first_seq or chain["min_boundary_seq"] != first_seq or last["seq"] != chain["max_boundary_seq"]
            or chain["boundaries"] != last["seq"] - first["seq"] + 1 or first["row"]["chain_start_seq"] != start_seq
            or last["row"]["chain_start_seq"] != start_seq or first["row"]["previous_boundary_digest"] != previous):
        raise EvidenceError("engine_chain_mismatch")
    timeline = [(first["from"], first["row"]["engine_from"])] if first["row"]["engine_from"] else []
    seen, total, at = set(), base, first["from"]
    spans = sorted((_engine_record(raw, owner_key, partition, run_id) for raw in ev["changes"]
                    if raw["row"].get("run_id") == run_id and raw["row"].get("chain_start_seq") == start_seq),
                   key=lambda r: r["seq"])
    covered_from = first["from"]
    if spans and ev["truncated"]:
        total = spans[0]["row"]["changes_total"] - spans[0]["row"]["change_count"]
        if total > base:
            covered_from = at = spans[0]["from"]
            timeline = [(covered_from, spans[0]["row"]["engine_from"])]
    for span in spans:
        before = timeline[-1][1] if timeline else ""
        total += len(span["changes"])
        if span["seq"] in seen or not first["seq"] <= span["seq"] <= last["seq"] or span["row"]["engine_from"] != before:
            raise EvidenceError("engine_change_missing")
        if span["row"]["changes_total"] != total or not span["changes"]:
            raise EvidenceError("engine_change_missing")
        seen.add(span["seq"])
        for change_at, engine in span["changes"]:
            if engine not in ENGINES or engine == (timeline[-1][1] if timeline else ""):
                raise EvidenceError("engine_change_invalid")
            if not max(at, span["from"]) <= change_at <= span["to"]:
                raise EvidenceError("engine_change_out_of_order")
            timeline.append((change_at, engine))
            at = change_at
        if span["row"]["engine_to"] != timeline[-1][1]:
            raise EvidenceError("engine_change_missing")
    if last["row"]["changes_total"] != total or chain["changes"] != total - base or last["row"]["engine_to"] != (
            timeline[-1][1] if timeline else ""):
        raise EvidenceError("engine_change_missing")
    return {"from": covered_from, "to": last["to"], "timeline": timeline}


def _engine_owner(doc: dict, ev: dict) -> tuple[Optional[str], Optional[str]]:
    if ev["status"] != "available":
        return None, ev["reason"]
    if ev["row_digests"] != "verified":
        return None, "engine_row_digests_unverified"
    owner_row = ((contract.adopted_evidence(doc) or {}).get("owner") or {}).get("row") or {}
    owner_key, sel = owner_row.get("owner_key"), doc["selection"]
    if (not owner_key or ev["owner_key"] != owner_key or owner_row.get("partition") != sel["partition"]
            or owner_row.get("storage_strategy_id") != sel["storage_strategy_id"]):
        return None, "foreign_engine_evidence"
    return owner_key, None


def _engine_timelines(doc: dict, ev: dict, owner_key: str, reasons: set):
    adopted = contract.adopted_evidence(doc)
    for chain in ev["chains"]:
        try:
            got = _engine_chain_timeline(ev, chain, owner_key, doc["selection"]["partition"],
                                         journal_cut(adopted, chain["run_id"]))
        except EvidenceError as exc:
            reasons.add(str(exc))
        except (KeyError, TypeError, ValueError):
            reasons.add("engine_record_malformed")
        else:
            yield chain, got


def last_engine_switch(doc: dict, run_id: str, end: int) -> Optional[dict]:
    ev = contract.engine_evidence(doc)
    if ev is None:
        return None
    owner_key, _ = _engine_owner(doc, ev)
    if owner_key is None:
        return None
    for chain, got in _engine_timelines(doc, ev, owner_key, set()):
        if chain["run_id"] != run_id or got["from"] >= end or got["to"] < end:
            continue
        timeline = [e for e in got["timeline"] if e[0] < end]
        for (_, before), (at, engine) in reversed(list(zip(timeline, timeline[1:]))):
            if before in ENGINES and engine in ENGINES and before != engine:
                return {"at": at, "from": before, "to": engine,
                        "chain": {"run_id": chain["run_id"], "chain_start_seq": chain["chain_start_seq"]}}
        return None
    return None


def derive_decision_engines(doc: dict, start, end, bar_seconds: Optional[float]) -> dict:
    start, end = to_ns(start), to_ns(end)
    bar_known = bar_seconds is not None and bar_seconds > 0
    window_start = start - int(round(bar_seconds * NS)) if bar_known else start
    out = {"status": ENGINE_UNPROVEN, "engines": [], "timeline": [], "reasons": [], "window_start": iso(window_start),
           "window_end": iso(end), "rule": ENGINE_RULE, "chain": None}
    ev = contract.engine_evidence(doc)
    if ev is None:
        out.update(status=ENGINE_ASSUMED, engines=["python"], reasons=["export_has_no_engine_history"], rule=ENGINE_LEGACY_RULE)
        return out

    def unproven(*reasons) -> dict:
        out["reasons"] = sorted(set(reasons))
        return out

    if not bar_known:
        return unproven("warmup_bar_unknown")
    owner_key, refusal = _engine_owner(doc, ev)
    if refusal is not None:
        return unproven(refusal)
    reasons = set()
    for chain, got in _engine_timelines(doc, ev, owner_key, reasons):
        if got["from"] > window_start or got["to"] < end:
            continue
        before = [e for e in got["timeline"] if e[0] <= window_start]
        if not before:
            return unproven("engine_unknown_at_window_start")
        timeline = [(window_start, before[-1][1])] + [e for e in got["timeline"] if window_start < e[0] < end]
        out.update(status=ENGINE_VERIFIED, engines=sorted({engine for _, engine in timeline}),
                   timeline=[{"from": iso(at), "engine": engine} for at, engine in timeline],
                   chain={"run_id": chain["run_id"], "chain_start_seq": chain["chain_start_seq"],
                          "covered_from": iso(got["from"]), "covered_to": iso(got["to"])})
        return out
    return unproven("no_covering_engine_history", *reasons)


def json_roundtrip(obj):
    return json.loads(json.dumps(obj, allow_nan=False))


def export_binding(doc: dict, export_bytes: bytes, input_version: int = LEGACY_INPUT_VERSION) -> dict:
    ev = contract.adopted_evidence(doc) or {}
    owner_row = (ev.get("owner") or {}).get("row")
    sel = doc["selection"]
    import ledger_compare as lc
    out = {
        "schema": doc["schema"],
        "schema_version": doc["schema_version"],
        "source_kind": contract.source_kind(doc),
        "artifact_sha256": contract.sha256_hex(export_bytes),
        "booked_sections_sha256": lc.booked_sections_sha256(doc),
        "adopted_evidence_sha256": contract.adopted_evidence_sha256(doc),
        "capture_manifest_sha256": contract.capture_manifest_sha256(doc),
        "selection": {k: sel[k] for k in ("partition", "process_strategy_id", "storage_strategy_id", "source_role")},
        "owner": None if not owner_row else {"owner_key": owner_row["owner_key"], "file_id": owner_row["file_id"],
                                             "incarnation": owner_row["incarnation"]},
    }
    if input_version >= CONTROL_INPUT_VERSION:
        out["control_evidence_sha256"] = contract.control_evidence_sha256(doc)
    if input_version >= ENGINE_INPUT_VERSION:
        out["engine_evidence_sha256"] = contract.engine_evidence_sha256(doc)
    return out


def build_input(export_path: str, manifest_path: str, dataset: str, window: str, output_path: str,
                tolerances: dict) -> dict:
    import ledger_compare as lc
    export_bytes, doc = lc.load_export(export_path)
    if doc["schema_version"] < contract.SOURCE_KIND_VERSION:
        raise EvidenceError("a version 5 comparison input needs a version 3 or later export")
    version = input_version_for(doc)
    with open(manifest_path, "rb") as fh:
        manifest_bytes = fh.read()
    manifest = json.loads(manifest_bytes)
    win = (manifest.get("windows") or {}).get(window)
    if not isinstance(win, dict):
        raise EvidenceError(f"market manifest has no window {window!r}")
    start = parse_instant(win.get("start"), "window start")
    end = parse_instant(win.get("end"), "window end")
    out_dir = os.path.dirname(os.path.abspath(output_path))
    rel = os.path.relpath(os.path.abspath(manifest_path), out_dir)
    if rel.startswith(".."):
        raise EvidenceError("the market manifest must sit inside the output directory so the input can name it relatively")
    sections = derive_sections(doc, start, end, manifest_bar_seconds(manifest), tolerances, version)
    return json_roundtrip({
        "schema": INPUT_SCHEMA,
        "schema_version": version,
        "description": f"Written by {BUILDER} from adopted export evidence; every section is re-derived by the comparator.",
        "export": export_binding(doc, export_bytes, version),
        "market": {"manifest": {"path": rel, "sha256": contract.sha256_hex(manifest_bytes)},
                   "dataset": dataset, "window": window},
        "interval": {"start": iso(start), "end": iso(end), "start_inclusive": True, "end_inclusive": False,
                     "evidence": f"the frozen market window {window!r}"},
        "tolerances": {k: {"value": v, "unit": DEFAULT_TOLERANCES[k][1]} for k, v in tolerances.items()},
        **sections,
    })


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(
        description="Build a ledger comparison input from a booked-ledger export's adopted evidence: version 7 from a "
                    "version 5 export (with the engine history), version 6 from a version 4 export (with control proof), version 5 from a version 3 export.")
    parser.add_argument("--export", required=True)
    parser.add_argument("--market-manifest", required=True)
    parser.add_argument("--dataset", required=True)
    parser.add_argument("--window", required=True)
    parser.add_argument("--output", required=True, help="new JSON file; an existing file is never replaced")
    for key, (value, unit) in DEFAULT_TOLERANCES.items():
        parser.add_argument(f"--{key.replace('_', '-')}", type=float, default=value, help=f"tolerance in {unit}")
    args = parser.parse_args(argv)
    tolerances = {k: float(getattr(args, k)) for k in DEFAULT_TOLERANCES}
    if any(not math.isfinite(v) or v < 0 for v in tolerances.values()):
        print("ledger_evidence: tolerances must be finite and non-negative", file=sys.stderr)
        return 2
    try:
        doc = build_input(args.export, args.market_manifest, args.dataset, args.window, args.output, tolerances)
        with open(args.output, "x") as fh:
            fh.write(json.dumps(doc, indent=2, allow_nan=False) + "\n")
    except FileExistsError:
        print(f"ledger_evidence: {args.output} exists; refusing to replace it", file=sys.stderr)
        return 2
    except (EvidenceError, contract.ExportContractError, OSError, ValueError) as exc:
        print(f"ledger_evidence: {exc}", file=sys.stderr)
        return 2
    hist = doc["historical_configuration"]["coverage"]
    cash = doc["starting_state"]["cash_usd"]
    controls = doc["capability_evidence"]["portfolio_controls"]
    engines = doc.get("decision_engines") or {}
    print(f"input_version={doc['schema_version']} historical_configuration={hist['status']} cash={cash['status']} "
          f"inventory={doc['starting_state']['inventory']['status']} portfolio_controls={controls['status']}"
          + (f" decision_engines={engines['status']}:{','.join(engines['engines']) or 'none'}" if engines else ""))
    return 0


if __name__ == "__main__":
    sys.exit(main())
