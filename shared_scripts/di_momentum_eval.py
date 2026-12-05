#!/usr/bin/env python3

from __future__ import annotations

import json
import os
import sys

_REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
sys.path.insert(0, os.path.join(_REPO_ROOT, "shared_tools"))

from closed_bar import ClosedBarHold
from di_momentum import CALC_VERSION, compute

ENVELOPE_VERSION = 1
MAX_JOBS = 256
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
    results = [_evaluate(job, frames) for job in jobs]
    print(json.dumps({"version": ENVELOPE_VERSION, "calc_version": CALC_VERSION, "results": results},
                     separators=(",", ":"), allow_nan=False))


if __name__ == "__main__":
    main()
