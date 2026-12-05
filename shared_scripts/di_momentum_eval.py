#!/usr/bin/env python3

from __future__ import annotations

import json
import math
import os
import sys

_REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
sys.path.insert(0, os.path.join(_REPO_ROOT, "shared_tools"))

from closed_bar import ClosedBarHold, close_boundary_ms, interval_ms_for, sealed_frame_timings
from di_momentum import CALC_VERSION, compute
import di_momentum_reach as reach

ENVELOPE_VERSION = 1
MAX_JOBS = 256
MAX_OUTCOME_JOBS = 256
MAX_INPUT_BYTES = 8 << 20


def _fail(message: str) -> None:
    print(json.dumps({"version": ENVELOPE_VERSION, "calc_version": CALC_VERSION, "error": message}))
    sys.exit(1)


def _evaluate(job, frames) -> dict:
    if not isinstance(job, dict):
        return {"id": "", "ok": False, "reason": "job is not an object"}
    job_id = job.get("id")
    if not isinstance(job_id, str) or not job_id:
        return {"id": "", "ok": False, "reason": "job has no id"}
    frame_id = job.get("frame")
    frame = frames.get(frame_id) if isinstance(frame_id, str) else None
    if not isinstance(frame, dict):
        return {"id": job_id, "ok": False, "reason": "frame_missing"}
    try:
        out = compute(frame.get("rows"), frame.get("timing"), str(job.get("timeframe") or ""),
                      job.get("period"), job.get("cutoff_ms"))
    except ClosedBarHold as exc:
        return {"id": job_id, "ok": False, "reason": exc.reason}
    except (ValueError, TypeError, ArithmeticError) as exc:
        return {"id": job_id, "ok": False, "reason": f"calculation failed: {exc}"}
    out["id"] = job_id
    out["ok"] = True
    return out


def _num(value, label: str) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(float(value)):
        raise ValueError(f"{label} is not a finite number")
    return float(value)


def _whole(value, label: str) -> int:
    if isinstance(value, bool) or not isinstance(value, int):
        raise ValueError(f"{label} is not an integer")
    return value


def _cursor(raw) -> dict:
    if not isinstance(raw, dict):
        raise ValueError("cursor is not an object")
    state = reach.outcome_initial_state()
    state["bars_done"] = _whole(raw.get("bars_done"), "cursor.bars_done")
    state["running"] = _num(raw.get("running"), "cursor.running")
    stop = raw.get("stop_reached")
    if not isinstance(stop, bool):
        raise ValueError("cursor.stop_reached is not a boolean")
    state["stop_reached"] = stop
    state["last_open_ms"] = _whole(raw.get("last_open_ms"), "cursor.last_open_ms")
    for key in ("last_bar_sha", "evidence_sha"):
        if not isinstance(raw.get(key), str):
            raise ValueError(f"cursor.{key} is not a string")
        state[key] = raw[key]
    if state["bars_done"] < 0:
        raise ValueError("cursor.bars_done is negative")
    return state


def _closed_bars(frame, timeframe: str, cutoff_ms: int) -> list:
    rows = frame.get("rows")
    if not isinstance(rows, list):
        raise ClosedBarHold("the frame carries no rows")
    timings = sealed_frame_timings(rows, frame.get("timing"), timeframe)
    interval = interval_ms_for(timeframe)
    out = []
    for row, timing in zip(rows, timings):
        if timing.native_close_ms is None:
            continue
        if close_boundary_ms(timing, interval) > cutoff_ms:
            continue
        if not isinstance(row, list) or len(row) != 6:
            raise ClosedBarHold("a frame row is malformed")
        vals = []
        for v in row[1:5]:
            vals.append(float(v) if isinstance(v, (int, float)) and not isinstance(v, bool) else math.nan)
        out.append((reach.Bar(timing.open_ms, vals[0], vals[1], vals[2], vals[3]), int(timing.native_close_ms)))
    return out


def _outcome(job, frames) -> dict:
    if not isinstance(job, dict):
        return {"id": "", "ok": False, "reason": "job is not an object"}
    job_id = job.get("id")
    if not isinstance(job_id, str) or not job_id:
        return {"id": "", "ok": False, "reason": "job has no id"}
    frame_id = job.get("frame")
    frame = frames.get(frame_id) if isinstance(frame_id, str) else None
    if not isinstance(frame, dict):
        return {"id": job_id, "ok": False, "reason": "frame_missing"}
    try:
        timeframe = str(job.get("timeframe") or "")
        cutoff = _whole(job.get("cutoff_ms"), "cutoff_ms")
        interval = interval_ms_for(timeframe)
        if _whole(job.get("interval_ms"), "interval_ms") != interval:
            raise ValueError("interval_ms does not match the timeframe")
        direction = job.get("direction")
        if direction not in reach.DIRECTIONS:
            raise ValueError("direction is not down or up")
        if job.get("rule_version") != reach.MEASUREMENT_VERSION:
            raise ValueError(f"rule_version must be {reach.MEASUREMENT_VERSION!r}")
        horizon = _whole(job.get("horizon_bars"), "horizon_bars")
        pullback = _num(job.get("pullback_atr"), "pullback_atr")
        if horizon < 1 or not pullback > 0:
            raise ValueError("horizon_bars or pullback_atr is not positive")
        stop_atr = job.get("stop_atr")
        if stop_atr is not None:
            stop_atr = _num(stop_atr, "stop_atr")
            if not stop_atr > 0:
                raise ValueError("stop_atr is not positive")
        no_stop = job.get("stop_omitted") or ""
        if not isinstance(no_stop, str):
            raise ValueError("stop_omitted is not a string")
        state = _cursor(job.get("cursor"))
        bars = _closed_bars(frame, timeframe, cutoff)
        before = state["bars_done"]
        state, terminal, hold = reach.advance_outcome(
            state, bars, _num(job.get("anchor_close"), "anchor_close"), _num(job.get("atr"), "atr"), direction,
            _whole(job.get("anchor_open_ms"), "anchor_open_ms"), interval, horizon, pullback, stop_atr, no_stop)
    except ClosedBarHold as exc:
        return {"id": job_id, "ok": False, "reason": exc.reason}
    except (ValueError, TypeError, ArithmeticError) as exc:
        return {"id": job_id, "ok": False, "reason": f"outcome step failed: {exc}"}
    return {"id": job_id, "ok": True, "rule_version": reach.MEASUREMENT_VERSION, "cursor": state,
            "advanced": state["bars_done"] - before, "hold": hold, "terminal": terminal}


def main() -> None:
    raw = sys.stdin.buffer.read(MAX_INPUT_BYTES + 1)
    if len(raw) > MAX_INPUT_BYTES:
        _fail("input is larger than the limit")
    try:
        envelope = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        _fail(f"input is not JSON: {exc}")
    if not isinstance(envelope, dict) or envelope.get("version") != ENVELOPE_VERSION:
        _fail(f"input envelope version must be {ENVELOPE_VERSION}")
    jobs = envelope.get("jobs")
    frames = envelope.get("frames")
    if not isinstance(jobs, list) or not isinstance(frames, dict):
        _fail("input needs a jobs list and a frames object")
    if len(jobs) > MAX_JOBS:
        _fail(f"input has {len(jobs)} jobs, above {MAX_JOBS}")
    outcome_jobs = envelope.get("outcome_jobs")
    if outcome_jobs is not None and not isinstance(outcome_jobs, list):
        _fail("outcome_jobs must be a list")
    if outcome_jobs is not None and len(outcome_jobs) > MAX_OUTCOME_JOBS:
        _fail(f"input has {len(outcome_jobs)} outcome jobs, above {MAX_OUTCOME_JOBS}")
    results = [_evaluate(job, frames) for job in jobs]
    out = {"version": ENVELOPE_VERSION, "calc_version": CALC_VERSION, "results": results}
    if outcome_jobs is not None:
        out["outcome_results"] = [_outcome(job, frames) for job in outcome_jobs]
    print(json.dumps(out, separators=(",", ":"), allow_nan=False))


if __name__ == "__main__":
    main()
