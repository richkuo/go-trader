#!/usr/bin/env python3
"""Offline orchestrator for dashboard backtest drift runs (#2195).

Two subcommands operate strictly inside ``--strategy-dir``:
  - ``plan``: verifies the bound export hash, selects interval candidate(s) using
    existing ``ledger_evidence`` derivations, and discovers a covering frozen
    manifest under an optional ``--frozen-dir``.
  - ``compare``: packages staged market inputs via ``offline_manifest.package_staged``,
    builds version 7 inputs (version 6 from a version 4 export, version 5 from a version 3 export) via
    ``ledger_evidence.build_input``, replays each window on the engine that made its decisions, and runs
    ``ledger_compare.compare`` + ``write_report`` for each candidate attempt.

Never performs network I/O, never reads credentials, never modifies trading state
or configuration.
"""

import argparse
import hashlib
import json
import math
import os
import sys
import tempfile
from typing import Optional

import pandas as pd

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

import ledger_compare as lc
import ledger_evidence as le
import ledger_export_contract as contract
import offline_manifest as om
import strategy_engine

SCHEMA_VERSION = 1
MAX_CANDIDATES_TESTED = 64
MIN_SWITCH_SCORED_BARS = 24
MAX_FROZEN_MANIFESTS = 256
PENDING_DECISION_REASON = "boundary_pending_decision_unmodeled"
ENGINE_UNAVAILABLE_REASON = "strategy_engine_unavailable"
ENGINE_SWITCH_REASON = "engine_switch_moved_start"


class DriftRunError(ValueError):
    pass


def _sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _write_json_atomic(path: str, payload: dict) -> str:
    parent = os.path.dirname(os.path.abspath(path))
    os.makedirs(parent, exist_ok=True)
    text = json.dumps(payload, indent=2, sort_keys=True, allow_nan=False) + "\n"
    data = text.encode("utf-8")
    digest = hashlib.sha256(data).hexdigest()
    fd, tmp = tempfile.mkstemp(prefix="." + os.path.basename(path) + ".", suffix=".tmp", dir=parent)
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(data)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, path)
    except BaseException:
        if os.path.exists(tmp):
            os.unlink(tmp)
        raise
    return digest


def _load_json(path: str, label: str) -> dict:
    try:
        with open(path, "rb") as fh:
            raw = json.load(fh)
    except (OSError, ValueError) as exc:
        raise DriftRunError(f"cannot read {label} {path}: {exc}") from exc
    if not isinstance(raw, dict):
        raise DriftRunError(f"{label} must be a JSON object")
    return raw


def _resolve_tolerances(raw_tol) -> dict:
    tols = {k: float(v[0]) for k, v in le.DEFAULT_TOLERANCES.items()}
    if raw_tol is None:
        return tols
    if not isinstance(raw_tol, dict):
        raise DriftRunError("job.tolerances must be null or an object")
    for k, val in raw_tol.items():
        if k not in tols:
            raise DriftRunError(f"unknown tolerance key {k!r}")
        if val is None:
            continue
        if isinstance(val, bool) or not isinstance(val, (int, float)) or not math.isfinite(val) or val < 0:
            raise DriftRunError(f"invalid tolerance {k}={val!r}")
        tols[k] = float(val)
    return tols


def _extract_projection(doc: dict, seg: Optional[dict] = None) -> dict:
    ev = contract.adopted_evidence(doc) or {}
    if seg is not None:
        rev_seq = seg.get("revision_seq")
        for rev in ev.get("revisions") or []:
            if isinstance(rev, dict) and rev.get("revision_seq") == rev_seq:
                raw_proj = rev.get("projection_json")
                if isinstance(raw_proj, str) and raw_proj.strip():
                    try:
                        parsed = json.loads(raw_proj)
                        if isinstance(parsed, dict):
                            return parsed
                    except ValueError:
                        pass
                elif isinstance(raw_proj, dict):
                    return raw_proj
    cur = (doc.get("current_effective_configuration") or {}).get("projection")
    return cur if isinstance(cur, dict) else {}


def _extract_coin_and_interval(doc: dict, projection: dict) -> tuple[str, str, str]:
    cur_st = (doc.get("current_effective_configuration") or {}).get("strategy") or {}
    st = projection.get("strategy") or {}
    opn = projection.get("open") or {}
    stype = str(st.get("type") or cur_st.get("type") or "").strip().lower()
    args = opn.get("arguments") or []
    pos_args = {}
    for item in args:
        if isinstance(item, dict) and item.get("kind") == "positional":
            pos = item.get("position")
            if isinstance(pos, int):
                pos_args[pos] = str(item.get("value") or "").strip()
    raw_args = cur_st.get("args") or []
    coin = ""
    if 1 in pos_args and pos_args[1]:
        coin = pos_args[1].split("/")[0].strip()
    if not coin and st.get("symbol"):
        coin = str(st["symbol"]).split("/")[0].strip()
    if not coin and cur_st.get("symbol"):
        coin = str(cur_st["symbol"]).split("/")[0].strip()
    if not coin and len(raw_args) > 1:
        coin = str(raw_args[1]).split("/")[0].strip()
    interval = str(st.get("timeframe") or "").strip()
    if not interval and 2 in pos_args:
        interval = pos_args[2]
    if not interval and cur_st.get("timeframe"):
        interval = str(cur_st["timeframe"]).strip()
    if not interval and len(raw_args) > 2:
        interval = str(raw_args[2]).strip()
    return coin, interval, stype


def _segment_summary(seg: Optional[dict], cut: Optional[dict] = None) -> Optional[dict]:
    if not isinstance(seg, dict):
        return None
    first = seg.get("first") or {}
    last = seg.get("last") or {}
    return {
        "run_id": seg.get("run_id"),
        "segment_start_seq": seg.get("segment_start_seq"),
        "revision_seq": seg.get("revision_seq"),
        "projection_digest": seg.get("projection_digest"),
        "first_at": cut["next_boundary_at"] if cut else first.get("boundary_at"),
        "last_at": last.get("boundary_at"),
    }


def _ns_to_ms(ns: int) -> int:
    return ns // 1_000_000


def _ms_to_ns(ms: int) -> int:
    return ms * 1_000_000


def _floor_bar_ms(ms: int, step_ms: int) -> int:
    return (ms // step_ms) * step_ms


def _ceil_bar_ms(ms: int, step_ms: int) -> int:
    return ((ms + step_ms - 1) // step_ms) * step_ms


def _first_start_ns(ns: int, step_ns: int) -> int:
    return -(-ns // step_ns) * step_ns + step_ns


def _raising_engine_switch(doc: dict, seg: dict, first_ns: int, end_ns: int, step_ns: int, max_window_bars: int) -> Optional[dict]:
    switch = le.last_engine_switch(doc, seg.get("run_id"), end_ns)
    if switch is None:
        return None
    normal_ns = max(_first_start_ns(first_ns, step_ns), end_ns - max_window_bars * step_ns)
    limit_ns = _first_start_ns(switch["at"], step_ns)
    if limit_ns <= normal_ns:
        return None
    return {**switch, "limit_ms": _ns_to_ms(limit_ns), "reason": {
        "code": ENGINE_SWITCH_REASON,
        "detail": (f"the strategy engine changed from {switch['from']} to {switch['to']} at {le.iso(switch['at'])}; one engine "
                   f"must cover the window and the bar before it, so the earliest automatic start moved from "
                   f"{le.iso(normal_ns)} to {le.iso(limit_ns)}"),
    }}


def _check_start(doc: dict, s_ms: int, end_ms: int, bar_seconds: float, tolerances: dict) -> tuple[Optional[dict], Optional[dict], list, list]:
    s_ns, e_ns = _ms_to_ns(s_ms), _ms_to_ns(end_ms)
    sections = le.derive_sections(doc, s_ns, e_ns, bar_seconds, tolerances)
    engines = sections.get("decision_engines")
    cov = sections["historical_configuration"]["coverage"]
    inv = sections["starting_state"]["inventory"]
    if cov.get("journal_coverage") != "covered":
        return None, engines, list(cov.get("reasons") or []), []
    non_flat = inv.get("non_flat_positions") or []
    inv_qty = inv.get("quantity")
    is_flat = (
        inv.get("status") == "verified"
        and not non_flat
        and inv_qty is not None
        and abs(float(inv_qty)) <= tolerances["quantity_absolute"]
    )
    if not is_flat:
        if non_flat:
            return None, engines, [], ["non_flat_position_at_boundary"]
        return None, engines, [], list(inv.get("reasons") or [str(inv.get("status") or "inventory_unverified")])
    return {"start": le.iso(s_ns), "end": le.iso(e_ns), "start_ms": s_ms, "end_ms": end_ms}, engines, [], []


def _one_engine_proven(engines: Optional[dict], switch: Optional[dict]) -> bool:
    if engines is None:
        return switch is None
    if engines["status"] != le.ENGINE_VERIFIED or len(engines["engines"]) != 1:
        return False
    return switch is None or all(engines["chain"][k] == v for k, v in switch["chain"].items())


def _discover_frozen_manifest(
    frozen_dir: str,
    coin: str,
    interval: str,
    candle_start_ms: int,
    candle_end_ms: int,
    funding_start_ms: int,
    funding_end_ms: int,
    cutoff_ms: int,
) -> tuple[Optional[dict], str, str]:
    if not frozen_dir or not os.path.isdir(frozen_dir):
        return None, "frozen_inputs_unavailable", "frozen_inputs_dir is not configured or does not exist"
    step_ms = om.INTERVAL_MS[interval]
    try:
        entries = sorted(os.listdir(frozen_dir))
    except OSError as exc:
        return None, "frozen_inputs_unavailable", f"cannot list frozen_inputs_dir: {exc}"

    candidates = []
    for name in entries:
        sub = os.path.join(frozen_dir, name)
        mpath = os.path.join(sub, "manifest.json")
        if os.path.isdir(sub) and os.path.isfile(mpath):
            candidates.append((name, mpath))
            if len(candidates) >= MAX_FROZEN_MANIFESTS:
                break
    if not candidates:
        return None, "frozen_inputs_unavailable", "no frozen manifests found under frozen_inputs_dir"

    saw_stale = False
    stale_detail = ""
    for name, mpath in candidates:
        try:
            m = om.load_manifest(mpath, verify=True)
        except (om.ManifestError, OSError, ValueError):
            continue
        if m.get("venue") != "hyperliquid" or m.get("interval") != interval:
            continue
        ds = next((d for d in m["datasets"] if d.get("coin") == coin), None)
        if ds is None or ds.get("funding") is None:
            continue
        try:
            cdf = om.load_candles(ds)
            fdf = om.load_funding(ds)
        except (om.ManifestError, OSError, ValueError):
            continue
        if cdf.empty or fdf is None or fdf.empty:
            continue
        ts_arr = cdf["timestamp"].to_numpy()
        last_close = int(ts_arr[-1]) + step_ms
        if last_close > cutoff_ms:
            # Skip manifests that include bars closing after cutoff to prevent look-ahead.
            continue
        if last_close < candle_end_ms:
            saw_stale = True
            stale_detail = f"frozen manifest {name!r} ends at {le.iso(_ms_to_ns(last_close))}, before {le.iso(_ms_to_ns(candle_end_ms))}"
            continue
        in_span = (ts_arr >= candle_start_ms) & (ts_arr < candle_end_ms)
        expected_bars = int((candle_end_ms - candle_start_ms) // step_ms)
        span_ts = ts_arr[in_span]
        if len(span_ts) != expected_bars or int(span_ts[0]) != candle_start_ms or int(span_ts[-1]) != candle_end_ms - step_ms:
            continue
        if funding_end_ms > funding_start_ms:
            fcov = om.funding_coverage(fdf, funding_start_ms, funding_end_ms)
            if not fcov.get("complete"):
                continue
        return {
            "name": name,
            "manifest_path": m["path"],
            "manifest_dir": m["base_dir"],
            "provenance": m["provenance"],
            "symbol": ds["symbol"],
            "half_spread_bps": ds["half_spread_bps"],
            "costs": m["costs"],
            "files": {
                "meta": {
                    "path": m["venue_reference"]["meta"]["path"],
                    "sha256": m["venue_reference"]["meta"]["sha256"],
                },
                "candles": {
                    "path": ds["candles"]["path"],
                    "sha256": ds["candles"]["sha256"],
                },
                "funding": {
                    "path": ds["funding"]["path"],
                    "sha256": ds["funding"]["sha256"],
                },
            },
        }, "matched", f"matched frozen manifest {name!r}"

    if saw_stale:
        return None, "market_data_stale", stale_detail
    return None, "frozen_inputs_uncovered", f"no verified frozen manifest covers {coin} {interval} over [{le.iso(_ms_to_ns(candle_start_ms))}, {le.iso(_ms_to_ns(candle_end_ms))})"


def run_plan(strategy_dir: str, frozen_dir: Optional[str] = None) -> dict:
    strategy_dir = os.path.abspath(strategy_dir)
    job = _load_json(os.path.join(strategy_dir, "job.json"), "job.json")
    if job.get("schema_version") != SCHEMA_VERSION:
        raise DriftRunError(f"unsupported job schema_version {job.get('schema_version')!r}")
    strategy_id = str(job.get("strategy_id") or "")
    partition = str(job.get("partition") or "")
    mode = str(job.get("mode") or "strict")
    if not strategy_id or not partition:
        raise DriftRunError("job.json missing strategy_id or partition")
    if mode not in (lc.COMPARISON_MODE_STRICT, lc.COMPARISON_MODE_APPROXIMATE):
        raise DriftRunError(f"invalid mode {mode!r}")

    exp_spec = job.get("export") or {}
    if exp_spec.get("file") != "export.json" or not exp_spec.get("sha256"):
        raise DriftRunError("job.json export must name export.json with sha256")
    export_path = os.path.join(strategy_dir, "export.json")
    actual_export_sha = _sha256_file(export_path)
    if actual_export_sha != exp_spec["sha256"]:
        raise DriftRunError(f"export.json sha256 {actual_export_sha} != job {exp_spec['sha256']}")

    _, doc = lc.load_export(export_path)
    sel = doc.get("selection") or {}
    if sel.get("process_strategy_id") != strategy_id or sel.get("partition") != partition:
        raise DriftRunError("export.json selection does not match job.json strategy_id/partition")

    tolerances = _resolve_tolerances(job.get("tolerances"))
    warmup_bars = int(job.get("warmup_bars", 1500))
    max_window_bars = int(job.get("max_window_bars", 5000))
    max_attempts = max(1, int(job.get("max_interval_attempts", 4)))
    cutoff_ns = le.parse_instant(job.get("cutoff"), "job.cutoff")
    cutoff_ms = _ns_to_ms(cutoff_ns)

    ev = contract.adopted_evidence(doc) or {}
    valid_segments = [s for s in (ev.get("segments") or []) if isinstance(s, dict) and s.get("valid")]
    latest_seg = latest_cut = None
    latest_seg_last_ns = -1
    for seg in valid_segments:
        last_at = (seg.get("last") or {}).get("boundary_at")
        if not last_at:
            continue
        try:
            last_ns = le.parse_instant(last_at, "segment.last.boundary_at")
            cut = le.segment_cut(ev, seg)
        except le.EvidenceError:
            continue
        if latest_seg is None or last_ns > latest_seg_last_ns:
            latest_seg, latest_cut = seg, cut
            latest_seg_last_ns = last_ns

    projection = _extract_projection(doc, latest_seg)
    coin, interval, stype = _extract_coin_and_interval(doc, projection)

    def _finish(plan_doc: dict) -> dict:
        plan_path = os.path.join(strategy_dir, "plan.json")
        sha = _write_json_atomic(plan_path, plan_doc)
        return {"status": "ok", "file": "plan.json", "sha256": sha, "plan": plan_doc}

    base = {
        "schema_version": SCHEMA_VERSION,
        "strategy_id": strategy_id,
        "partition": partition,
        "mode": mode,
        "coin": coin,
        "interval": interval,
        "cutoff": le.iso(cutoff_ns),
        "cutoff_ms": cutoff_ms,
        "warmup_bars": warmup_bars,
        "tolerances": tolerances,
        "export_sha256": actual_export_sha,
        "candidates": [],
        "market_request": None,
        "frozen_match": None,
        "frozen_status": None,
        "frozen_detail": "",
        "coverage": {
            "status": "uncovered",
            "journal_reasons": [],
            "segment": _segment_summary(latest_seg, latest_cut),
        },
        "status": "refused",
        "verdict": "refused",
        "reason_codes": [],
        "reasons": [],
    }

    if stype == "manual":
        base["verdict"] = "unsupported"
        base["reason_codes"] = ["unsupported_owner_manual"]
        base["reasons"] = [{"code": "unsupported_owner_manual", "detail": "manual owner: no signal model"}]
        return _finish(base)

    if interval not in om.INTERVAL_MS:
        base["reason_codes"] = ["timeframe_unsupported"]
        base["reasons"] = [{"code": "timeframe_unsupported", "detail": f"timeframe {interval!r} is not supported for backtest drift"}]
        return _finish(base)

    if not coin:
        base["reason_codes"] = ["coin_unknown"]
        base["reasons"] = [{"code": "coin_unknown", "detail": "cannot resolve strategy coin from adopted projection"}]
        return _finish(base)

    step_ms = om.INTERVAL_MS[interval]
    bar_seconds = step_ms / 1000.0
    end_bar_ms = _floor_bar_ms(cutoff_ms, step_ms)
    base["end_bar_ms"] = end_bar_ms

    interval_req = job.get("interval") or {"kind": "auto"}
    kind = str(interval_req.get("kind") or "auto")
    if kind not in ("auto", "explicit"):
        base["reason_codes"] = ["interval_invalid"]
        base["reasons"] = [{"code": "interval_invalid", "detail": f"unknown interval kind {kind!r}"}]
        return _finish(base)

    candidates = []
    if kind == "explicit":
        try:
            s_ns = le.parse_instant(interval_req.get("start"), "interval.start")
            e_ns = le.parse_instant(interval_req.get("end"), "interval.end")
        except le.EvidenceError as exc:
            base["reason_codes"] = ["interval_invalid"]
            base["reasons"] = [{"code": "interval_invalid", "detail": str(exc)}]
            return _finish(base)
        s_ms, e_ms = _ns_to_ms(s_ns), _ns_to_ms(e_ns)
        if (s_ns % 1_000_000 != 0 or e_ns % 1_000_000 != 0
                or s_ms % step_ms != 0 or e_ms % step_ms != 0
                or s_ms >= e_ms or e_ms > end_bar_ms
                or (e_ms - s_ms) // step_ms > max_window_bars):
            base["reason_codes"] = ["interval_invalid"]
            base["reasons"] = [{
                "code": "interval_invalid",
                "detail": f"explicit interval [{interval_req.get('start')}, {interval_req.get('end')}) must align to {interval}, end <= {le.iso(_ms_to_ns(end_bar_ms))}, and span <= {max_window_bars} bars",
            }]
            return _finish(base)
        sections = le.derive_sections(doc, s_ns, e_ns, bar_seconds, tolerances)
        cov = sections["historical_configuration"]["coverage"]
        cov_status = cov.get("journal_coverage") or cov.get("status")
        base["coverage"] = {
            "status": cov_status,
            "journal_reasons": sorted(set(cov.get("reasons") or [])),
            "segment": _segment_summary(latest_seg, latest_cut),
        }
        if cov.get("journal_coverage") != "covered":
            j_reasons = sorted(set(cov.get("reasons") or []))
            base["reason_codes"] = ["interval_coverage_missing"]
            base["reasons"] = [{
                "code": "interval_coverage_missing",
                "detail": "explicit interval is not covered by adopted settings journal" + (
                    ": " + ", ".join(j_reasons) if j_reasons else ""
                ),
            }]
            return _finish(base)
        candidates.append({"start": le.iso(s_ns), "end": le.iso(e_ns), "start_ms": s_ms, "end_ms": e_ms})
    else:
        if latest_seg is None:
            j_reasons = []
            if ev.get("reason"):
                j_reasons.append(str(ev["reason"]))
            base["coverage"]["journal_reasons"] = sorted(set(j_reasons))
            base["reason_codes"] = ["no_provable_flat_boundary"]
            base["reasons"] = [{
                "code": "no_provable_flat_boundary",
                "detail": "no valid settings journal segment exists" + (": " + ", ".join(j_reasons) if j_reasons else ""),
            }]
            return _finish(base)

        first_at = latest_cut["next_boundary_at"] if latest_cut else latest_seg["first"]["boundary_at"]
        first_ns = le.parse_instant(first_at, "segment.first.boundary_at")
        last_ns = le.parse_instant(latest_seg["last"]["boundary_at"], "segment.last.boundary_at")
        first_ms = _ns_to_ms(first_ns)
        end_ms = min(end_bar_ms, _floor_bar_ms(_ns_to_ms(last_ns), step_ms))
        earliest_start_ms = _ceil_bar_ms(first_ms + step_ms, step_ms)
        switch = _raising_engine_switch(doc, latest_seg, first_ns, _ms_to_ns(end_ms), _ms_to_ns(step_ms), max_window_bars)
        notes = []
        if switch is not None:
            earliest_start_ms = switch["limit_ms"]
            notes = [switch["reason"]]

        def _refuse(code: str, detail: str) -> dict:
            base["reasons"] = [{"code": code, "detail": detail}, *notes]
            base["reason_codes"] = sorted(r["code"] for r in base["reasons"])
            return _finish(base)

        raw_starts = set()
        if earliest_start_ms < end_ms:
            raw_starts.add(earliest_start_ms)
        for ev_row in doc.get("events") or []:
            ts_str = ev_row.get("timestamp")
            if not ts_str:
                continue
            try:
                ev_ms = _ns_to_ms(le.parse_instant(ts_str, "event.timestamp"))
            except le.EvidenceError:
                continue
            after_ms = (ev_ms // step_ms + 1) * step_ms
            if earliest_start_ms <= after_ms < end_ms:
                raw_starts.add(after_ms)

        ordered_starts = sorted(
            s for s in raw_starts
            if s < end_ms and (end_ms - s) // step_ms <= max_window_bars
        )[:MAX_CANDIDATES_TESTED]

        last_cov_reasons = []
        last_inv_reasons = []
        last_engine_reasons = []
        engine_refused = None
        available_bars = None if ordered_starts or switch is None else 0
        for s_ms in ordered_starts:
            cand, engines, cov_reasons, inv_reasons = _check_start(doc, s_ms, end_ms, bar_seconds, tolerances)
            last_cov_reasons.extend(cov_reasons)
            last_inv_reasons.extend(inv_reasons)
            if cand is None:
                continue
            if not _one_engine_proven(engines, switch):
                engine_refused = engine_refused or cand
                last_engine_reasons.extend((engines or {}).get("reasons") or [])
                continue
            if switch is not None and (end_ms - s_ms) // step_ms < MIN_SWITCH_SCORED_BARS:
                available_bars = (end_ms - s_ms) // step_ms
                break
            candidates.append(cand)
            if len(candidates) >= max_attempts:
                break

        if not candidates and engine_refused and switch is None:
            candidates.append(engine_refused)
        if not candidates:
            if available_bars or engine_refused:
                base["coverage"].update(status="covered", journal_reasons=[])
            else:
                base["coverage"]["journal_reasons"] = sorted(set(last_cov_reasons))
            if available_bars is not None:
                return _refuse(lc.ENGINE_MISMATCH, (
                    f"{available_bars} scored bars are available after the strategy engine switch at {le.iso(switch['at'])}; "
                    f"an automatic interval after a switch requires {MIN_SWITCH_SCORED_BARS}"))
            if engine_refused:
                return _refuse(lc.ENGINE_UNPROVEN, (
                    f"no flat start after the strategy engine switch at {le.iso(switch['at'])} has the proof of one engine" + (
                        ": " + ", ".join(sorted(set(last_engine_reasons))) if last_engine_reasons else "")))
            all_reasons = sorted(set(last_cov_reasons + last_inv_reasons))
            return _refuse("no_provable_flat_boundary", (
                "no provable flat bar boundary found inside the latest covered segment" + (
                    ": " + ", ".join(all_reasons) if all_reasons else "")))

        base["reasons"] = notes
        base["reason_codes"] = [r["code"] for r in notes]
        base["coverage"] = {
            "status": "covered",
            "journal_reasons": [],
            "segment": _segment_summary(latest_seg, latest_cut),
        }

    first_start_ms = candidates[0]["start_ms"]
    final_end_ms = candidates[0]["end_ms"]
    candle_start_ms = first_start_ms - warmup_bars * step_ms
    candle_end_ms = final_end_ms
    funding_start_ms = first_start_ms - step_ms + om.HOUR_MS
    funding_end_ms = final_end_ms - step_ms + om.HOUR_MS

    base["candidates"] = candidates
    base["market_request"] = {
        "coin": coin,
        "interval": interval,
        "warmup_bars": warmup_bars,
        "candle_start_ms": candle_start_ms,
        "candle_end_ms": candle_end_ms,
        "candle_start": le.iso(_ms_to_ns(candle_start_ms)),
        "candle_end": le.iso(_ms_to_ns(candle_end_ms)),
        "funding_start_ms": funding_start_ms,
        "funding_end_ms": funding_end_ms,
        "funding_start": le.iso(_ms_to_ns(funding_start_ms)),
        "funding_end": le.iso(_ms_to_ns(funding_end_ms)),
    }

    market_source = str(job.get("market_source") or "auto")
    if market_source in ("auto", "frozen"):
        match, fstatus, fdetail = _discover_frozen_manifest(
            frozen_dir or "",
            coin,
            interval,
            candle_start_ms,
            candle_end_ms,
            funding_start_ms,
            funding_end_ms,
            cutoff_ms,
        )
        base["frozen_match"] = match
        base["frozen_status"] = fstatus
        base["frozen_detail"] = fdetail

    base["status"] = "ready"
    base["verdict"] = "ready"
    return _finish(base)


def _verdict_from_report(report: dict) -> str:
    outcome = report.get("outcome")
    ds = report.get("drift_summary") or {}
    label = ds.get("label")
    if outcome == "strict_success":
        if label == "no_trades":
            return "no_trades"
        if label == "summary_incomplete" or ds.get("summary_complete") is False:
            return "incomplete"
        return "consistent"
    if outcome == "mismatch":
        return "drift" if label == "drift" else "incomplete"
    if outcome in ("refused", "unverified", "incomplete"):
        return outcome
    return "incomplete"


def _collect_reasons(report: dict) -> tuple[list[str], list[dict]]:
    reasons = []
    seen = set()

    def add(code: str, detail: str):
        code = str(code or "").strip()
        if not code:
            return
        key = (code, str(detail or ""))
        if key in seen:
            return
        seen.add(key)
        reasons.append({"code": code, "detail": str(detail or "")})

    elig = report.get("eligibility") or {}
    for r in elig.get("refusals") or []:
        code = r.get("reason_code") or r.get("reason") or "refused"
        add(code, r.get("detail") or "")
    for u in elig.get("unverified") or []:
        code = u.get("reason") or u.get("input") or "unverified"
        detail = ", ".join(u.get("journal_reasons") or []) or str(u.get("input") or "")
        add(code, detail)
    for a in elig.get("approximations") or []:
        code = str(a.get("reason_code") or "")
        if code.startswith("control_"):
            add(code, a.get("assumption") or "")
    ds = report.get("drift_summary") or {}
    for ir in ds.get("incomplete_reasons") or []:
        add(str(ir), "drift summary incomplete")

    codes = sorted({r["code"] for r in reasons})
    return codes, reasons


def _select_recorded_engine(inp_doc: dict, fixed: bool) -> None:
    engines = (inp_doc.get("decision_engines") or {}).get("engines") or ["python"]
    if not fixed and len(engines) == 1:
        strategy_engine.set_engine(engines[0])


def run_compare(strategy_dir: str) -> dict:
    strategy_dir = os.path.abspath(strategy_dir)
    job = _load_json(os.path.join(strategy_dir, "job.json"), "job.json")
    plan = _load_json(os.path.join(strategy_dir, "plan.json"), "plan.json")
    if job.get("schema_version") != SCHEMA_VERSION or plan.get("schema_version") != SCHEMA_VERSION:
        raise DriftRunError("unsupported job.json or plan.json schema_version")
    strategy_id = str(job.get("strategy_id") or "")
    partition = str(job.get("partition") or "")
    if plan.get("strategy_id") != strategy_id or plan.get("partition") != partition:
        raise DriftRunError("plan.json strategy_id/partition disagrees with job.json")

    exp_spec = job.get("export") or {}
    if exp_spec.get("file") != "export.json" or not exp_spec.get("sha256"):
        raise DriftRunError("job.json export must name export.json with sha256")
    export_path = os.path.join(strategy_dir, "export.json")
    actual_export_sha = _sha256_file(export_path)
    if actual_export_sha != exp_spec["sha256"]:
        raise DriftRunError("export.json sha256 mismatch")

    mode = str(job.get("mode") or lc.COMPARISON_MODE_STRICT)
    approximate = mode == lc.COMPARISON_MODE_APPROXIMATE
    interval_req = job.get("interval") or {"kind": "auto"}
    interval_kind = str(interval_req.get("kind") or "auto")
    tolerances = _resolve_tolerances(plan.get("tolerances"))
    candidates = plan.get("candidates") or []
    if not candidates:
        raise DriftRunError("plan.json has no interval candidates")

    coin = str(plan["coin"])
    interval = str(plan["interval"])
    warmup_bars = int(plan["warmup_bars"])
    cutoff_ms = int(plan["cutoff_ms"])

    market_dir = os.path.join(strategy_dir, "market")
    staged_dir = os.path.join(market_dir, "staged")
    acq_path = os.path.join(market_dir, "acquisition.json")
    acq = _load_json(acq_path, "acquisition.json")

    def _finish(result_doc: dict) -> dict:
        res_path = os.path.join(strategy_dir, "result.json")
        sha = _write_json_atomic(res_path, result_doc)
        return {"status": "ok", "file": "result.json", "sha256": sha, "result": result_doc}

    engine_fixed = bool(os.environ.get(strategy_engine.ENGINE_ENV, "").strip())
    notes = [r for r in plan.get("reasons") or [] if r.get("code") == ENGINE_SWITCH_REASON]
    attempts = []

    def _refuse(code: str, detail: str, cand: dict) -> dict:
        return _finish({
            "schema_version": SCHEMA_VERSION,
            "strategy_id": strategy_id,
            "partition": partition,
            "verdict": "refused",
            "mode": mode,
            "approximate": approximate,
            "reason_codes": sorted([code, *(r["code"] for r in notes)]),
            "reasons": [{"code": code, "detail": detail}, *notes],
            "interval": {
                "kind": interval_kind,
                "start": cand["start"],
                "end": cand["end"],
                "start_inclusive": True,
                "end_inclusive": False,
                "cutoff": plan["cutoff"],
                "attempts": attempts,
            },
            "coverage": plan.get("coverage"),
            "market": {
                "source": acq.get("source"),
                "interval": interval,
                "warmup_bars": warmup_bars,
                "bars": 0,
                "manifest_sha256": None,
                "candles_sha256": None,
                "funding_sha256": None,
                "venue_meta_sha256": None,
                "requests": acq.get("requests", 0),
                "weight": acq.get("weight", 0),
                "costs": acq.get("costs"),
            },
            "summary": None,
            "report": None,
        })

    windows = {
        f"attempt_{idx}": {
            "start": c["start"],
            "end": c["end"],
            "role": f"backtest drift interval attempt {idx}",
        }
        for idx, c in enumerate(candidates, start=1)
    }

    try:
        manifest = om.package_staged(
            staged_dir,
            acq_path,
            market_dir,
            coin=coin,
            interval=interval,
            windows=windows,
            warmup_bars=warmup_bars,
            cutoff_ms=cutoff_ms,
        )
    except (om.ManifestError, OSError, ValueError) as exc:
        msg = str(exc)
        code = "market_input_integrity"
        if "after cutoff" in msg or "stale" in msg:
            code = "market_data_stale"
        elif "grid gap" in msg or "missing" in msg:
            code = "market_data_missing"
        return _refuse(code, msg, candidates[0])

    manifest_path = manifest["path"]
    manifest_sha = _sha256_file(manifest_path)
    ds = manifest["datasets"][0]
    dataset_key = ds["key"]
    candles_df = om.load_candles(ds)

    final_report = None
    final_cand = candidates[0]
    final_report_meta = None
    exhausted = False

    for idx, cand in enumerate(candidates, start=1):
        win_name = f"attempt_{idx}"
        input_path = os.path.join(strategy_dir, f"input_{idx}.json")
        report_name = f"report_{idx}.json"
        report_path = os.path.join(strategy_dir, report_name)
        inp_doc = le.build_input(export_path, manifest_path, dataset_key, win_name, input_path, tolerances)
        _write_json_atomic(input_path, inp_doc)
        try:
            _select_recorded_engine(inp_doc, engine_fixed)
            report = lc.compare(export_path, input_path, mode=mode)
        except strategy_engine.EngineUnavailable as exc:
            return _refuse(ENGINE_UNAVAILABLE_REASON, f"the replay of this window needs its recorded strategy engine: {exc}", cand)
        lc.write_report(report, report_path)
        rep_sha = _sha256_file(report_path)
        rep_bytes = os.path.getsize(report_path)
        refusal_codes = sorted({
            str(r.get("reason_code") or r.get("reason") or "")
            for r in ((report.get("eligibility") or {}).get("refusals") or [])
            if r.get("reason_code") or r.get("reason")
        })
        ds_block = report.get("drift_summary") or {}
        attempts.append({
            "index": idx,
            "start": cand["start"],
            "end": cand["end"],
            "outcome": report.get("outcome"),
            "strict_success": bool(report.get("strict_success")),
            "label": ds_block.get("label"),
            "refusal_codes": refusal_codes,
            "report_file": report_name,
            "report_sha256": rep_sha,
            "report_bytes": rep_bytes,
        })
        final_report = report
        final_cand = cand
        final_report_meta = {
            "index": idx,
            "file": report_name,
            "sha256": rep_sha,
            "bytes": rep_bytes,
        }

        has_pending = PENDING_DECISION_REASON in refusal_codes
        if interval_kind == "auto" and has_pending:
            if idx < len(candidates):
                continue
            exhausted = True
        break

    verdict = _verdict_from_report(final_report)
    reason_codes, reasons = _collect_reasons(final_report)
    if exhausted:
        verdict = "refused"
        if "interval_attempts_exhausted" not in reason_codes:
            reason_codes = sorted(set(reason_codes + ["interval_attempts_exhausted"]))
            reasons.append({
                "code": "interval_attempts_exhausted",
                "detail": f"all {len(attempts)} automatic flat-boundary candidates refused with {PENDING_DECISION_REASON}",
            })

    reason_codes = sorted({*reason_codes, *(r["code"] for r in notes)})
    reasons.extend(notes)

    ds_block = final_report.get("drift_summary") or {}
    metrics = ds_block.get("metrics") or {}
    pops = metrics.get("populations") or {}
    mr = metrics.get("match_rate") or {}

    summary = {
        "comparison_outcome": final_report.get("outcome"),
        "strict_success": bool(final_report.get("strict_success")),
        "label": ds_block.get("label"),
        "summary_complete": bool(ds_block.get("summary_complete")),
        "net_drift_bps_of_notional": metrics.get("net_difference_bps_of_simulated_opening_notional"),
        "net_difference_usd": metrics.get("net_difference_usd"),
        "match_rate": mr.get("value"),
        "matched": pops.get("matched"),
        "booked_positions": pops.get("booked_positions"),
        "simulated_positions": pops.get("simulated_positions"),
        "simulated_opening_notional_usd": metrics.get("simulated_opening_notional_usd"),
    }

    res_doc = {
        "schema_version": SCHEMA_VERSION,
        "strategy_id": strategy_id,
        "partition": partition,
        "verdict": verdict,
        "mode": mode,
        "approximate": approximate,
        "reason_codes": reason_codes,
        "reasons": reasons,
        "interval": {
            "kind": interval_kind,
            "start": final_cand["start"],
            "end": final_cand["end"],
            "start_inclusive": True,
            "end_inclusive": False,
            "cutoff": plan["cutoff"],
            "attempts": attempts,
        },
        "coverage": plan.get("coverage"),
        "market": {
            "source": acq.get("source"),
            "interval": interval,
            "warmup_bars": warmup_bars,
            "bars": int(len(candles_df)),
            "manifest_sha256": manifest_sha,
            "candles_sha256": ds["candles"]["sha256"],
            "funding_sha256": (ds.get("funding") or {}).get("sha256"),
            "venue_meta_sha256": manifest["venue_reference"]["meta"]["sha256"],
            "requests": acq.get("requests", 0),
            "weight": acq.get("weight", 0),
            "costs": acq.get("costs"),
        },
        "summary": summary,
        "report": final_report_meta,
    }
    return _finish(res_doc)


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description="Backtest drift comparison orchestrator (#2195)")
    sub = parser.add_subparsers(dest="cmd", required=True)
    p_plan = sub.add_parser("plan", help="Select interval candidates and discover covering frozen manifest")
    p_plan.add_argument("--strategy-dir", required=True)
    p_plan.add_argument("--frozen-dir", default=None)
    p_cmp = sub.add_parser("compare", help="Package staged market inputs and run booked-vs-backtest comparison")
    p_cmp.add_argument("--strategy-dir", required=True)
    for p in (p_plan, p_cmp):
        p.add_argument("--probe-only", action="store_true",
                       help="Scheduler compatibility probe: validate the argv shape and the imports and exit 0 "
                            "without reading or writing --strategy-dir")
    args = parser.parse_args(argv)
    if args.probe_only:
        print(json.dumps({"contract": f"ledger_drift_{args.cmd}_v1", "probe": True}))
        return 0
    try:
        if args.cmd == "plan":
            out = run_plan(args.strategy_dir, frozen_dir=args.frozen_dir)
        else:
            out = run_compare(args.strategy_dir)
        print(json.dumps({"status": out["status"], "file": out["file"], "sha256": out["sha256"]}))
        return 0
    except Exception as exc:
        print(json.dumps({"status": "error", "error": f"{type(exc).__name__}: {exc}"}))
        print(f"ledger_drift_run: {type(exc).__name__}: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
