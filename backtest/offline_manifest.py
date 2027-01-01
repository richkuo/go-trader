#!/usr/bin/env python3

import argparse
import gzip
import hashlib
import io
import json
import math
import os
import shutil
import sys
import tempfile
import time
import urllib.request
from typing import Optional

import numpy as np
import pandas as pd

_HERE = os.path.dirname(os.path.abspath(__file__))
_REPO_ROOT = os.path.abspath(os.path.join(_HERE, ".."))
_TOOLS_DIR = os.path.join(_REPO_ROOT, "shared_tools")
if _TOOLS_DIR not in sys.path:
    sys.path.insert(0, _TOOLS_DIR)

import hl_request_channel

hl_request_channel.install()

SCHEMA = "offline_candle_manifest/v1"
SCHEMA_V2 = "offline_candle_manifest/v2"
SCHEMA_V3 = "offline_candle_manifest/v3"
SCHEMA_V4 = "offline_candle_manifest/v4"
SCHEMA_V5 = "offline_candle_manifest/v5"
SCHEMA_V6 = "offline_candle_manifest/v6"
SCHEMA_V7 = "offline_candle_manifest/v7"
SCHEMAS = (SCHEMA, SCHEMA_V2, SCHEMA_V3, SCHEMA_V4, SCHEMA_V5, SCHEMA_V6, SCHEMA_V7)
DATASET_KEYS_V1 = ("coin", "symbol", "size_decimals", "half_spread_bps", "candles", "funding")
DATASET_KEYS_V2 = DATASET_KEYS_V1 + ("open_interest",)
DATASET_KEYS_V3 = DATASET_KEYS_V2 + ("trade_flow",)
DATASET_KEYS_V4 = DATASET_KEYS_V3 + ("macro_calendar", "macro_quotes")
DATASET_KEYS_V5 = DATASET_KEYS_V4 + ("volume_profile",)
DATASET_KEYS_V6 = DATASET_KEYS_V5 + ("perp_premium",)
DATASET_KEYS_V7 = DATASET_KEYS_V6 + ("htf_candles",)
DATASET_KEYS = {SCHEMA: DATASET_KEYS_V1, SCHEMA_V2: DATASET_KEYS_V2, SCHEMA_V3: DATASET_KEYS_V3,
                SCHEMA_V4: DATASET_KEYS_V4, SCHEMA_V5: DATASET_KEYS_V5, SCHEMA_V6: DATASET_KEYS_V6,
                SCHEMA_V7: DATASET_KEYS_V7}
HTF_CANDLE_INTERVAL = "1h"
HTF_CANDLE_HISTORY_MS = 26 * 3_600_000
FUNDING_ENTRY_INPUT_STRATEGIES = frozenset({"funding_skew"})
PROVENANCE_KINDS = ("venue", "proxy")
HOUR_MS = 3_600_000
INTERVAL_MS = {
    "1m": 60_000,
    "5m": 300_000,
    "15m": 900_000,
    "30m": 1_800_000,
    "1h": 3_600_000,
    "4h": 14_400_000,
    "1d": 86_400_000,
}
CANDLE_COLUMNS = ("timestamp", "open", "high", "low", "close", "volume")
FUNDING_COLUMNS = ("timestamp", "rate")
COST_KEYS = ("taker_fee_pct", "maker_fee_pct", "slippage_bps",
             "min_notional_usd", "min_notional_margin")
HL_INFO_URL = "https://api.hyperliquid.xyz/info"


class ManifestError(ValueError):
    pass


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _ts_ms(value) -> int:
    ts = pd.Timestamp(value)
    ts = ts.tz_localize("UTC") if ts.tz is None else ts.tz_convert("UTC")
    return int(ts.value // 1_000_000)


def _finite_nonneg(name: str, value) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise ManifestError(f"{name} must be a number, got {value!r}")
    value = float(value)
    if not math.isfinite(value) or value < 0:
        raise ManifestError(f"{name} must be finite and >= 0, got {value!r}")
    return value


def _resolve(base_dir: str, rel: str) -> str:
    if not isinstance(rel, str) or not rel or os.path.isabs(rel):
        raise ManifestError(f"manifest paths must be relative to the manifest, got {rel!r}")
    path = os.path.normpath(os.path.join(base_dir, rel))
    if not path.startswith(base_dir + os.sep):
        raise ManifestError(f"manifest path escapes the manifest directory: {rel!r}")
    return path


def _file_ref(base_dir: str, ref, label: str, verify: bool) -> dict:
    if not isinstance(ref, dict) or "path" not in ref or "sha256" not in ref:
        raise ManifestError(f"{label} must be {{path, sha256}}, got {ref!r}")
    path = _resolve(base_dir, ref["path"])
    out = {"path": ref["path"], "abs_path": path, "sha256": ref["sha256"]}
    if verify:
        if not os.path.isfile(path):
            raise ManifestError(f"{label}: frozen input {ref['path']} is missing")
        actual = sha256_file(path)
        if actual != ref["sha256"]:
            raise ManifestError(
                f"{label}: sha256 mismatch for {ref['path']} "
                f"(manifest {ref['sha256']}, file {actual})"
            )
    return out


def _load_meta(meta_path: str) -> dict:
    with open(meta_path) as fh:
        meta = json.load(fh)
    if not isinstance(meta, dict):
        raise ManifestError("venue meta snapshot must be an object")
    return meta


def venue_margin(manifest: dict, dataset: dict) -> dict:
    """Leverage limit and margin tiers from the manifest's hashed venue meta.

    ``formula_verified`` stays false until a frozen recorded liquidation price
    is checked against ``isolated_liquidation_price``. This reader does not
    invent that fixture.
    """
    meta_ref = (manifest.get("venue_reference") or {}).get("meta") or {}
    meta_path = meta_ref.get("abs_path")
    if not meta_path:
        raise ManifestError("venue_reference.meta is required to read margin tiers")
    meta = _load_meta(meta_path)
    coin = str((dataset or {}).get("coin") or "")
    universe = meta.get("universe")
    if not isinstance(universe, list):
        raise ManifestError("venue meta snapshot has no universe list")
    entry = next((e for e in universe if isinstance(e, dict) and e.get("name") == coin), None)
    if entry is None:
        raise ManifestError(f"venue meta has no universe entry for {coin!r}")
    max_lev = entry.get("maxLeverage")
    table_id = entry.get("marginTableId")
    if isinstance(max_lev, bool) or not isinstance(max_lev, (int, float)) or max_lev < 1:
        raise ManifestError(f"{coin}: maxLeverage must be a number >= 1")
    tiers = None
    for item in meta.get("marginTables") or []:
        if isinstance(item, list) and len(item) == 2 and item[0] == table_id and isinstance(item[1], dict):
            raw = item[1].get("marginTiers") or []
            tiers = []
            for tier in raw:
                if not isinstance(tier, dict):
                    continue
                tiers.append({
                    "lower_bound": float(tier.get("lowerBound") or 0),
                    "max_leverage": float(tier["maxLeverage"]),
                })
            break
    if not tiers:
        raise ManifestError(f"{coin}: margin table {table_id!r} has no tiers")
    tiers.sort(key=lambda t: t["lower_bound"])
    return {
        "max_leverage": float(max_lev),
        "margin_table_id": table_id,
        "tiers": tiers,
        "formula_verified": False,
        "source": "venue_meta",
    }


def _meta_size_decimals(meta_path: str) -> dict:
    meta = _load_meta(meta_path)
    universe = meta.get("universe") if isinstance(meta, dict) else None
    if not isinstance(universe, list):
        raise ManifestError("venue meta snapshot has no universe list")
    out = {}
    for entry in universe:
        if isinstance(entry, dict) and isinstance(entry.get("name"), str):
            value = entry.get("szDecimals")
            if isinstance(value, int) and not isinstance(value, bool):
                out[entry["name"]] = value
    return out


def load_manifest(path: str, verify: bool = True) -> dict:
    path = os.path.abspath(path)
    base_dir = os.path.dirname(path)
    with open(path) as fh:
        raw = json.load(fh)
    if not isinstance(raw, dict) or raw.get("schema") not in SCHEMAS:
        raise ManifestError(f"{path}: schema must be one of {SCHEMAS}")
    schema = raw["schema"]
    allowed_dataset_keys = DATASET_KEYS[schema]
    for key in ("study", "venue", "provenance", "interval", "warmup_bars",
                "windows", "costs", "datasets", "venue_reference"):
        if key not in raw:
            raise ManifestError(f"{path}: missing required key {key!r}")
    prov = raw["provenance"]
    if not isinstance(prov, dict) or prov.get("kind") not in PROVENANCE_KINDS:
        raise ManifestError(f"provenance.kind must be one of {PROVENANCE_KINDS}")
    if not str(prov.get("label") or "").strip():
        raise ManifestError("provenance.label must describe the candle source")
    interval = raw["interval"]
    if interval not in INTERVAL_MS:
        raise ManifestError(f"interval must be one of {sorted(INTERVAL_MS)}, got {interval!r}")
    warmup = raw["warmup_bars"]
    if isinstance(warmup, bool) or not isinstance(warmup, int) or warmup < 0:
        raise ManifestError(f"warmup_bars must be a non-negative integer, got {warmup!r}")

    windows = {}
    if not isinstance(raw["windows"], dict) or not raw["windows"]:
        raise ManifestError("windows must be a non-empty object")
    for name, spec in raw["windows"].items():
        if not isinstance(spec, dict) or not spec.get("start") or not spec.get("end"):
            raise ManifestError(f"window {name!r} needs finite start and end")
        start_ms, end_ms = _ts_ms(spec["start"]), _ts_ms(spec["end"])
        if start_ms >= end_ms:
            raise ManifestError(f"window {name!r}: start must precede end")
        windows[name] = {"start": spec["start"], "end": spec["end"],
                         "start_ms": start_ms, "end_ms": end_ms,
                         "role": spec.get("role", "")}

    costs_raw = raw["costs"]
    if not isinstance(costs_raw, dict) or sorted(costs_raw) != sorted(COST_KEYS):
        raise ManifestError(f"costs keys must be exactly {sorted(COST_KEYS)}")
    costs = {k: _finite_nonneg(f"costs.{k}", costs_raw[k]) for k in COST_KEYS}

    ref_raw = raw["venue_reference"]
    if not isinstance(ref_raw, dict) or "meta" not in ref_raw:
        raise ManifestError("venue_reference.meta is required")
    meta_ref = _file_ref(base_dir, ref_raw["meta"], "venue_reference.meta", verify)
    venue_reference = {"meta": meta_ref}
    if "l2_snapshot" in ref_raw:
        venue_reference["l2_snapshot"] = _file_ref(
            base_dir, ref_raw["l2_snapshot"], "venue_reference.l2_snapshot", verify)
    docs = ref_raw.get("documents") or []
    for doc in docs:
        quote = str(doc.get("quote") or "")
        digest = hashlib.sha256(quote.encode("utf-8")).hexdigest()
        if not quote or doc.get("quote_sha256") != digest:
            raise ManifestError(f"venue_reference document quote hash mismatch: {doc.get('url')!r}")
    venue_reference["documents"] = docs
    size_table = _meta_size_decimals(meta_ref["abs_path"]) if verify else {}

    datasets = []
    seen = set()
    if not isinstance(raw["datasets"], list) or not raw["datasets"]:
        raise ManifestError("datasets must be a non-empty list")
    for ds in raw["datasets"]:
        if not isinstance(ds, dict):
            raise ManifestError(f"dataset must be an object: {ds!r}")
        unknown = sorted(set(ds) - set(allowed_dataset_keys))
        if unknown:
            hint = ""
            if "open_interest" in unknown:
                hint = f"; open_interest needs schema {SCHEMA_V2!r} or {SCHEMA_V3!r}"
            elif "trade_flow" in unknown:
                hint = f"; trade_flow needs schema {SCHEMA_V3!r}, {SCHEMA_V4!r}, {SCHEMA_V5!r} or {SCHEMA_V6!r}"
            elif "macro_calendar" in unknown or "macro_quotes" in unknown:
                hint = f"; macro_calendar and macro_quotes need schema {SCHEMA_V4!r}, {SCHEMA_V5!r} or {SCHEMA_V6!r}"
            elif "volume_profile" in unknown:
                hint = f"; volume_profile needs schema {SCHEMA_V5!r} or {SCHEMA_V6!r}"
            elif "perp_premium" in unknown:
                hint = f"; perp_premium needs schema {SCHEMA_V6!r} or {SCHEMA_V7!r}"
            elif "htf_candles" in unknown:
                hint = f"; htf_candles needs schema {SCHEMA_V7!r}"
            raise ManifestError(f"dataset {ds.get('coin')!r} has unknown keys {unknown}{hint}")
        coin = str(ds.get("coin") or "").strip()
        if not coin:
            raise ManifestError(f"dataset needs a coin: {ds!r}")
        key = f"{coin} {interval}"
        if key in seen:
            raise ManifestError(f"duplicate dataset {key!r}")
        seen.add(key)
        size_decimals = ds.get("size_decimals")
        if isinstance(size_decimals, bool) or not isinstance(size_decimals, int) or size_decimals < 0:
            raise ManifestError(f"{key}: size_decimals must be a non-negative integer")
        if verify and size_table.get(coin) != size_decimals:
            raise ManifestError(
                f"{key}: size_decimals {size_decimals} disagrees with the pinned venue meta "
                f"({size_table.get(coin)!r})"
            )
        entry = {
            "key": key,
            "coin": coin,
            "symbol": ds.get("symbol") or f"{coin}/USDT",
            "size_decimals": size_decimals,
            "half_spread_bps": _finite_nonneg(f"{key}.half_spread_bps", ds.get("half_spread_bps")),
            "candles": _file_ref(base_dir, ds.get("candles"), f"{key}.candles", verify),
            "funding": (_file_ref(base_dir, ds["funding"], f"{key}.funding", verify)
                        if ds.get("funding") else None),
            "open_interest": (_file_ref(base_dir, ds["open_interest"], f"{key}.open_interest", verify)
                              if ds.get("open_interest") else None),
            "trade_flow": (_file_ref(base_dir, ds["trade_flow"], f"{key}.trade_flow", verify)
                           if ds.get("trade_flow") else None),
            "macro_calendar": (_file_ref(base_dir, ds["macro_calendar"], f"{key}.macro_calendar", verify)
                               if ds.get("macro_calendar") else None),
            "macro_quotes": (_file_ref(base_dir, ds["macro_quotes"], f"{key}.macro_quotes", verify)
                             if ds.get("macro_quotes") else None),
            "volume_profile": (_file_ref(base_dir, ds["volume_profile"], f"{key}.volume_profile", verify)
                               if ds.get("volume_profile") else None),
            "perp_premium": (_file_ref(base_dir, ds["perp_premium"], f"{key}.perp_premium", verify)
                             if ds.get("perp_premium") else None),
            "htf_candles": (_file_ref(base_dir, ds["htf_candles"], f"{key}.htf_candles", verify)
                            if ds.get("htf_candles") else None),
        }
        if entry["macro_quotes"] is not None and entry["macro_calendar"] is None:
            raise ManifestError(f"{key}: macro_quotes needs a macro_calendar in the same dataset")
        datasets.append(entry)

    funding_entry_input = raw.get("funding_entry_input", False)
    if "funding_entry_input" in raw and schema not in (SCHEMA_V6, SCHEMA_V7):
        raise ManifestError(f"funding_entry_input needs schema {SCHEMA_V6!r} or {SCHEMA_V7!r}")
    if not isinstance(funding_entry_input, bool):
        raise ManifestError(f"funding_entry_input must be true or false, got {funding_entry_input!r}")
    return {
        "path": path,
        "base_dir": base_dir,
        "schema": schema,
        "funding_entry_input": funding_entry_input,
        "study": raw["study"],
        "venue": raw["venue"],
        "provenance": dict(prov),
        "interval": interval,
        "interval_ms": INTERVAL_MS[interval],
        "warmup_bars": warmup,
        "windows": windows,
        "costs": costs,
        "datasets": datasets,
        "venue_reference": venue_reference,
        "acquisition": raw.get("acquisition") or {},
        "raw": raw,
    }


def dataset_by_key(manifest: dict, key: str) -> dict:
    for ds in manifest["datasets"]:
        if ds["key"] == key:
            return ds
    raise ManifestError(f"manifest has no dataset {key!r}; known: {[d['key'] for d in manifest['datasets']]}")


def _read_csv_gz(path: str, columns: tuple) -> pd.DataFrame:
    with gzip.open(path, "rt") as fh:
        df = pd.read_csv(fh)
    if tuple(df.columns) != columns:
        raise ManifestError(f"{path}: columns must be {list(columns)}, got {list(df.columns)}")
    return df


def load_candles(dataset: dict) -> pd.DataFrame:
    df = _read_csv_gz(dataset["candles"]["abs_path"], CANDLE_COLUMNS)
    ts = pd.to_numeric(df["timestamp"], errors="coerce")
    if ts.isna().any():
        raise ManifestError(f"{dataset['key']}: non-numeric candle timestamp")
    ts = ts.astype("int64")
    if not bool((ts.diff().iloc[1:] > 0).all()):
        raise ManifestError(f"{dataset['key']}: candle timestamps must be unique and strictly increasing")
    out = pd.DataFrame({c: pd.to_numeric(df[c], errors="coerce").astype(float)
                        for c in ("open", "high", "low", "close", "volume")})
    out["timestamp"] = ts.to_numpy()
    out.index = pd.to_datetime(ts.to_numpy(), unit="ms")
    out.index.name = "datetime"
    return out


def window_frame(manifest: dict, dataset: dict, window_name: str):
    if window_name not in manifest["windows"]:
        raise ManifestError(f"unknown window {window_name!r}; known: {sorted(manifest['windows'])}")
    win = manifest["windows"][window_name]
    candles = load_candles(dataset)
    ts = candles["timestamp"].to_numpy()
    pre = np.flatnonzero(ts < win["start_ms"])
    warmup = manifest["warmup_bars"]
    if len(pre) < warmup:
        raise ManifestError(
            f"{dataset['key']} window {window_name}: {len(pre)} bars before the window start, "
            f"{warmup} warm-up bars required"
        )
    in_window = (ts >= win["start_ms"]) & (ts < win["end_ms"])
    if not in_window.any():
        raise ManifestError(f"{dataset['key']} window {window_name}: no candles inside the window")
    first = int(pre[-warmup]) if warmup > 0 else int(np.flatnonzero(in_window)[0])
    last = int(np.flatnonzero(in_window)[-1])
    frame = candles.iloc[first:last + 1].copy()
    from closed_bar import TIMESTAMP_KIND_OPEN, declare_frame_cadence
    declare_frame_cadence(frame, manifest["interval"], TIMESTAMP_KIND_OPEN)
    step = manifest["interval_ms"]
    expected = (win["end_ms"] - win["start_ms"]) // step
    present = int(in_window.sum())
    window_ts = ts[in_window]
    gaps = np.diff(window_ts) // step - 1 if len(window_ts) > 1 else np.array([], dtype=np.int64)
    warm_ts = ts[first:first + warmup]
    warm_gaps = int((np.diff(warm_ts) // step - 1).clip(min=0).sum()) if len(warm_ts) > 1 else 0
    coverage = {
        "expected_bars": int(expected),
        "present_bars": present,
        "missing_bars": int(expected - present),
        "max_gap_bars": int(gaps.max()) if len(gaps) else 0,
        "first_bar": str(pd.to_datetime(int(window_ts[0]), unit="ms")),
        "last_bar": str(pd.to_datetime(int(window_ts[-1]), unit="ms")),
        "warmup_bars": warmup,
        "warmup_missing_bars": warm_gaps,
        "complete": bool(present == expected),
    }
    return frame, win, coverage


def load_funding(dataset: dict) -> Optional[pd.DataFrame]:
    if dataset.get("funding") is None:
        return None
    df = _read_csv_gz(dataset["funding"]["abs_path"], FUNDING_COLUMNS)
    df["timestamp"] = pd.to_numeric(df["timestamp"], errors="coerce")
    df["rate"] = pd.to_numeric(df["rate"], errors="coerce")
    if df.isna().any().any():
        raise ManifestError(f"{dataset['key']}: non-numeric funding row")
    df["timestamp"] = df["timestamp"].astype("int64")
    if not bool((df["timestamp"].diff().iloc[1:] > 0).all()):
        raise ManifestError(f"{dataset['key']}: funding timestamps must be unique and strictly increasing")
    return df


def funding_coverage(funding: Optional[pd.DataFrame], start_ms: int, end_ms: int) -> dict:
    expected = int((end_ms - start_ms) // HOUR_MS)
    if funding is None or funding.empty:
        return {"available": False, "expected_hours": expected, "present_hours": 0,
                "missing_hours": expected, "max_gap_hours": None, "complete": False}
    t = funding["timestamp"].to_numpy()
    inside = t[(t >= start_ms) & (t < end_ms)]
    hours = np.unique((inside - start_ms) // HOUR_MS)
    present = int(len(hours))
    edges = np.concatenate([[-1], hours, [expected]])
    max_gap = int((np.diff(edges) - 1).max()) if len(edges) > 1 else expected
    return {
        "available": True,
        "expected_hours": expected,
        "present_hours": present,
        "missing_hours": int(expected - present),
        "max_gap_hours": max_gap,
        "complete": bool(present == expected),
        "sum_rate": float(funding["rate"].to_numpy()[(t >= start_ms) & (t < end_ms)].sum()),
    }


def attach_funding_cost(frame: pd.DataFrame, dataset: dict, window: dict):
    from funding_fetcher import attach_funding_accrual_column
    funding = load_funding(dataset)
    coverage = funding_coverage(funding, window["start_ms"], window["end_ms"])
    if funding is None or funding.empty:
        return frame.copy(), coverage
    shaped = pd.DataFrame({"timestamp": funding["timestamp"], "rate": funding["rate"]})
    return attach_funding_accrual_column(frame, shaped), coverage


def load_open_interest(dataset: dict) -> Optional[dict]:
    if dataset.get("open_interest") is None:
        return None
    from observation_replay import RecordingError, read_series
    try:
        series = read_series(dataset["open_interest"]["abs_path"])
    except RecordingError as exc:
        raise ManifestError(f"{dataset['key']}: {exc}")
    if series.get("coin") != dataset["coin"]:
        raise ManifestError(f"{dataset['key']}: open-interest series is for {series.get('coin')!r}")
    return series


def open_interest_coverage(series: Optional[dict], start_ms: int, end_ms: int) -> dict:
    if series is None:
        return {"available": False, "reason": "no open-interest series is attached to this dataset"}
    from observation_replay import coverage_report
    out = coverage_report(series, start_ms, end_ms)
    out["time_basis"] = series["time_basis"]
    out["source"] = series["source"]
    out["samples_sha256"] = series["samples_sha256"]
    return out


def attach_open_interest(manifest: dict, dataset: dict, window: dict):
    series = load_open_interest(dataset)
    coverage = open_interest_coverage(series, window["start_ms"], window["end_ms"])
    if series is None:
        return None, coverage
    from observation_replay import for_bars
    step = manifest["interval_ms"]
    return for_bars(series, step, step), coverage


def load_trade_flow(dataset: dict) -> Optional[dict]:
    if dataset.get("trade_flow") is None:
        return None
    from trade_flow_replay import TradeRecordingError, read_trade_series
    try:
        series = read_trade_series(dataset["trade_flow"]["abs_path"])
    except TradeRecordingError as exc:
        raise ManifestError(f"{dataset['key']}: {exc}")
    if series.get("coin") != dataset["coin"]:
        raise ManifestError(f"{dataset['key']}: trade-flow series is for {series.get('coin')!r}")
    return series


def trade_flow_coverage(series: Optional[dict], start_ms: int, end_ms: int) -> dict:
    if series is None:
        return {"available": False, "reason": "no trade-flow series is attached to this dataset"}
    step = int(series["interval_ms"])
    expected = max(0, (end_ms - start_ms) // step)
    inside = [iv for iv in series["intervals"] if start_ms <= iv["start_ms"] and iv["end_ms"] <= end_ms]
    complete = [iv for iv in inside if iv["status"] == "complete" and iv["invalid_ms"] is None]
    revoked = [iv for iv in inside if iv["status"] == "complete" and iv["invalid_ms"] is not None]
    reasons: dict = {}
    for iv in inside:
        if iv["status"] == "invalid" or iv["invalid_ms"] is not None:
            reasons[iv["reason"]] = reasons.get(iv["reason"], 0) + 1
    return {
        "available": bool(series.get("economic_evidence")) and bool(inside),
        "economic_evidence": bool(series.get("economic_evidence")),
        "refusals": list(series.get("refusals") or []),
        "expected_intervals": int(expected),
        "recorded_intervals": len(inside),
        "complete_intervals": len(complete),
        "revoked_after_finalize": len(revoked),
        "invalid_reasons": dict(sorted(reasons.items())),
        "complete_share": round(len(complete) / expected, 6) if expected else None,
        "intervals_sha256": series["intervals_sha256"],
        "side_evidence": series["side_evidence"],
    }


def attach_trade_flow(manifest: dict, dataset: dict, window: dict):
    series = load_trade_flow(dataset)
    coverage = trade_flow_coverage(series, window["start_ms"], window["end_ms"])
    if series is None:
        return None, coverage
    from trade_flow_replay import payload_from_series
    return payload_from_series(series, manifest["interval_ms"]), coverage


def load_volume_profile(dataset: dict) -> Optional[dict]:
    if dataset.get("volume_profile") is None:
        return None
    from trade_flow_replay import TradeRecordingError
    from volume_profile_replay import read_profile_series
    try:
        series = read_profile_series(dataset["volume_profile"]["abs_path"])
    except TradeRecordingError as exc:
        raise ManifestError(f"{dataset['key']}: {exc}")
    if series.get("coin") != dataset["coin"]:
        raise ManifestError(f"{dataset['key']}: volume-profile series is for {series.get('coin')!r}")
    return series


def volume_profile_coverage(series: Optional[dict], start_ms: int, end_ms: int) -> dict:
    if series is None:
        return {"available": False, "reason": "no volume-profile series is attached to this dataset"}
    from volume_profile_inputs import SESSION_MS, session_start
    first = session_start(start_ms)
    needed = list(range(first - SESSION_MS, end_ms - SESSION_MS, SESSION_MS))
    by_start = {s["session_start_ms"]: s for s in series["sessions"]}
    usable = [s for s in needed if by_start.get(s, {}).get("status") == "final"]
    revoked = [s for s in usable if by_start[s].get("invalid_ms")]
    missing = {}
    for s in needed:
        rec = by_start.get(s)
        code = "no_recording" if rec is None else (rec["reason_code"] if rec["status"] != "final" else "")
        if code:
            missing[code] = missing.get(code, 0) + 1
    return {
        "available": bool(series.get("economic_evidence")) and bool(usable),
        "economic_evidence": bool(series.get("economic_evidence")),
        "refusals": list(series.get("refusals") or []),
        "needed_prior_sessions": len(needed),
        "complete_prior_sessions": len(usable),
        "revoked_prior_sessions": len(revoked),
        "unusable_reasons": dict(sorted(missing.items())),
        "sessions_sha256": series["sessions_sha256"],
    }


def attach_volume_profile(manifest: dict, dataset: dict, window: dict):
    series = load_volume_profile(dataset)
    coverage = volume_profile_coverage(series, window["start_ms"], window["end_ms"])
    if series is None:
        return None, coverage
    from volume_profile_replay import payload_from_profile_series
    return payload_from_profile_series(series, manifest["interval_ms"]), coverage


def load_perp_premium(dataset: dict) -> Optional[dict]:
    if dataset.get("perp_premium") is None:
        return None
    from premium_replay import PremiumRecordingError, read_premium_series
    try:
        series = read_premium_series(dataset["perp_premium"]["abs_path"])
    except PremiumRecordingError as exc:
        raise ManifestError(f"{dataset['key']}: {exc}")
    if series.get("coin") != dataset["coin"]:
        raise ManifestError(f"{dataset['key']}: premium series is for {series.get('coin')!r}")
    return series


def attach_perp_premium(manifest: dict, dataset: dict, window: dict):
    from premium_replay import coverage_report, payload_from_series
    series = load_perp_premium(dataset)
    if series is None:
        return None, coverage_report(None, window["start_ms"], window["end_ms"])
    return payload_from_series(series, manifest["interval_ms"]), coverage_report(series, window["start_ms"], window["end_ms"])


def load_htf_candles(dataset: dict) -> Optional[pd.DataFrame]:
    if dataset.get("htf_candles") is None:
        return None
    df = _read_csv_gz(dataset["htf_candles"]["abs_path"], CANDLE_COLUMNS)
    ts = pd.to_numeric(df["timestamp"], errors="coerce")
    if ts.isna().any():
        raise ManifestError(f"{dataset['key']}: non-numeric htf_candles timestamp")
    ts = ts.astype("int64")
    step = INTERVAL_MS[HTF_CANDLE_INTERVAL]
    if not bool((ts.diff().iloc[1:] > 0).all()) or bool((ts % step != 0).any()):
        raise ManifestError(f"{dataset['key']}: htf_candles need strictly increasing {HTF_CANDLE_INTERVAL} opening times")
    out = pd.DataFrame({c: pd.to_numeric(df[c], errors="coerce").astype(float)
                        for c in ("open", "high", "low", "close", "volume")})
    out.insert(0, "timestamp", ts.to_numpy())
    return out


def htf_candles_coverage(frame: Optional[pd.DataFrame], start_ms: int, end_ms: int) -> dict:
    step = INTERVAL_MS[HTF_CANDLE_INTERVAL]
    expected = list(range((start_ms // step) * step, end_ms, step))
    if frame is None:
        return {"interval": HTF_CANDLE_INTERVAL, "expected_bars": len(expected), "present_bars": 0,
                "missing_bars": len(expected), "complete": False}
    have = set(int(t) for t in frame["timestamp"])
    present = sum(1 for t in expected if t in have)
    return {"interval": HTF_CANDLE_INTERVAL, "expected_bars": len(expected), "present_bars": present,
            "missing_bars": len(expected) - present, "complete": present == len(expected)}


def attach_htf_candles(manifest: dict, dataset: dict, window: dict, history_start_ms: Optional[int] = None):
    frame = load_htf_candles(dataset)
    start = (history_start_ms if history_start_ms is not None else window["start_ms"]) - HTF_CANDLE_HISTORY_MS
    coverage = htf_candles_coverage(frame, start, window["end_ms"])
    coverage["sha256"] = (dataset.get("htf_candles") or {}).get("sha256")
    if frame is None:
        return ({"available": False, "kind": "htf_candles", "interval_ms": INTERVAL_MS[HTF_CANDLE_INTERVAL],
                 "reason": f"{dataset['key']} attaches no htf_candles series"}, coverage)
    keep = frame[(frame["timestamp"] >= start) & (frame["timestamp"] < window["end_ms"])]
    rows = [[int(r[0]), float(r[1]), float(r[2]), float(r[3]), float(r[4]), float(r[5])]
            for r in keep.itertuples(index=False, name=None)]
    return ({"available": True, "kind": "htf_candles", "interval_ms": INTERVAL_MS[HTF_CANDLE_INTERVAL],
             "timestamp_kind": "open", "rows": rows, "sha256": coverage["sha256"]}, coverage)


def attach_funding_entry_input(frame: pd.DataFrame, dataset: dict, window: dict):
    from funding_fetcher import attach_funding_column
    funding = load_funding(dataset)
    coverage = funding_coverage(funding, window["start_ms"], window["end_ms"])
    if funding is None or funding.empty:
        raise ManifestError(f"{dataset['key']}: the funding entry input needs a pinned funding series")
    shaped = pd.DataFrame({"timestamp": funding["timestamp"], "rate": funding["rate"]})
    out = attach_funding_column(frame, shaped)
    coverage["entry_alignment"] = "backward_asof_bar_open"
    return out, coverage


def attach_macro_events(manifest: dict, dataset: dict, window: dict, params: Optional[dict] = None):
    import macro_event_inputs as mi
    params = params or {}
    cal_ref, quote_ref = dataset.get("macro_calendar"), dataset.get("macro_quotes")
    if cal_ref is None:
        raise ManifestError(f"{dataset['key']}: macro_event_breakout needs a macro_calendar series "
                            f"(schema {SCHEMA_V4})")
    for label, ref, key in (("calendar", cal_ref, "calendar_sha256"), ("quotes", quote_ref, "quote_sha256")):
        pinned = str(params.get(key) or "")
        if pinned and (ref is None or ref["sha256"] != pinned):
            raise ManifestError(f"{dataset['key']}: the strategy pins {label} {pinned}, the manifest attaches "
                                f"{(ref or {}).get('sha256')}")
    try:
        cal_doc, cal_sha = mi.load_calendar_artifact(cal_ref["abs_path"], cal_ref["sha256"])
        events = mi.calendar_payload(cal_doc, cal_sha)
        coverage = {"calendar_sha256": cal_sha, "calendar_kind": cal_doc["kind"],
                    "calendar": mi.calendar_coverage(cal_doc, params.get("event_type") or mi.EVENT_TYPE_FOMC,
                                                     window["start_ms"], window["end_ms"])}
        if quote_ref is not None:
            quote_doc, quote_sha = mi.load_quote_artifact(quote_ref["abs_path"], quote_ref["sha256"], dataset["coin"])
            quotes = mi.quote_payload(quote_doc, quote_sha)
            coverage["quote_sha256"] = quote_sha
            coverage["quote_records"] = len(quote_doc["records"])
        else:
            quotes = mi.unavailable_quotes("the manifest dataset attaches no macro_quotes series; no historical "
                                           "bid/ask record backs the spread gate", dataset["coin"])
            coverage["quote_sha256"] = None
            coverage["quote_records"] = 0
    except mi.MacroInputError as exc:
        raise ManifestError(f"{dataset['key']}: {exc}")
    return {"event_records": events, "spread_records": quotes}, coverage


def execution_spec(manifest: dict, dataset: dict, cost_multiplier: float = 1.0) -> dict:
    costs = manifest["costs"]
    mult = _finite_nonneg("cost_multiplier", cost_multiplier)
    return {
        "taker_fee_pct": costs["taker_fee_pct"],
        "maker_fee_pct": costs["maker_fee_pct"],
        "half_spread_pct": dataset["half_spread_bps"] / 10_000.0 * mult,
        "slippage_pct": costs["slippage_bps"] / 10_000.0 * mult,
        "size_decimals": dataset["size_decimals"],
        "min_notional_usd": costs["min_notional_usd"],
        "min_notional_margin": costs["min_notional_margin"],
    }


def slice_window(frame: pd.DataFrame, window: dict) -> pd.DataFrame:
    ts = frame["timestamp"].to_numpy()
    mask = (ts >= window["start_ms"]) & (ts < window["end_ms"])
    return frame.loc[mask].copy()


def _post_info(payload: dict, retries: int = 5) -> object:
    body = json.dumps(payload).encode("utf-8")
    last = None
    for attempt in range(retries):
        req = urllib.request.Request(HL_INFO_URL, data=body,
                                     headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except Exception as exc:
            last = exc
            time.sleep(2 * (attempt + 1))
    raise ManifestError(f"Hyperliquid info request failed: {last}")


def _fetch_hl_candles(coin: str, interval: str, start_ms: int, end_ms: int) -> pd.DataFrame:
    step = INTERVAL_MS[interval]
    now_ms = int(time.time() * 1000)
    end_ms = min(int(end_ms), now_ms - now_ms % step)
    rows = {}
    cursor = start_ms
    while cursor < end_ms:
        batch = _post_info({"type": "candleSnapshot",
                            "req": {"coin": coin, "interval": interval,
                                    "startTime": int(cursor), "endTime": int(end_ms)}})
        if not batch:
            break
        for c in batch:
            t = int(c["t"])
            if start_ms <= t and t + step <= end_ms:
                rows[t] = (t, c["o"], c["h"], c["l"], c["c"], c["v"])
        last_t = int(batch[-1]["t"])
        if last_t + step <= cursor:
            break
        cursor = last_t + step
        time.sleep(0.25)
    df = pd.DataFrame([rows[t] for t in sorted(rows)], columns=list(CANDLE_COLUMNS))
    return df


def _write_csv_gz(df: pd.DataFrame, path: str) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    text = df.to_csv(index=False, lineterminator="\n").encode("utf-8")
    buf = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=buf, mtime=0) as gz:
        gz.write(text)
    with open(path, "wb") as fh:
        fh.write(buf.getvalue())


def _read_staged_csv(path: str, columns: tuple) -> pd.DataFrame:
    if path.endswith(".gz"):
        return _read_csv_gz(path, columns)
    df = pd.read_csv(path)
    if tuple(df.columns) != columns:
        raise ManifestError(f"{path}: columns must be {list(columns)}, got {list(df.columns)}")
    return df


def _cost_scalar(raw, key: str, default: Optional[float] = None) -> float:
    val = raw.get(key)
    if val is None and default is not None:
        return _finite_nonneg(f"costs.{key}", default)
    if isinstance(val, dict) and "value" in val:
        val = val["value"]
    return _finite_nonneg(f"costs.{key}", val)


def _normalize_staged_costs(raw_costs: dict) -> tuple[dict, float]:
    if not isinstance(raw_costs, dict):
        raise ManifestError("acquisition costs must be an object")
    if "slippage_bps" in raw_costs:
        slippage_bps = _cost_scalar(raw_costs, "slippage_bps")
    elif "slippage_pct" in raw_costs:
        slippage_bps = _cost_scalar(raw_costs, "slippage_pct") * 10_000.0
    else:
        raise ManifestError("acquisition costs must include slippage_bps or slippage_pct")
    if "min_notional_usd" in raw_costs:
        min_notional_usd = _cost_scalar(raw_costs, "min_notional_usd")
    else:
        min_notional_usd = _cost_scalar(raw_costs, "min_order_notional_usd")
    if "min_notional_margin" in raw_costs:
        min_notional_margin = _cost_scalar(raw_costs, "min_notional_margin")
    else:
        min_notional_margin = _cost_scalar(raw_costs, "min_order_notional_margin")
    costs = {
        "taker_fee_pct": _cost_scalar(raw_costs, "taker_fee_pct"),
        "maker_fee_pct": _cost_scalar(raw_costs, "maker_fee_pct"),
        "slippage_bps": slippage_bps,
        "min_notional_usd": min_notional_usd,
        "min_notional_margin": min_notional_margin,
    }
    half_spread = _cost_scalar(raw_costs, "half_spread_bps", default=0.0)
    return costs, half_spread


def package_staged(
    staged_dir: str,
    acquisition_path: str,
    out_dir: str,
    *,
    coin: str,
    interval: str,
    windows: dict,
    warmup_bars: int,
    cutoff_ms: int,
    study: str = "backtest_drift_run",
) -> dict:
    """Verify staged market files against acquisition.json and package a verified frozen manifest.

    Reads only local staged files inside ``staged_dir`` and writes only inside ``out_dir``.
    Never performs any network request or touches any cache database.
    """
    staged_dir = os.path.abspath(staged_dir)
    out_dir = os.path.abspath(out_dir)
    if interval not in INTERVAL_MS:
        raise ManifestError(f"unsupported interval {interval!r}")
    step = INTERVAL_MS[interval]
    if isinstance(warmup_bars, bool) or not isinstance(warmup_bars, int) or warmup_bars < 0:
        raise ManifestError(f"warmup_bars must be a non-negative integer, got {warmup_bars!r}")
    if not isinstance(windows, dict) or not windows:
        raise ManifestError("windows must be a non-empty object")

    parsed_windows = {}
    min_start_ms = None
    max_end_ms = None
    for name, spec in windows.items():
        if not isinstance(spec, dict) or not spec.get("start") or not spec.get("end"):
            raise ManifestError(f"window {name!r} needs start and end")
        s_ms, e_ms = _ts_ms(spec["start"]), _ts_ms(spec["end"])
        if s_ms >= e_ms:
            raise ManifestError(f"window {name!r}: start must precede end")
        if e_ms > cutoff_ms:
            raise ManifestError(f"window {name!r}: end {e_ms} exceeds cutoff {cutoff_ms}")
        if (s_ms % step) != 0 or (e_ms % step) != 0:
            raise ManifestError(f"window {name!r}: bounds are off the {interval} grid")
        parsed_windows[name] = {
            "start": spec["start"],
            "end": spec["end"],
            "role": spec.get("role", "backtest drift comparison window"),
        }
        min_start_ms = s_ms if min_start_ms is None else min(min_start_ms, s_ms)
        max_end_ms = e_ms if max_end_ms is None else max(max_end_ms, e_ms)

    with open(acquisition_path, "rb") as fh:
        acq = json.load(fh)
    if not isinstance(acq, dict):
        raise ManifestError("acquisition.json must be a JSON object")
    files = acq.get("files")
    if not isinstance(files, dict):
        raise ManifestError("acquisition.json missing files map")
    for req_key in ("meta", "candles", "funding"):
        if req_key not in files:
            raise ManifestError(f"acquisition.json missing staged file entry {req_key!r}")

    staged_meta = _file_ref(staged_dir, files["meta"], "staged.meta", verify=True)
    staged_candles = _file_ref(staged_dir, files["candles"], "staged.candles", verify=True)
    staged_funding = _file_ref(staged_dir, files["funding"], "staged.funding", verify=True)

    size_table = _meta_size_decimals(staged_meta["abs_path"])
    if coin not in size_table:
        raise ManifestError(f"staged venue meta has no szDecimals entry for {coin!r}")
    size_decimals = size_table[coin]

    cdf = _read_staged_csv(staged_candles["abs_path"], CANDLE_COLUMNS)
    if cdf.empty:
        raise ManifestError(f"{coin} {interval}: staged candles are empty")
    ts = pd.to_numeric(cdf["timestamp"], errors="coerce")
    if ts.isna().any():
        raise ManifestError(f"{coin} {interval}: non-numeric candle timestamp")
    ts_arr = ts.astype("int64").to_numpy()
    if len(ts_arr) > 1 and not bool((np.diff(ts_arr) > 0).all()):
        raise ManifestError(f"{coin} {interval}: candle timestamps must be unique and strictly increasing")
    if bool(((ts_arr + step) > cutoff_ms).any()):
        latest_close = int((ts_arr + step).max())
        raise ManifestError(
            f"{coin} {interval}: staged candles include a bar closing at {latest_close} after cutoff {cutoff_ms}"
        )
    for col in ("open", "high", "low", "close", "volume"):
        vals = pd.to_numeric(cdf[col], errors="coerce").to_numpy(dtype=float)
        if not bool(np.isfinite(vals).all()):
            raise ManifestError(f"{coin} {interval}: non-finite candle {col}")
    o, h, l, c, v = (pd.to_numeric(cdf[k]).to_numpy(dtype=float) for k in ("open", "high", "low", "close", "volume"))
    if not bool((o > 0).all() and (c > 0).all() and (l > 0).all()
                and (h >= np.maximum(o, c)).all() and (l <= np.minimum(o, c)).all() and (v >= 0).all()):
        raise ManifestError(f"{coin} {interval}: invalid OHLCV candle values")

    req_candle_start = min_start_ms - warmup_bars * step
    req_candle_end = max_end_ms
    in_span = (ts_arr >= req_candle_start) & (ts_arr < req_candle_end)
    span_ts = ts_arr[in_span]
    expected_bars = int((req_candle_end - req_candle_start) // step)
    if len(span_ts) != expected_bars:
        raise ManifestError(
            f"{coin} {interval}: candle grid gap or missing bars (got {len(span_ts)}, expected {expected_bars} "
            f"over [{req_candle_start}, {req_candle_end}))"
        )
    if int(span_ts[0]) != req_candle_start or int(span_ts[-1]) != req_candle_end - step:
        raise ManifestError(f"{coin} {interval}: candle grid edge mismatch")
    if len(span_ts) > 1 and not bool((np.diff(span_ts) == step).all()):
        raise ManifestError(f"{coin} {interval}: candle grid gap detected")
    out_candles_df = cdf.loc[in_span].copy().reset_index(drop=True)
    out_candles_df["timestamp"] = span_ts

    fdf = _read_staged_csv(staged_funding["abs_path"], FUNDING_COLUMNS)
    if fdf.empty:
        raise ManifestError(f"{coin}: staged funding is empty")
    fts = pd.to_numeric(fdf["timestamp"], errors="coerce")
    frate = pd.to_numeric(fdf["rate"], errors="coerce")
    if fts.isna().any() or frate.isna().any() or not bool(np.isfinite(frate.to_numpy(dtype=float)).all()):
        raise ManifestError(f"{coin}: non-numeric or non-finite funding row")
    fts_arr = fts.astype("int64").to_numpy()
    if len(fts_arr) > 1 and not bool((np.diff(fts_arr) > 0).all()):
        raise ManifestError(f"{coin}: funding timestamps must be unique and strictly increasing")
    req_fund_start = min_start_ms - step + HOUR_MS
    req_fund_end = max_end_ms - step + HOUR_MS
    if req_fund_end > req_fund_start:
        f_in = (fts_arr >= req_fund_start) & (fts_arr < req_fund_end)
        f_span = fts_arr[f_in]
        expected_hours = int((req_fund_end - req_fund_start) // HOUR_MS)
        if len(f_span) != expected_hours or int(f_span[0]) != req_fund_start or int(f_span[-1]) != req_fund_end - HOUR_MS:
            raise ManifestError(
                f"{coin}: funding grid gap or missing hours (got {len(f_span)}, expected {expected_hours} "
                f"over [{req_fund_start}, {req_fund_end}))"
            )
        if len(f_span) > 1 and not bool((np.diff(f_span) == HOUR_MS).all()):
            raise ManifestError(f"{coin}: funding grid gap detected")
        out_funding_df = fdf.loc[f_in].copy().reset_index(drop=True)
        out_funding_df["timestamp"] = f_span
    else:
        out_funding_df = fdf.copy().reset_index(drop=True)
        out_funding_df["timestamp"] = fts_arr

    costs, half_spread = _normalize_staged_costs(acq.get("costs") or {})
    if "half_spread_bps" in acq:
        half_spread = _cost_scalar(acq, "half_spread_bps")

    prov = acq.get("provenance")
    if not isinstance(prov, dict) or prov.get("kind") not in PROVENANCE_KINDS or not str(prov.get("label") or "").strip():
        source_kind = str(acq.get("source") or "venue")
        if source_kind == "venue":
            prov = {"kind": "venue", "label": "Hyperliquid public /info via scheduler budgeted path"}
        else:
            prov = {"kind": "proxy", "label": f"staged frozen manifest ({source_kind})"}

    os.makedirs(out_dir, exist_ok=True)
    meta_rel = "venue_meta.json"
    candles_rel = f"{coin}_{interval}_candles.csv.gz"
    funding_rel = f"{coin}_funding.csv.gz"
    meta_out = os.path.join(out_dir, meta_rel)
    candles_out = os.path.join(out_dir, candles_rel)
    funding_out = os.path.join(out_dir, funding_rel)

    with open(staged_meta["abs_path"], "rb") as src_fh:
        meta_bytes = src_fh.read()
    with open(meta_out, "wb") as dst_fh:
        dst_fh.write(meta_bytes)
    _write_csv_gz(out_candles_df, candles_out)
    _write_csv_gz(out_funding_df, funding_out)

    manifest_doc = {
        "schema": SCHEMA,
        "study": study,
        "venue": "hyperliquid",
        "provenance": dict(prov),
        "interval": interval,
        "warmup_bars": warmup_bars,
        "windows": parsed_windows,
        "costs": costs,
        "acquisition": {
            "source": str(acq.get("source") or "staged"),
            "packaged_from": os.path.basename(acquisition_path),
            "cutoff_ms": int(cutoff_ms),
            "staged_sha256": {
                "meta": staged_meta["sha256"],
                "candles": staged_candles["sha256"],
                "funding": staged_funding["sha256"],
            },
        },
        "venue_reference": {
            "meta": {
                "path": meta_rel,
                "sha256": sha256_file(meta_out),
            }
        },
        "datasets": [
            {
                "coin": coin,
                "symbol": str(acq.get("symbol") or f"{coin}/USDT"),
                "size_decimals": size_decimals,
                "half_spread_bps": half_spread,
                "candles": {
                    "path": candles_rel,
                    "sha256": sha256_file(candles_out),
                },
                "funding": {
                    "path": funding_rel,
                    "sha256": sha256_file(funding_out),
                },
            }
        ],
    }

    manifest_path = os.path.join(out_dir, "manifest.json")
    fd, tmp_path = tempfile.mkstemp(prefix=".manifest.", suffix=".tmp", dir=out_dir)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(manifest_doc, fh, indent=2, allow_nan=False)
            fh.write("\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_path, manifest_path)
    except BaseException:
        if os.path.exists(tmp_path):
            os.unlink(tmp_path)
        raise

    return load_manifest(manifest_path, verify=True)


def _acquire_targets(manifest: dict) -> dict:
    base = manifest["base_dir"]
    raw = manifest["raw"]
    targets = {"meta": _resolve(base, raw["venue_reference"]["meta"]["path"])}
    if "l2_snapshot" in raw["venue_reference"]:
        targets["l2_snapshot"] = _resolve(base, raw["venue_reference"]["l2_snapshot"]["path"])
    for i, ds_raw in enumerate(raw["datasets"]):
        targets[f"candles:{i}"] = _resolve(base, ds_raw["candles"]["path"])
        if ds_raw.get("funding"):
            targets[f"funding:{i}"] = _resolve(base, ds_raw["funding"]["path"])
    paths = list(targets.values())
    if len(set(paths)) != len(paths) or manifest["path"] in paths:
        raise ManifestError("acquire targets must be distinct files other than the manifest")
    return targets


def _commit_staged(moves: list, staging: str) -> None:
    done = []
    try:
        for i, (staged, target) in enumerate(moves):
            os.makedirs(os.path.dirname(target), exist_ok=True)
            backup = None
            if os.path.exists(target):
                backup = os.path.join(staging, f"backup-{i}")
                os.replace(target, backup)
            done.append((target, backup))
            os.replace(staged, target)
    except BaseException as exc:
        try:
            for target, backup in reversed(done):
                if backup is not None:
                    os.replace(backup, target)
                elif os.path.exists(target):
                    os.remove(target)
        except BaseException as rollback_exc:
            raise ManifestError(
                f"acquire failed while replacing files ({exc}) and the rollback also failed "
                f"({rollback_exc}); the previous files are kept in {staging}") from exc
        raise


def acquire(manifest_path: str, write_hashes: bool = False, overwrite: bool = False) -> dict:
    if os.environ.get("HYPERLIQUID_SECRET_KEY"):
        raise ManifestError("refusing to acquire research data with HYPERLIQUID_SECRET_KEY set")
    manifest = load_manifest(manifest_path, verify=False)
    targets = _acquire_targets(manifest)
    existing = sorted(os.path.relpath(p, manifest["base_dir"])
                      for p in targets.values() if os.path.exists(p))
    if existing and not overwrite:
        raise ManifestError(
            "refusing to replace existing frozen inputs without --overwrite: "
            + ", ".join(existing))
    write_hashes = write_hashes or bool(existing)
    acq = manifest["acquisition"]
    start_ms, end_ms = _ts_ms(acq["start"]), _ts_ms(acq["end"])
    raw = manifest["raw"]
    report = {"acquired_at": pd.Timestamp.now(tz="UTC").isoformat(), "datasets": {},
              "replaced": existing, "hashes_written": write_hashes}

    staging = tempfile.mkdtemp(prefix=".acquire-staging-", dir=manifest["base_dir"])
    keep_staging = False
    try:
        staged = {key: os.path.join(staging, key.replace(":", "-")) for key in targets}

        meta = _post_info({"type": "meta"})
        with open(staged["meta"], "w") as fh:
            json.dump(meta, fh, sort_keys=True, indent=1)
            fh.write("\n")
        if "l2_snapshot" in targets:
            books = {}
            for ds in manifest["datasets"]:
                book = _post_info({"type": "l2Book", "coin": ds["coin"]})
                levels = book.get("levels") or [[], []]
                bid = float(levels[0][0]["px"]) if levels[0] else float("nan")
                ask = float(levels[1][0]["px"]) if levels[1] else float("nan")
                mid = (bid + ask) / 2.0
                books[ds["coin"]] = {"time": book.get("time"), "best_bid": bid, "best_ask": ask,
                                     "half_spread_bps": (ask - bid) / 2.0 / mid * 10_000.0}
            with open(staged["l2_snapshot"], "w") as fh:
                json.dump(books, fh, sort_keys=True, indent=1)
                fh.write("\n")
            report["l2_snapshot"] = books

        from funding_fetcher import load_cached_funding
        from storage import load_funding_coverage
        with tempfile.TemporaryDirectory() as tmp:
            db_path = os.path.join(tmp, "funding.db")
            for i, (ds_raw, ds) in enumerate(zip(raw["datasets"], manifest["datasets"])):
                candles = _fetch_hl_candles(ds["coin"], manifest["interval"], start_ms, end_ms)
                if candles.empty:
                    raise ManifestError(f"{ds['key']}: venue returned no candles")
                _write_csv_gz(candles, staged[f"candles:{i}"])
                entry = {"candles": len(candles),
                         "first": str(pd.to_datetime(int(candles["timestamp"].iloc[0]), unit="ms")),
                         "last": str(pd.to_datetime(int(candles["timestamp"].iloc[-1]), unit="ms"))}
                if ds_raw.get("funding"):
                    funding = None
                    for attempt in range(5):
                        funding = load_cached_funding(ds["coin"], acq["start"], end_date=acq["end"],
                                                      db_path=db_path)
                        if funding is not None and not funding.empty:
                            break
                        time.sleep(15 * (attempt + 1))
                    if funding is None or funding.empty:
                        raise ManifestError(f"{ds['key']}: funding acquisition returned no rows")
                    fdf = funding[["timestamp", "rate"]].copy()
                    fdf = fdf[(fdf["timestamp"] >= start_ms) & (fdf["timestamp"] < end_ms)]
                    fdf = fdf.sort_values("timestamp").drop_duplicates("timestamp")
                    _write_csv_gz(fdf.reset_index(drop=True), staged[f"funding:{i}"])
                    entry["funding_rows"] = int(len(fdf))
                    entry["funding_store_coverage"] = load_funding_coverage(
                        "hyperliquid", ds["coin"], db_path=db_path)
                report["datasets"][ds["key"]] = entry

        moves = [(staged[key], targets[key]) for key in targets]
        if write_hashes:
            raw["venue_reference"]["meta"]["sha256"] = sha256_file(staged["meta"])
            if "l2_snapshot" in targets:
                raw["venue_reference"]["l2_snapshot"]["sha256"] = sha256_file(
                    staged["l2_snapshot"])
            for i, ds_raw in enumerate(raw["datasets"]):
                ds_raw["candles"]["sha256"] = sha256_file(staged[f"candles:{i}"])
                if ds_raw.get("funding"):
                    ds_raw["funding"]["sha256"] = sha256_file(staged[f"funding:{i}"])
            staged_manifest = os.path.join(staging, "manifest.json")
            with open(staged_manifest, "w") as fh:
                json.dump(raw, fh, indent=2)
                fh.write("\n")
            moves.append((staged_manifest, manifest["path"]))
        try:
            _commit_staged(moves, staging)
        except ManifestError:
            keep_staging = True
            raise
    finally:
        if not keep_staging:
            shutil.rmtree(staging, ignore_errors=True)
    return report


def verify_report(manifest: dict) -> dict:
    out = {"study": manifest["study"], "provenance": manifest["provenance"], "datasets": {}}
    for ds in manifest["datasets"]:
        candles = load_candles(ds)
        out["datasets"][ds["key"]] = {
            "candles": len(candles),
            "first": str(candles.index[0]),
            "last": str(candles.index[-1]),
            "windows": {},
        }
        funding = load_funding(ds)
        oi = load_open_interest(ds)
        flow = load_trade_flow(ds)
        premium = load_perp_premium(ds)
        for name, win in manifest["windows"].items():
            _, _, cov = window_frame(manifest, ds, name)
            out["datasets"][ds["key"]]["windows"][name] = {
                "candles": cov,
                "funding": funding_coverage(funding, win["start_ms"], win["end_ms"]),
            }
            if ds.get("open_interest") is not None:
                out["datasets"][ds["key"]]["windows"][name]["open_interest"] = open_interest_coverage(
                    oi, win["start_ms"], win["end_ms"])
            if ds.get("trade_flow") is not None:
                out["datasets"][ds["key"]]["windows"][name]["trade_flow"] = trade_flow_coverage(
                    flow, win["start_ms"], win["end_ms"])
            if ds.get("macro_calendar") is not None:
                _, macro_cov = attach_macro_events(manifest, ds, win)
                out["datasets"][ds["key"]]["windows"][name]["macro_events"] = macro_cov
            if ds.get("perp_premium") is not None:
                from premium_replay import coverage_report as premium_coverage
                out["datasets"][ds["key"]]["windows"][name]["perp_premium"] = premium_coverage(
                    premium, win["start_ms"], win["end_ms"])
    return out


def main(argv=None) -> int:
    p = argparse.ArgumentParser(description="Frozen offline candle manifest: verify or acquire (#1649)")
    sub = p.add_subparsers(dest="cmd", required=True)
    v = sub.add_parser("verify", help="Verify hashes, warm-up and coverage offline (no network)")
    v.add_argument("--manifest", required=True)
    a = sub.add_parser("acquire", help="Fetch public venue data into the manifest's paths (network)")
    a.add_argument("--manifest", required=True)
    a.add_argument("--write-hashes", action="store_true",
                   help="Record the new files' sha256 values in the manifest")
    a.add_argument("--overwrite", action="store_true",
                   help="Replace existing frozen inputs. Without it, acquire refuses when any "
                        "target file exists. Files are staged and moved into place with their "
                        "hashes only after every fetch succeeds.")
    args = p.parse_args(argv)
    try:
        if args.cmd == "verify":
            print(json.dumps(verify_report(load_manifest(args.manifest)), indent=2, default=str))
        else:
            print(json.dumps(acquire(args.manifest, write_hashes=args.write_hashes,
                                     overwrite=args.overwrite), indent=2, default=str))
    except ManifestError as exc:
        print(f"manifest error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
