#!/usr/bin/env python3
from __future__ import annotations

import argparse
import json
import math
import os
import sys

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.abspath(os.path.join(_THIS_DIR, ".."))
for _p in (_THIS_DIR, os.path.join(_REPO, "shared_tools")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

import offline_manifest as om
import di_momentum
import di_momentum_reach as reach
from closed_bar import (
    RULE_HYPERLIQUID_NATIVE,
    RULE_OPENING_TIME,
    ClosedBarHold,
    interval_ms_for,
    select_opening_time,
)

INPUTS_SCHEMA = "di_momentum_reach_inputs/v1"
PROTOCOL_SCHEMA = "di_momentum_reach_protocol/v1"
REPORT_SCHEMA = "di_momentum_reach_report/v1"
ARTIFACT_SCHEMA = "go-trader.di-momentum-reach"
ARTIFACT_VERSION = 1

HL_COLUMNS = ("open_ms", "close_ms", "open", "high", "low", "close", "volume")
OPEN_COLUMNS = om.CANDLE_COLUMNS
VENUE_RULES = {"hyperliquid": RULE_HYPERLIQUID_NATIVE}
PROVENANCE_KINDS = ("venue", "proxy", "fixture")
REACH_RATES = [[1, 2], [1, 4], [1, 10]]

MAX_TABLE_ENTRIES = 2048
MAX_CELLS = 512
MAX_HORIZON_BARS = 10_000

SOURCE_FILES = (
    "backtest/di_momentum_reach_study.py",
    "shared_tools/di_momentum.py",
    "shared_tools/di_momentum_reach.py",
    "shared_tools/closed_bar.py",
    "shared_tools/atr.py",
    "shared_strategies/open/adx_trend.py",
)

DATASET_KEYS = {"key", "venue", "network", "instrument_class", "symbol", "timeframe", "timestamp_rule", "candles"}
CANDLE_REF_KEYS = {"path", "sha256", "rows", "first_open_ms", "last_open_ms"}
MEASUREMENT_KEYS = {
    "version", "barrier_atr", "pullback_atr", "horizon_bars", "stratum_ms", "matches_per_signal", "seed",
    "min_determinate", "min_coverage_pct", "require_each_half", "supported_max_atr", "max_table_entries",
    "reach_rates",
} | set(reach.PINNED_RULES)
SETTING_KEYS = {"dataset", "period", "adx_threshold", "sample_start_ms", "split_ms", "sample_end_ms"}

PROVISIONAL_NOTE = (
    "The umbrella's OKX study figures (BTC 30m medians of 0.71 ATR after an adverse signal and 0.69 ATR at random "
    "moments) stay provisional: their inputs, dataset versions, seeds and event-order rules are not pinned here. "
    "OKX cells are research-only and never display.")


class ReachStudyError(ValueError):
    pass


def _int(value, label: str, lo: int | None = None, hi: int | None = None) -> int:
    if isinstance(value, bool) or not isinstance(value, int):
        raise ReachStudyError(f"{label} must be an integer, got {value!r}")
    if (lo is not None and value < lo) or (hi is not None and value > hi):
        raise ReachStudyError(f"{label} {value} is outside {lo}..{hi}")
    return value


def _float(value, label: str, positive: bool = True) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(float(value)):
        raise ReachStudyError(f"{label} must be a finite number, got {value!r}")
    if positive and float(value) <= 0:
        raise ReachStudyError(f"{label} must be positive, got {value!r}")
    return float(value)


def _exact_keys(obj, keys: set, label: str) -> dict:
    if not isinstance(obj, dict):
        raise ReachStudyError(f"{label} must be an object")
    extra = sorted(set(obj) - keys)
    missing = sorted(keys - set(obj))
    if extra or missing:
        raise ReachStudyError(f"{label}: unknown fields {extra}, missing fields {missing}")
    return obj


def _read_json(path: str) -> tuple[dict, str]:
    with open(path, "rb") as fh:
        raw = fh.read()
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise ReachStudyError(f"{path} is not JSON: {exc}")
    return doc, reach.sha256_hex(raw)


def _load_bars(ds: dict, path: str) -> list:
    interval = ds["interval_ms"]
    hl = ds["venue"] == "hyperliquid"
    try:
        df = om._read_csv_gz(path, HL_COLUMNS if hl else OPEN_COLUMNS)
    except om.ManifestError as exc:
        raise ReachStudyError(str(exc))
    bars = []
    prev = None
    for i, row in enumerate(df.itertuples(index=False)):
        try:
            open_ms = int(row[0])
        except (TypeError, ValueError):
            raise ReachStudyError(f"{ds['candles']['path']}: row {i} has no integer opening time")
        if open_ms % interval:
            raise ReachStudyError(f"{ds['candles']['path']}: row {i} opens at {open_ms}, off the {ds['timeframe']} grid")
        if prev is not None and open_ms <= prev:
            raise ReachStudyError(f"{ds['candles']['path']}: row {i} does not open after row {i - 1}")
        prev = open_ms
        offset = 2 if hl else 1
        if hl:
            try:
                close_ms = int(row[1])
            except (TypeError, ValueError):
                raise ReachStudyError(f"{ds['candles']['path']}: row {i} has no integer closing time")
            if close_ms != open_ms + interval - 1:
                raise ReachStudyError(
                    f"{ds['candles']['path']}: row {i} closes at {close_ms}, expected {open_ms + interval - 1}")
        else:
            close_ms = None
        try:
            vals = [float(row[offset + k]) for k in range(5)]
        except (TypeError, ValueError):
            raise ReachStudyError(f"{ds['candles']['path']}: row {i} has an unreadable price or volume")
        bars.append({"open_ms": open_ms, "close_ms": close_ms, "ohlcv": vals,
                     "bar": reach.Bar(open_ms, vals[0], vals[1], vals[2], vals[3])})
    ref = ds["candles"]
    if len(bars) != ref["rows"]:
        raise ReachStudyError(f"{ref['path']}: {len(bars)} rows, the manifest pins {ref['rows']}")
    if not bars or bars[0]["open_ms"] != ref["first_open_ms"] or bars[-1]["open_ms"] != ref["last_open_ms"]:
        raise ReachStudyError(f"{ref['path']}: the bar range does not match the manifest")
    return bars


def load_inputs(manifest_path: str) -> dict:
    manifest_path = os.path.abspath(manifest_path)
    base = os.path.dirname(manifest_path)
    doc, digest = _read_json(manifest_path)
    _exact_keys(doc, {"schema", "datasets"}, "inputs manifest")
    if doc["schema"] != INPUTS_SCHEMA:
        raise ReachStudyError(f"inputs manifest schema must be {INPUTS_SCHEMA!r}, got {doc['schema']!r}")
    if not isinstance(doc["datasets"], list) or not doc["datasets"]:
        raise ReachStudyError("inputs manifest needs at least one dataset")
    out = {}
    for i, ds in enumerate(doc["datasets"]):
        ds = dict(_exact_keys(ds, DATASET_KEYS, f"dataset[{i}]"))
        key = ds["key"]
        if not isinstance(key, str) or not key or key in out:
            raise ReachStudyError(f"dataset[{i}] key {key!r} is blank or duplicated")
        for field in ("venue", "network", "instrument_class", "symbol", "timeframe"):
            v = ds[field]
            if not isinstance(v, str) or not v or v != v.strip() or any(c in v for c in "|\x00\n\r\t"):
                raise ReachStudyError(f"dataset {key}: {field} {v!r} is not a clean identity value")
        want_rule = VENUE_RULES.get(ds["venue"], RULE_OPENING_TIME)
        if ds["timestamp_rule"] != want_rule:
            raise ReachStudyError(f"dataset {key}: timestamp_rule must be {want_rule!r} for venue {ds['venue']!r}")
        try:
            ds["interval_ms"] = interval_ms_for(ds["timeframe"])
        except ClosedBarHold as exc:
            raise ReachStudyError(f"dataset {key}: {exc.reason}")
        ref = _exact_keys(ds["candles"], CANDLE_REF_KEYS, f"dataset {key} candles")
        for field in ("rows", "first_open_ms", "last_open_ms"):
            _int(ref[field], f"dataset {key} candles.{field}", 1)
        try:
            path = om._resolve(base, ref["path"])
        except om.ManifestError as exc:
            raise ReachStudyError(f"dataset {key}: {exc}")
        if not os.path.isfile(path):
            raise ReachStudyError(f"dataset {key}: pinned input {ref['path']} is missing")
        actual = om.sha256_file(path)
        if actual != ref["sha256"]:
            raise ReachStudyError(f"dataset {key}: pinned input {ref['path']} hash {actual} does not match {ref['sha256']}")
        ds["bars"] = _load_bars(ds, path)
        out[key] = ds
    return {"path": manifest_path, "sha256": digest, "datasets": out}


def load_protocol(path: str, datasets: dict) -> dict:
    doc, digest = _read_json(path)
    _exact_keys(doc, {"schema", "provenance", "published_at_ms", "expires_at_ms", "measurement", "settings"}, "protocol")
    if doc["schema"] != PROTOCOL_SCHEMA:
        raise ReachStudyError(f"protocol schema must be {PROTOCOL_SCHEMA!r}, got {doc['schema']!r}")
    prov = _exact_keys(doc["provenance"], {"kind", "label"}, "protocol provenance")
    if prov["kind"] not in PROVENANCE_KINDS or not isinstance(prov["label"], str) or not prov["label"]:
        raise ReachStudyError(f"protocol provenance kind must be one of {PROVENANCE_KINDS} with a label")
    published = _int(doc["published_at_ms"], "published_at_ms", 1)
    expires = _int(doc["expires_at_ms"], "expires_at_ms", published + 1)
    m = _exact_keys(doc["measurement"], MEASUREMENT_KEYS, "protocol measurement")
    if m["version"] != reach.MEASUREMENT_VERSION:
        raise ReachStudyError(f"measurement version must be {reach.MEASUREMENT_VERSION!r}")
    for name, value in reach.PINNED_RULES.items():
        if m[name] != value:
            raise ReachStudyError(f"measurement {name} must be {value!r}; no other rule is implemented")
    _float(m["barrier_atr"], "barrier_atr")
    _float(m["pullback_atr"], "pullback_atr")
    _float(m["supported_max_atr"], "supported_max_atr")
    _int(m["horizon_bars"], "horizon_bars", 1, MAX_HORIZON_BARS)
    _int(m["stratum_ms"], "stratum_ms", 1)
    _int(m["matches_per_signal"], "matches_per_signal", 1, 1000)
    _int(m["min_determinate"], "min_determinate", 1)
    _int(m["min_coverage_pct"], "min_coverage_pct", 0, 100)
    _int(m["max_table_entries"], "max_table_entries", 1, MAX_TABLE_ENTRIES)
    if not isinstance(m["require_each_half"], bool):
        raise ReachStudyError("require_each_half must be a boolean")
    if not isinstance(m["seed"], str) or not m["seed"]:
        raise ReachStudyError("seed must be a non-empty string")
    if m["reach_rates"] != REACH_RATES:
        raise ReachStudyError(f"reach_rates must be {REACH_RATES}")
    if not isinstance(doc["settings"], list) or not doc["settings"]:
        raise ReachStudyError("protocol needs at least one setting")
    settings = []
    seen = set()
    for i, s in enumerate(doc["settings"]):
        s = dict(_exact_keys(s, SETTING_KEYS, f"setting[{i}]"))
        if s["dataset"] not in datasets:
            raise ReachStudyError(f"setting[{i}] names unknown dataset {s['dataset']!r}")
        _int(s["period"], f"setting[{i}].period", 2, di_momentum.MAX_PERIOD)
        s["adx_threshold"] = _float(s["adx_threshold"], f"setting[{i}].adx_threshold", positive=False)
        if not 0 <= s["adx_threshold"] <= 100:
            raise ReachStudyError(f"setting[{i}].adx_threshold must be in 0..100")
        start = _int(s["sample_start_ms"], f"setting[{i}].sample_start_ms", 1)
        split = _int(s["split_ms"], f"setting[{i}].split_ms", start + 1)
        _int(s["sample_end_ms"], f"setting[{i}].sample_end_ms", split + 1)
        ident = (s["dataset"], s["period"], s["adx_threshold"])
        if ident in seen:
            raise ReachStudyError(f"setting[{i}] repeats dataset, period and threshold")
        seen.add(ident)
        settings.append(s)
    return {"sha256": digest, "provenance": prov, "published_at_ms": published, "expires_at_ms": expires,
            "measurement": m, "settings": settings}


def _signal_at(ds: dict, i: int, period: int):
    bars = ds["bars"]
    need = di_momentum.required_rows(period)
    if i + 1 < need:
        return None
    window = bars[i - need + 1:i + 1]
    interval = ds["interval_ms"]
    cutoff = bars[i]["open_ms"] + interval
    try:
        if ds["venue"] == "hyperliquid":
            rows = [[b["close_ms"]] + list(b["ohlcv"]) for b in window]
            timing = {"rule": RULE_HYPERLIQUID_NATIVE, "interval_ms": interval,
                      "bars": [[b["open_ms"], b["close_ms"], True] for b in window]}
            res = di_momentum.compute(rows, timing, ds["timeframe"], period, cutoff)
        else:
            rows = [[b["open_ms"]] + list(b["ohlcv"]) for b in window]
            sel = select_opening_time(rows, timeframe=ds["timeframe"], cutoff_ms=cutoff, keep=need, min_rows=need)
            res = di_momentum.compute_selected(di_momentum.verify_selection(sel, ds["timeframe"]), period)
    except (ClosedBarHold, ValueError, ArithmeticError):
        return None
    if res["bar_open_ms"] != bars[i]["open_ms"]:
        return None
    if not (math.isfinite(res["atr"]) and res["atr"] > 0 and math.isfinite(res["close"]) and res["close"] > 0):
        return None
    return res


def _cohort(entries: list) -> dict:
    counts = {"selected": len(entries), "determinate": 0, "ambiguous": 0, "incomplete": 0}
    touch = {k: 0 for k in (reach.TOUCH_ADVERSE, reach.TOUCH_FAVORABLE, reach.TOUCH_TIE, reach.TOUCH_NEITHER,
                            reach.TOUCH_INCOMPLETE)}
    values = []
    for e in entries:
        counts[e["excursion"].outcome] += 1
        touch[e["touch"]] += 1
        if e["excursion"].outcome == reach.OUTCOME_DETERMINATE:
            values.append(e["excursion"].value)
    return {"counts": counts, "first_touch": touch, "excursion": reach.excursion_summary(values), "values": values}


def _passes(counts: dict, m: dict) -> bool:
    det, sel = counts["determinate"], counts["selected"]
    return det >= m["min_determinate"] and det * 100 >= m["min_coverage_pct"] * sel


def _lookups(table: list, determinate: int, supported_max: float) -> dict:
    levels = []
    for num, den in REACH_RATES:
        e = reach.level_for_rate(table, determinate, num, den)
        levels.append({"num": num, "den": den, "d": e["d"] if e else None, "n": e["n"] if e else None})
    probes = [-0.5, 0.0, table[0]["d"] / 2, supported_max, supported_max * 1.5]
    for k, e in enumerate(table):
        probes.append(e["d"])
        if k + 1 < len(table):
            probes.append((e["d"] + table[k + 1]["d"]) / 2)
    shares = [{"distance_atr": float(d), "n": reach.share_at(table, d)} for d in sorted(set(probes))]
    return {"determinate": determinate, "levels": levels, "shares": shares}


def run_setting(ds: dict, s: dict, m: dict, measurement_sha: str) -> tuple[list, list, dict]:
    bars = ds["bars"]
    interval = ds["interval_ms"]
    period = s["period"]
    sig = [_signal_at(ds, i, period) for i in range(len(bars))]
    cls = [di_momentum.classify(r["adx"], r["plus_di"], r["minus_di"], s["adx_threshold"]) if r else None for r in sig]
    in_range = [i for i, b in enumerate(bars) if s["sample_start_ms"] <= b["open_ms"] < s["sample_end_ms"]]
    closure = next((r["closure_rule"] for r in sig if r), None)
    result = {"dataset": ds["key"], "period": period, "adx_threshold": s["adx_threshold"],
              "sample": {"start_ms": s["sample_start_ms"], "split_ms": s["split_ms"], "end_ms": s["sample_end_ms"]},
              "eligible_bars": sum(1 for i in in_range if sig[i]), "bars_in_sample": len(in_range), "directions": {}}
    cells, lookups = [], []
    for direction in reach.DIRECTIONS:
        signals = []
        for i in in_range:
            if not sig[i] or cls[i] != direction or i == 0 or not sig[i - 1]:
                continue
            if bars[i - 1]["open_ms"] != bars[i]["open_ms"] - interval or cls[i - 1] == direction:
                continue
            signals.append(i)
        signal_set = set(signals)
        stratum = {i: (bars[i]["open_ms"] - s["sample_start_ms"]) // m["stratum_ms"] for i in in_range}
        sig_counts: dict = {}
        for i in signals:
            sig_counts[stratum[i]] = sig_counts.get(stratum[i], 0) + 1
        cands = [(bars[i]["open_ms"], stratum[i]) for i in in_range if sig[i] and i not in signal_set]
        chosen, shortfall = reach.select_random(cands, sig_counts, m["matches_per_signal"], m["seed"], direction)
        by_open = {b["open_ms"]: i for i, b in enumerate(bars)}
        randoms = [by_open[t] for t in chosen]
        selection_sha = reach.sha256_hex(reach.canonical_bytes({"signals": [bars[i]["open_ms"] for i in signals],
                                                                "random": chosen}))

        def measure(i):
            fwd = [b["bar"] for b in bars[i + 1:i + 1 + m["horizon_bars"]]]
            r = sig[i]
            return {"i": i, "half": "first_half" if bars[i]["open_ms"] < s["split_ms"] else "second_half",
                    "excursion": reach.measure_excursion(r["close"], r["atr"], direction, fwd, bars[i]["open_ms"], interval,
                                                         m["horizon_bars"], m["pullback_atr"]),
                    "touch": reach.first_touch(r["close"], r["atr"], direction, fwd, bars[i]["open_ms"], interval,
                                               m["horizon_bars"], m["barrier_atr"])}

        cohorts = {}
        for name, idx in (("signal", signals), ("random", randoms)):
            measured = [measure(i) for i in idx]
            cohorts[name] = {"full": _cohort(measured)}
            for half in ("first_half", "second_half"):
                cohorts[name][half] = _cohort([e for e in measured if e["half"] == half])
        rnd = cohorts["random"]
        reasons = []
        if not _passes(rnd["full"]["counts"], m):
            reasons.append("full_range_coverage_or_sample_size")
        if m["require_each_half"]:
            for half in ("first_half", "second_half"):
                if not _passes(rnd[half]["counts"], m):
                    reasons.append(f"{half}_coverage_or_sample_size")
        table = []
        if not reasons:
            table = reach.build_table(rnd["full"]["values"], float(m["supported_max_atr"]))
            if len(table) > m["max_table_entries"]:
                reasons.append("table_bound")
        key = {
            "venue": ds["venue"], "network": ds["network"], "instrument_class": ds["instrument_class"],
            "symbol": ds["symbol"], "timeframe": ds["timeframe"], "direction": direction,
            "signal": {"calc_version": di_momentum.CALC_VERSION, "closure_rule": closure, "period": period,
                       "adx_threshold": s["adx_threshold"], "atr_period": di_momentum.ATR_PERIOD,
                       "atr_method": di_momentum.ATR_METHOD, "rows": di_momentum.required_rows(period)},
            "measurement_sha256": measurement_sha,
        }
        if closure is None:
            reasons.append("no_eligible_bar")
        published = not reasons
        result["directions"][direction] = {
            "key": key, "published": published, "unpublished_reasons": reasons,
            "random_shortfall_by_stratum": shortfall, "anchor_selection_sha256": selection_sha,
            "cohorts": {name: {part: {k: v for k, v in c.items() if k != "values"} for part, c in parts.items()}
                        for name, parts in cohorts.items()},
        }
        if published:
            counts = {part: rnd[part]["counts"] for part in ("full", "first_half", "second_half")}
            cells.append({"key": key, "sample": result["sample"], "counts": counts,
                          "supported_max_atr": float(m["supported_max_atr"]), "table": table})
            lk = _lookups(table, rnd["full"]["counts"]["determinate"], float(m["supported_max_atr"]))
            lk["key"] = key
            lookups.append(lk)
    return cells, lookups, result


def _source_hashes() -> list:
    return [{"path": rel, "sha256": om.sha256_file(os.path.join(_REPO, rel))} for rel in SOURCE_FILES]


def _write_atomic(path: str, data: bytes) -> None:
    tmp = path + ".tmp"
    with open(tmp, "wb") as fh:
        fh.write(data)
        fh.flush()
        os.fsync(fh.fileno())
    os.replace(tmp, path)


def run(manifest_path: str, protocol_path: str, out_dir: str) -> dict:
    inputs = load_inputs(manifest_path)
    proto = load_protocol(protocol_path, inputs["datasets"])
    m = proto["measurement"]
    measurement_sha = reach.sha256_hex(reach.canonical_bytes(m))
    cells, lookups, results = [], [], []
    for s in proto["settings"]:
        c, lk, res = run_setting(inputs["datasets"][s["dataset"]], s, m, measurement_sha)
        cells.extend(c)
        lookups.extend(lk)
        results.append(res)
    if len(cells) > MAX_CELLS:
        raise ReachStudyError(f"{len(cells)} cells exceed the {MAX_CELLS} cell bound")
    keys = [reach.canonical_bytes(c["key"]) for c in cells]
    if len(set(keys)) != len(keys):
        raise ReachStudyError("two settings produce the same cell key")
    provenance = {
        "kind": proto["provenance"]["kind"], "label": proto["provenance"]["label"],
        "inputs_manifest_sha256": inputs["sha256"], "protocol_sha256": proto["sha256"],
        "datasets": [{"key": k, "venue": d["venue"], "network": d["network"], "instrument_class": d["instrument_class"],
                      "symbol": d["symbol"], "timeframe": d["timeframe"], "sha256": d["candles"]["sha256"],
                      "rows": d["candles"]["rows"], "first_open_ms": d["candles"]["first_open_ms"],
                      "last_open_ms": d["candles"]["last_open_ms"]} for k, d in sorted(inputs["datasets"].items())],
        "source_files": _source_hashes(),
    }
    body = {"published_at_ms": proto["published_at_ms"], "expires_at_ms": proto["expires_at_ms"],
            "provenance": provenance, "measurement": m, "measurement_sha256": measurement_sha, "cells": cells}
    body_bytes = reach.canonical_bytes(body)
    content_sha = reach.sha256_hex(body_bytes)
    artifact = {"schema": ARTIFACT_SCHEMA, "version": ARTIFACT_VERSION, "content_sha256": content_sha, "body": body}
    artifact_bytes = reach.canonical_bytes(artifact)
    if reach.canonical_bytes(json.loads(artifact_bytes)["body"]) != body_bytes:
        raise ReachStudyError("the artifact body is not canonical")
    report = {
        "schema": REPORT_SCHEMA, "provenance": provenance, "measurement": m, "measurement_sha256": measurement_sha,
        "published_at_ms": proto["published_at_ms"], "expires_at_ms": proto["expires_at_ms"],
        "artifact_content_sha256": content_sha, "settings": results, "lookups": lookups,
        "published_cells": len(cells), "provisional_note": PROVISIONAL_NOTE,
        "note": "Past observations only: no forecast, target price or stop advice.",
    }
    os.makedirs(out_dir, exist_ok=True)
    _write_atomic(os.path.join(out_dir, "report.json"), reach.canonical_bytes(report) + b"\n")
    _write_atomic(os.path.join(out_dir, "artifact.json"), artifact_bytes)
    unpublished = [{"dataset": r["dataset"], "period": r["period"], "direction": d, "reasons": v["unpublished_reasons"]}
                   for r in results for d, v in sorted(r["directions"].items()) if not v["published"]]
    return {"ok": True, "artifact_content_sha256": content_sha, "published_cells": len(cells),
            "unpublished": unpublished, "out_dir": os.path.abspath(out_dir)}


def measure_anchor(manifest_path: str, dataset: str, period: int, anchor_open_ms: int, direction: str,
                   horizon_bars: int, pullback_atr: float, stop_atr=None, stop_omitted: str = "") -> dict:
    inputs = load_inputs(manifest_path)
    ds = inputs["datasets"].get(dataset)
    if ds is None:
        raise ReachStudyError(f"unknown dataset {dataset!r}")
    if ds["venue"] != "hyperliquid":
        raise ReachStudyError("the outcome measurement uses Hyperliquid native close times only")
    _int(period, "period", 2, di_momentum.MAX_PERIOD)
    _int(horizon_bars, "horizon_bars", 1, MAX_HORIZON_BARS)
    pullback_atr = _float(pullback_atr, "pullback_atr")
    if direction not in reach.DIRECTIONS:
        raise ReachStudyError(f"direction must be one of {reach.DIRECTIONS}")
    if stop_atr is not None:
        stop_atr = _float(stop_atr, "stop_atr")
    idx = next((i for i, b in enumerate(ds["bars"]) if b["open_ms"] == anchor_open_ms), None)
    if idx is None:
        raise ReachStudyError(f"dataset {dataset} has no bar opening at {anchor_open_ms}")
    sig = _signal_at(ds, idx, period)
    if sig is None:
        raise ReachStudyError(f"the bar opening at {anchor_open_ms} is not an eligible anchor")
    fwd = [b["bar"] for b in ds["bars"][idx + 1:idx + 1 + horizon_bars]]
    out = reach.measure_outcome(sig["close"], sig["atr"], direction, fwd, anchor_open_ms, ds["interval_ms"],
                                horizon_bars, pullback_atr, stop_atr, stop_omitted)
    return {"ok": True, "rule_version": reach.MEASUREMENT_VERSION, "dataset": dataset,
            "inputs_manifest_sha256": inputs["sha256"], "anchor_open_ms": anchor_open_ms, "anchor_close": sig["close"],
            "atr": sig["atr"], "direction": direction, "horizon_bars": horizon_bars, "pullback_atr": pullback_atr,
            "stop_atr": stop_atr, "outcome": out}


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description="Offline historical reach study for the momentum warning (suggest-only).")
    sub = ap.add_subparsers(dest="cmd", required=True)
    v = sub.add_parser("verify")
    v.add_argument("--manifest", required=True)
    r = sub.add_parser("run")
    r.add_argument("--manifest", required=True)
    r.add_argument("--protocol", required=True)
    r.add_argument("--out-dir", required=True)
    o = sub.add_parser("outcome")
    o.add_argument("--manifest", required=True)
    o.add_argument("--dataset", required=True)
    o.add_argument("--period", type=int, required=True)
    o.add_argument("--anchor-open-ms", type=int, required=True)
    o.add_argument("--direction", required=True)
    o.add_argument("--horizon-bars", type=int, required=True)
    o.add_argument("--pullback-atr", type=float, required=True)
    o.add_argument("--stop-atr", type=float)
    o.add_argument("--stop-omitted", default="")
    args = ap.parse_args(argv)
    try:
        if args.cmd == "outcome":
            out = measure_anchor(args.manifest, args.dataset, args.period, args.anchor_open_ms, args.direction,
                                 args.horizon_bars, args.pullback_atr, args.stop_atr, args.stop_omitted)
        elif args.cmd == "verify":
            inputs = load_inputs(args.manifest)
            out = {"ok": True, "inputs_manifest_sha256": inputs["sha256"],
                   "datasets": [{"key": k, "rows": len(d["bars"])} for k, d in sorted(inputs["datasets"].items())]}
        else:
            out = run(args.manifest, args.protocol, args.out_dir)
    except (ReachStudyError, OSError) as exc:
        print(json.dumps({"ok": False, "error": str(exc)}))
        return 1
    print(json.dumps(out, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
