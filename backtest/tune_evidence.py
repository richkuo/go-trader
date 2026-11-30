#!/usr/bin/env python3
from __future__ import annotations

import json
import math
import os
import sys
from typing import Optional

import numpy as np
import pandas as pd

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.abspath(os.path.join(_THIS_DIR, ".."))
for _p in (_THIS_DIR, os.path.join(_REPO, "shared_tools")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

import offline_manifest as om
from closed_bar import FIXED_DURATION_MS, TIMESTAMP_KIND_OPEN, declare_frame_cadence

PINNED_SCHEMA = "tune_live_pinned_inputs/v1"
HOUR_MS = 3_600_000
FUNDING_FINALIZE_MARGIN_MS = HOUR_MS
MIN_WARMUP_BARS = 200
PROTOCOL_WINDOWS = ("is", "oos")
WARMUP_LOOKBACK_MULTIPLE = 3


class EvidenceError(ValueError):
    pass


def timeframe_ms(timeframe: str) -> int:
    step = FIXED_DURATION_MS.get(str(timeframe or "").strip())
    if not step:
        raise EvidenceError(f"timeframe {timeframe!r} has no fixed duration; pinned evidence needs one")
    return int(step)


def to_ms(value) -> int:
    ts = pd.Timestamp(value)
    ts = ts.tz_localize("UTC") if ts.tz is None else ts.tz_convert("UTC")
    return int(ts.value // 1_000_000)


def iso_ms(ms: int) -> str:
    return pd.Timestamp(int(ms), unit="ms", tz="UTC").isoformat().replace("+00:00", "Z")


def closed_cutoff_ms(now_ms: int, timeframes) -> int:
    step = 1
    for tf in timeframes:
        step = math.lcm(step, timeframe_ms(tf))
    return ((int(now_ms) - FUNDING_FINALIZE_MARGIN_MS) // step) * step


def warmup_bars_for(lookback: int) -> int:
    return max(MIN_WARMUP_BARS, WARMUP_LOOKBACK_MULTIPLE * max(0, int(lookback or 0)))


def resolve_windows(names: list, table: dict, cutoff_ms: int, timeframes) -> dict:
    if not names:
        raise EvidenceError("no scoring windows requested")
    if len(set(names)) != len(names):
        raise EvidenceError(f"duplicate scoring window in {names}")
    steps = [timeframe_ms(tf) for tf in timeframes]
    out = {}
    for name in names:
        if name not in table:
            raise EvidenceError(f"unknown scoring window {name!r}; known: {list(table)}")
        start_raw, end_raw = table[name]
        start = to_ms(start_raw)
        end = int(cutoff_ms) if end_raw is None else to_ms(end_raw)
        if end > cutoff_ms:
            raise EvidenceError(
                f"window {name!r} ends at {iso_ms(end)}, after the closed-candle cutoff "
                f"{iso_ms(cutoff_ms)}; its last candles are not closed yet")
        if start >= end:
            raise EvidenceError(f"window {name!r} is empty under the cutoff {iso_ms(cutoff_ms)}")
        for step in steps:
            if start % step or end % step:
                raise EvidenceError(
                    f"window {name!r} bounds {iso_ms(start)}..{iso_ms(end)} do not align to a "
                    f"{step // 60000}m candle grid")
        out[name] = {"start": iso_ms(start), "end": iso_ms(end), "start_ms": start, "end_ms": end,
                     "open_ended": end_raw is None}
    ordered = sorted(out.items(), key=lambda kv: kv[1]["start_ms"])
    for (a_name, a), (b_name, b) in zip(ordered, ordered[1:]):
        if b["start_ms"] < a["end_ms"]:
            raise EvidenceError(
                f"scoring windows {a_name!r} and {b_name!r} overlap "
                f"({a['start']}..{a['end']} vs {b['start']}..{b['end']}); half-open windows must be disjoint")
    return out


def _bars_frame(df: pd.DataFrame) -> pd.DataFrame:
    idx = pd.DatetimeIndex(pd.to_datetime(df.index))
    if idx.tz is not None:
        idx = idx.tz_convert("UTC").tz_localize(None)
    ts = (idx.as_unit("ns").asi8 // 1_000_000).astype(np.int64)
    out = pd.DataFrame({"timestamp": ts})
    for col in ("open", "high", "low", "close", "volume"):
        out[col] = pd.to_numeric(df[col], errors="coerce").astype(float).to_numpy()
    return out


def candle_coverage(ts: np.ndarray, start_ms: int, end_ms: int, step: int) -> dict:
    inside = ts[(ts >= start_ms) & (ts < end_ms)]
    expected = int((end_ms - start_ms) // step)
    gaps = np.diff(inside) // step - 1 if len(inside) > 1 else np.array([], dtype=np.int64)
    leading = int((inside[0] - start_ms) // step) if len(inside) else expected
    trailing = int((end_ms - step - inside[-1]) // step) if len(inside) else 0
    return {"expected_bars": expected, "present_bars": int(len(inside)),
            "missing_bars": int(expected - len(inside)),
            "max_gap_bars": int(max([0, leading, trailing] + gaps.clip(min=0).tolist())),
            "complete": bool(len(inside) == expected)}


def _hour_set_coverage(event_ms: np.ndarray, absent_hours, lo_ms: int, hi_ms: int) -> dict:
    from funding_fetcher import _hour_coverage_detail
    missing, coverage, _ = _hour_coverage_detail(np.array([lo_ms, hi_ms], dtype=np.int64),
                                                event_ms, tuple(absent_hours))
    return coverage


def pin_dataset(symbol: str, timeframe: str, since: str, cutoff_ms: int, out_dir: str,
                key: str, candle_exchange: str, price_funding: bool,
                funding_spans: Optional[list] = None) -> dict:
    from data_fetcher import load_cached_data
    step = timeframe_ms(timeframe)
    df = load_cached_data(symbol, timeframe, exchange_id=candle_exchange,
                          start_date=since, end_date=iso_ms(cutoff_ms))
    if df is None or df.empty:
        raise EvidenceError(f"{key}: no candles from {since} to {iso_ms(cutoff_ms)}")
    bars = _bars_frame(df)
    bars = bars[bars["timestamp"] < cutoff_ms].reset_index(drop=True)
    ts = bars["timestamp"].to_numpy(dtype=np.int64)
    if len(ts) < 2:
        raise EvidenceError(f"{key}: fewer than two closed candles before the cutoff")
    if not bool((np.diff(ts) > 0).all()):
        raise EvidenceError(f"{key}: candle timestamps must be unique and strictly increasing")
    if bool((ts % step != 0).any()):
        raise EvidenceError(f"{key}: candle open times are off the {timeframe} grid")
    if bars[["open", "high", "low", "close"]].isna().any().any():
        raise EvidenceError(f"{key}: non-numeric candle price")
    safe = "".join(c if c.isalnum() else "_" for c in key)
    candles_path = os.path.join(out_dir, f"{safe}.candles.csv.gz")
    om._write_csv_gz(bars[list(om.CANDLE_COLUMNS)], candles_path)
    entry = {
        "key": key, "symbol": symbol, "timeframe": timeframe, "interval_ms": step,
        "candles": {"path": os.path.basename(candles_path), "sha256": om.sha256_file(candles_path),
                    "rows": int(len(ts)), "first": iso_ms(int(ts[0])), "last": iso_ms(int(ts[-1]))},
        "funding": None, "venue_absent_hours": [], "funding_fetch_errors": [], "funding_spans": [],
    }
    if price_funding:
        from funding_fetcher import load_cached_funding
        coin = str(symbol).split("/")[0]
        spans = funding_spans or [(int(ts[0]), cutoff_ms)]
        frames, absent = [], set()
        for lo, hi in spans:
            lo, hi = max(int(lo), int(ts[0])), min(int(hi), cutoff_ms)
            if hi <= lo:
                continue
            box = {}
            try:
                loaded = load_cached_funding(coin, pd.Timestamp(lo + 1, unit="ms", tz="UTC"),
                                             end_date=pd.Timestamp(hi, unit="ms", tz="UTC"),
                                             source_box=box)
            except Exception as exc:
                raise EvidenceError(f"{key}: funding fetch failed: {exc}") from None
            entry["funding_spans"].append({"from": iso_ms(lo), "to": iso_ms(hi),
                                           "source": box.get("source")})
            if box.get("fetch_error"):
                entry["funding_fetch_errors"].append({"from": iso_ms(lo), "to": iso_ms(hi),
                                                      "error": str(box["fetch_error"])[:500]})
            absent |= {int(h) for h in (box.get("venue_absent_hours") or ())}
            if loaded is not None and not getattr(loaded, "empty", True) and "timestamp" in loaded.columns:
                frame = pd.DataFrame({"timestamp": loaded["timestamp"].to_numpy(dtype=np.int64),
                                      "rate": loaded["rate"].to_numpy(dtype=float)})
                frames.append(frame[(frame["timestamp"] > lo) & (frame["timestamp"] <= hi)])
        if frames:
            events = pd.concat(frames, ignore_index=True)
            events = events.sort_values("timestamp").drop_duplicates("timestamp").reset_index(drop=True)
        else:
            events = pd.DataFrame({"timestamp": np.array([], dtype=np.int64), "rate": np.array([], dtype=float)})
        funding_path = os.path.join(out_dir, f"{safe}.funding.csv.gz")
        om._write_csv_gz(events[list(om.FUNDING_COLUMNS)], funding_path)
        entry["funding"] = {"path": os.path.basename(funding_path), "sha256": om.sha256_file(funding_path),
                            "rows": int(len(events))}
        entry["venue_absent_hours"] = sorted(absent)
    return entry


def write_manifest(path: str, payload: dict) -> str:
    text = json.dumps(payload, indent=2, sort_keys=True, default=str).encode("utf-8")
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as fh:
        fh.write(text)
        fh.flush()
        os.fsync(fh.fileno())
    return om.sha256_file(path)


def load_pinned(path: str, digest: str) -> dict:
    path = os.path.abspath(path)
    if not digest:
        raise EvidenceError("pinned inputs need their manifest digest")
    actual = om.sha256_file(path)
    if actual != digest:
        raise EvidenceError(f"pinned manifest {path} changed (sha256 {actual}, expected {digest})")
    with open(path) as fh:
        manifest = json.load(fh)
    if manifest.get("schema") != PINNED_SCHEMA:
        raise EvidenceError(f"pinned manifest schema must be {PINNED_SCHEMA!r}")
    base = os.path.dirname(path)
    for key, ds in (manifest.get("datasets") or {}).items():
        for part in ("candles", "funding"):
            ref = ds.get(part)
            if ref is None:
                continue
            file_path = om._resolve(base, ref["path"])
            if not os.path.isfile(file_path):
                raise EvidenceError(f"pinned {part} for {key} is missing: {ref['path']}")
            got = om.sha256_file(file_path)
            if got != ref["sha256"]:
                raise EvidenceError(f"pinned {part} for {key} changed (sha256 {got}, expected {ref['sha256']})")
            ref["abs_path"] = file_path
    manifest["path"] = path
    manifest["digest"] = digest
    return manifest


def dataset(manifest: dict, key: str) -> dict:
    ds = (manifest.get("datasets") or {}).get(key)
    if ds is None:
        raise EvidenceError(f"pinned inputs have no dataset {key!r}; known: {sorted(manifest.get('datasets') or {})}")
    return ds


def load_candles(ds: dict) -> pd.DataFrame:
    raw = om._read_csv_gz(ds["candles"]["abs_path"], om.CANDLE_COLUMNS)
    ts = raw["timestamp"].astype("int64").to_numpy()
    out = pd.DataFrame({c: raw[c].astype(float).to_numpy() for c in ("open", "high", "low", "close", "volume")})
    out.index = pd.to_datetime(ts, unit="ms")
    out.index.name = "datetime"
    return declare_frame_cadence(out, ds["timeframe"], TIMESTAMP_KIND_OPEN)


def load_events(ds: dict) -> tuple:
    if ds.get("funding") is None:
        return np.array([], dtype=np.int64), np.array([], dtype=float)
    raw = om._read_csv_gz(ds["funding"]["abs_path"], om.FUNDING_COLUMNS)
    return raw["timestamp"].astype("int64").to_numpy(), raw["rate"].astype(float).to_numpy()


def window_frames(ds: dict, start_ms: int, end_ms: int, warmup_bars: int) -> tuple:
    candles = load_candles(ds)
    ts = (candles.index.as_unit("ns").asi8 // 1_000_000).astype(np.int64)
    pre = np.flatnonzero(ts < start_ms)
    if len(pre) < warmup_bars:
        raise EvidenceError(
            f"{ds['key']}: {len(pre)} candles before {iso_ms(start_ms)}, {warmup_bars} warm-up candles required")
    inside = np.flatnonzero((ts >= start_ms) & (ts < end_ms))
    coverage = candle_coverage(ts, start_ms, end_ms, int(ds["interval_ms"]))
    if not coverage["complete"]:
        raise EvidenceError(
            f"{ds['key']}: window {iso_ms(start_ms)}..{iso_ms(end_ms)} is missing "
            f"{coverage['missing_bars']} of {coverage['expected_bars']} candles")
    first = int(pre[-warmup_bars]) if warmup_bars > 0 else int(inside[0])
    full = candles.iloc[first:int(inside[-1]) + 1].copy()
    declare_frame_cadence(full, ds["timeframe"], TIMESTAMP_KIND_OPEN)
    scored_index = candles.index[inside]
    return full, scored_index, coverage


def funding_window(ds: dict, scored_index, mode: str) -> dict:
    step = int(ds["interval_ms"])
    bar_ms = (pd.DatetimeIndex(scored_index).as_unit("ns").asi8 // 1_000_000).astype(np.int64)
    first, last = int(bar_ms[0]), int(bar_ms[-1])
    close = last + step
    ev_t, ev_r = load_events(ds)
    absent = tuple(ds.get("venue_absent_hours") or ())
    in_frame = (ev_t > first) & (ev_t <= last)
    terminal = (ev_t > last) & (ev_t <= close)
    frame_cov = _hour_set_coverage(ev_t[in_frame], absent, first, last)
    term_cov = _hour_set_coverage(ev_t[terminal], absent, last, close)
    full_cov = _hour_set_coverage(ev_t[in_frame | terminal], absent, first, close)
    used = in_frame | terminal
    from funding_fetcher import funding_row_sha256
    complete = bool(ds.get("funding") is not None and full_cov["complete"])
    return {
        "mode": mode, "available": ds.get("funding") is not None, "complete": complete,
        "coverage": frame_cov, "terminal_coverage": term_cov, "window_coverage": full_cov,
        "source": "pinned", "sha256": funding_row_sha256(ev_t[used], ev_r[used]),
        "row_count": int(used.sum()), "terminal_accrual": float(ev_r[terminal].sum()),
        "frame_events": (ev_t[in_frame], ev_r[in_frame]),
        "priced": True, "settled_through": iso_ms(close),
    }


def attach_pinned_funding(frame: pd.DataFrame, ds: dict, scored_index, mode: str) -> tuple:
    from funding_fetcher import _hour_coverage_detail, attach_funding_accrual_column
    info = funding_window(ds, scored_index, mode)
    ev_t, ev_r = info.pop("frame_events")
    out = frame.copy()
    if len(ev_t):
        out = attach_funding_accrual_column(out, pd.DataFrame({"timestamp": ev_t, "rate": ev_r}))
    else:
        out["funding_accrual"] = 0.0
    bar_ms = (pd.DatetimeIndex(out.index).as_unit("ns").asi8 // 1_000_000).astype(np.int64)
    missing, _, _ = _hour_coverage_detail(bar_ms, ev_t, tuple(ds.get("venue_absent_hours") or ()))
    out["funding_missing_hours"] = missing.astype(int)
    block = {k: v for k, v in info.items() if k != "terminal_accrual"}
    out["funding_mode"] = mode
    out["funding_block_json"] = json.dumps(block, sort_keys=True, default=str)
    return out, info


def require_window_evidence(manifest: dict, key: str, start_ms: int, end_ms: int,
                            warmup_bars: int, priced: bool) -> dict:
    ds = dataset(manifest, key)
    _, scored_index, coverage = window_frames(ds, start_ms, end_ms, warmup_bars)
    out = {"candles": coverage}
    if priced:
        info = funding_window(ds, scored_index, "charge")
        info.pop("frame_events")
        if not info["complete"]:
            cov = info["window_coverage"]
            raise EvidenceError(
                f"{key}: funding for {iso_ms(start_ms)}..{iso_ms(end_ms)} is incomplete "
                f"({cov['missing_hours']} of {cov['expected_hours']} hours missing"
                + (f"; fetch errors: {ds['funding_fetch_errors']}" if ds.get("funding_fetch_errors") else "")
                + ")")
        out["funding"] = {k: info[k] for k in ("window_coverage", "terminal_accrual", "sha256", "settled_through")}
    return out
