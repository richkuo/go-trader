#!/usr/bin/env python3

import argparse
import base64
import copy
import gzip
import hashlib
import json
import math
import multiprocessing
import os
import shutil
import socket
import subprocess
import sys
import time
import zlib
from collections import OrderedDict
from collections.abc import MutableMapping

HERE = os.path.dirname(os.path.abspath(__file__))
BACKTEST = os.path.abspath(os.path.join(HERE, "..", ".."))
REPO = os.path.abspath(os.path.join(BACKTEST, ".."))
for _p in (os.path.join(REPO, "shared_tools"), BACKTEST, os.path.join(REPO, "shared_strategies", "close")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

DATA = os.path.join(HERE, "data")
ARMS_DIR = os.path.join(HERE, "arms")
PROTOCOL_PATH = os.path.join(HERE, "protocol.json")
STYLES_PATH = os.path.join(HERE, "styles.json")
LOCK_PATH = os.path.join(HERE, "protocol_lock.json")
INPUTS_PATH = os.path.join(HERE, "study_manifest.json")
ELIGIBILITY_PATH = os.path.join(HERE, "eligibility.json")
COVERAGE_PATH = os.path.join(HERE, "coverage_report.json")
ARM_VALIDATION_PATH = os.path.join(HERE, "arm_validation.json")
RUNS_PATH = os.path.join(HERE, "runs.json.gz")
RESULTS_PATH = os.path.join(HERE, "results.json")
VERDICT_PATH = os.path.join(HERE, "verdict.json")
SUGGEST_PATH = os.path.join(HERE, "suggested_config_diff.json")
RERUN_PATH = os.path.join(HERE, "rerun_check.json")
REPORT_PATH = os.path.join(HERE, "REPORT.md")
SOURCE_STUDY = os.path.join(BACKTEST, "candidates", "mean_reversion_exit_2018")
DEPLOYED_PATH = os.path.join(BACKTEST, "candidates", "breakout_2014", "deployed_breakout_sanitized.json")
CACHE_ENV = "GO_TRADER_OHLCV_CACHE_DB"
HOUR_MS = 3_600_000
DAY_MS = 86_400_000
TF_MS = {"5m": 300_000, "15m": 900_000, "30m": 1_800_000, "1h": HOUR_MS, "4h": 4 * HOUR_MS}
TEMPLATE_COIN, TEMPLATE_TF = "BTC", "1h"
LOCK_LEAD, LOCK_HORIZON, LOCK_CAP = 50, 600, 150
PROBE_START, PROBE_END = "2024-06-10", "2026-11-10"
PHASES = ("exits", "locked", "inversion", "windows")
CODE_FILES = (
    "backtest/candidates/exit_style_timeframe_2174/run_study.py",
    "backtest/backtester.py",
    "backtest/exit_policy_ab.py",
    "backtest/eval_windows.py",
    "backtest/offline_manifest.py",
    "backtest/regime_label_columns.py",
    "backtest/run_backtest.py",
    "backtest/tune_live.py",
    "backtest/registry_loader.py",
    "shared_strategies/open/registry.py",
    "shared_strategies/close/registry.py",
    "shared_strategies/close/trailing_tp_ratchet.py",
    "shared_strategies/close/tiered_tp_atr.py",
    "shared_strategies/close/zscore_target.py",
    "shared_strategies/close/time_stop.py",
    "shared_strategies/close/regime_atr.py",
    "shared_tools/regime.py",
    "shared_tools/atr.py",
    "shared_tools/funding_fetcher.py",
    "shared_tools/strategy_composition.py",
)


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def load_json(path: str):
    with open(path) as fh:
        return json.load(fh)


def dumps(obj) -> str:
    return json.dumps(obj, indent=2, sort_keys=True, default=str) + "\n"


def write_json(path: str, obj) -> None:
    tmp = path + f".{os.getpid()}.tmp"
    with open(tmp, "w") as fh:
        fh.write(dumps(obj))
    os.replace(tmp, path)


def write_gz_json(path: str, obj) -> None:
    tmp = path + f".{os.getpid()}.tmp"
    with open(tmp, "wb") as fh:
        with gzip.GzipFile(filename="", mode="wb", fileobj=fh, mtime=0) as gz:
            gz.write(json.dumps(obj, sort_keys=True, separators=(",", ":"), default=str).encode())
    os.replace(tmp, path)


def read_gz_json(path: str):
    with gzip.open(path, "rt") as fh:
        return json.load(fh)


def write_gz_csv(path: str, header: list, rows: list) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    body = (",".join(header) + "\n" + "".join(",".join(str(x) for x in r) + "\n" for r in rows)).encode()
    tmp = path + f".{os.getpid()}.tmp"
    with open(tmp, "wb") as fh:
        with gzip.GzipFile(filename="", mode="wb", fileobj=fh, mtime=0) as gz:
            gz.write(body)
    os.replace(tmp, path)


def rel(path: str) -> str:
    return os.path.relpath(path, REPO)


def now_utc() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def git_head() -> str:
    try:
        return subprocess.check_output(["git", "-C", REPO, "rev-parse", "HEAD"], text=True).strip()
    except (OSError, subprocess.CalledProcessError):
        return "unknown"


def to_ms(day: str) -> int:
    import pandas as pd
    return int(pd.Timestamp(day, tz="UTC").timestamp() * 1000)


def ms_str(ms: int) -> str:
    import pandas as pd
    return str(pd.Timestamp(int(ms), unit="ms"))


def protocol() -> dict:
    return load_json(PROTOCOL_PATH)


def styles() -> dict:
    return load_json(STYLES_PATH)["strategies"]


def code_sha256() -> dict:
    return {p: sha256_file(os.path.join(REPO, p)) for p in CODE_FILES}


NETWORK_CALLS = []


def refuse_network(*_a, **_k):
    NETWORK_CALLS.append(1)
    raise RuntimeError("exit_style_timeframe_2174 scoring: network access is blocked")


def block_network() -> None:
    socket.socket.connect = refuse_network
    socket.socket.connect_ex = refuse_network
    socket.create_connection = refuse_network
    socket.getaddrinfo = refuse_network
    import data_fetcher
    import funding_fetcher
    import offline_manifest
    data_fetcher.fetch_full_history = refuse_network
    data_fetcher.fetch_ohlcv = refuse_network
    data_fetcher.get_exchange = refuse_network
    data_fetcher.load_cached_data = refuse_network
    funding_fetcher._hl_adapter = refuse_network
    offline_manifest._post_info = refuse_network
    import run_backtest
    run_backtest.get_exchange = refuse_network


def isolate_process(work_dir: str) -> None:
    os.environ[CACHE_ENV] = os.path.join(work_dir, "never_used_cache.db")
    block_network()


def window_group(proto: dict, tf: str) -> str:
    for name, spec in proto["windows"].items():
        if isinstance(spec, dict) and tf in spec.get("intervals", []):
            return name
    raise SystemExit(f"no window group for {tf}")


def window_bounds(proto: dict, tf: str, wname: str) -> tuple:
    w = proto["windows"][window_group(proto, tf)][wname]
    return w["start"], w["end"]


def candle_path(coin: str, tf: str) -> str:
    return f"data/candles/{coin}_{tf}_candles.csv.gz"


def funding_path(coin: str) -> str:
    return f"data/funding/{coin}_funding.csv.gz"


def copied_target(name: str) -> str:
    base = os.path.basename(name)
    if "_funding" in base:
        return f"data/funding/{base}"
    if "_candles" in base:
        return f"data/candles/{base}"
    return f"data/venue/{base}"


def copy_inputs() -> None:
    proto = protocol()
    src_manifest = load_json(os.path.join(SOURCE_STUDY, "study_manifest.json"))["files"]
    manifest = load_json(INPUTS_PATH) if os.path.exists(INPUTS_PATH) else {"study": proto["study"], "files": {}}
    if any(m.get("kind") == "copied" for m in manifest["files"].values()):
        raise SystemExit("inputs are already copied; copy-inputs runs once")
    for name in proto["inputs"]["copy"]:
        meta = src_manifest.get(name)
        if not meta:
            raise SystemExit(f"{name} is not in the source study manifest")
        src = os.path.join(SOURCE_STUDY, name)
        dst_rel = copied_target(name)
        dst = os.path.join(HERE, dst_rel)
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        shutil.copyfile(src, dst)
        got = sha256_file(dst)
        if got != meta["sha256"]:
            raise SystemExit(f"copied {name} sha256 {got} != source manifest {meta['sha256']}")
        entry = {"kind": "copied", "source": rel(src), "sha256": got}
        if meta.get("source_metadata"):
            entry["source_metadata"] = meta["source_metadata"]
        manifest["files"][dst_rel] = entry
    manifest["copied_at_utc"] = now_utc()
    manifest["source_commit"] = git_head()
    manifest["pinned_end"] = proto["inputs"]["pinned_end"]
    manifest["files"] = dict(sorted(manifest["files"].items()))
    write_json(INPUTS_PATH, manifest)
    print(f"copied {len(proto['inputs']['copy'])} files byte for byte")


def fetch_candles(ex, symbol: str, tf: str, start_ms: int, end_ms: int) -> list:
    import ccxt
    step = TF_MS[tf]
    rows, cursor = {}, start_ms
    while cursor < end_ms:
        for attempt in range(8):
            try:
                batch = ex.fetch_ohlcv(symbol, tf, since=cursor, limit=1000)
                break
            except (ccxt.NetworkError, ccxt.RateLimitExceeded) as exc:
                print(f"{symbol} {tf} {cursor}: {str(exc)[:120]}; retry {attempt + 1}", flush=True)
                time.sleep(10 * (attempt + 1))
        else:
            raise SystemExit(f"{symbol} {tf} candles at {cursor} could not be fetched")
        if not batch:
            break
        for t, o, h, lo, c, v in batch:
            t = int(t)
            if start_ms <= t < end_ms and t + step <= end_ms:
                rows[t] = [t, repr(float(o)), repr(float(h)), repr(float(lo)), repr(float(c)), repr(float(v))]
        last = int(batch[-1][0])
        if last + step <= cursor:
            break
        cursor = last + step
        time.sleep(ex.rateLimit / 1000)
    return [rows[t] for t in sorted(rows)]


def acquire() -> None:
    proto = protocol()
    if os.environ.get("HYPERLIQUID_SECRET_KEY"):
        raise SystemExit("refusing to acquire research data with HYPERLIQUID_SECRET_KEY set")
    manifest = load_json(INPUTS_PATH)
    if any(m.get("kind") == "acquired" for m in manifest["files"].values()):
        raise SystemExit("candles are already acquired; acquisition runs once")
    import ccxt
    acq = proto["inputs"]["acquire"]
    ex = getattr(ccxt, acq["exchange"])({"enableRateLimit": True})
    markets = ex.load_markets()
    for spec in acq["sets"]:
        start_ms, end_ms = to_ms(spec["start"]), to_ms(spec["end"])
        for coin in spec["coins"]:
            symbol = f"{coin}/USDT"
            if symbol not in markets:
                raise SystemExit(f"{acq['exchange']} has no {symbol}")
            for tf in spec["intervals"]:
                rows = fetch_candles(ex, symbol, tf, start_ms, end_ms)
                if not rows:
                    raise SystemExit(f"{coin} {tf}: no candles")
                dst_rel = candle_path(coin, tf)
                path = os.path.join(HERE, dst_rel)
                write_gz_csv(path, ["timestamp", "open", "high", "low", "close", "volume"], rows)
                ts = [r[0] for r in rows]
                gaps = [[a, b, (b - a) // TF_MS[tf] - 1] for a, b in zip(ts, ts[1:]) if b - a != TF_MS[tf]]
                manifest["files"][dst_rel] = {
                    "kind": "acquired", "exchange": acq["exchange"], "symbol": symbol, "timeframe": tf,
                    "acquisition_start": spec["start"], "acquisition_end": spec["end"],
                    "rows": len(rows), "first_bar": ms_str(ts[0]), "last_bar": ms_str(ts[-1]),
                    "gaps": len(gaps), "missing_bars": int(sum(g[2] for g in gaps)), "sha256": sha256_file(path),
                }
                print(f"{coin} {tf}: {len(rows)} candles {ms_str(ts[0])} .. {ms_str(ts[-1])}, {len(gaps)} gaps",
                      flush=True)
    manifest["acquired_at_utc"] = now_utc()
    manifest["acquisition_note"] = acq["note"]
    manifest["files"] = dict(sorted(manifest["files"].items()))
    write_json(INPUTS_PATH, manifest)
    print("acquisition written")


def manifest_path(tf: str) -> str:
    return os.path.join(HERE, f"manifest_{tf}.json")


def build_manifest(proto: dict, tf: str) -> dict:
    inputs = load_json(INPUTS_PATH)["files"]
    spread_tf = "1h" if tf in ("1h", "4h") else "30m"
    src = load_json(os.path.join(SOURCE_STUDY, f"proxy_manifest_{spread_tf}.json"))
    spreads = {d["coin"]: d["half_spread_bps"] for d in src["datasets"]}
    sizes = {d["coin"]: d["size_decimals"] for d in src["datasets"]}
    datasets = []
    for coin in proto["coins"]:
        c, f = candle_path(coin, tf), funding_path(coin)
        if c not in inputs:
            continue
        datasets.append({"coin": coin, "symbol": f"{coin}/USDT", "size_decimals": sizes[coin],
                         "half_spread_bps": spreads[coin],
                         "candles": {"path": c, "sha256": inputs[c]["sha256"]},
                         "funding": {"path": f, "sha256": inputs[f]["sha256"]}})
    group = window_group(proto, tf)
    windows = {name: {"start": w["start"], "end": w["end"], "role": w["role"]}
               for name, w in sorted(proto["windows"][group].items()) if isinstance(w, dict)}
    return {
        "schema": "offline_candle_manifest/v1",
        "study": proto["study"],
        "venue": "hyperliquid",
        "provenance": {"kind": "proxy", "label": proto["manifests"]["provenance_label"]},
        "interval": tf,
        "warmup_bars": proto["manifests"]["warmup_bars"][tf],
        "windows": windows,
        "acquisition": {"source": "copied mean_reversion_exit_2018 files and the binanceus acquisition in "
                                  "study_manifest.json", "end": proto["inputs"]["pinned_end"],
                        "note": proto["manifests"]["half_spread_source"]},
        "costs": src["costs"],
        "venue_reference": {
            "meta": {"path": "data/venue/venue_meta.json", "sha256": inputs["data/venue/venue_meta.json"]["sha256"]},
            "l2_snapshot": {"path": "data/venue/venue_l2_snapshot.json",
                            "sha256": inputs["data/venue/venue_l2_snapshot.json"]["sha256"]},
            "documents": src["venue_reference"]["documents"],
        },
        "datasets": datasets,
    }


def build_manifests(check: bool) -> None:
    proto = protocol()
    for tf in proto["timeframes"]:
        want = dumps(build_manifest(proto, tf))
        path = manifest_path(tf)
        if check:
            if not os.path.exists(path) or open(path).read() != want:
                raise SystemExit(f"{os.path.basename(path)} differs from a fresh build")
        else:
            with open(path, "w") as fh:
                fh.write(want)
    print("manifests ok" if check else "manifests written")


def verify_inputs() -> dict:
    import offline_manifest as om
    manifest = load_json(INPUTS_PATH)
    for name, meta in sorted(manifest["files"].items()):
        path = os.path.join(HERE, name)
        if not os.path.exists(path):
            raise SystemExit(f"frozen input {name} is missing")
        if sha256_file(path) != meta["sha256"]:
            raise SystemExit(f"frozen input {name} sha256 differs from study_manifest.json")
    proto = protocol()
    return {tf: om.load_manifest(manifest_path(tf), verify=True) for tf in proto["timeframes"]}


def inputs_digest() -> dict:
    out = {"study_manifest.json": sha256_file(INPUTS_PATH)}
    for tf in protocol()["timeframes"]:
        out[os.path.basename(manifest_path(tf))] = sha256_file(manifest_path(tf))
    return out


def venue_absent_hours(coin: str) -> set:
    meta = load_json(INPUTS_PATH)["files"].get(funding_path(coin), {}).get("source_metadata") or {}
    return {int(h) for h, _obs in meta.get("venue_absent_hours") or []}


def unpriced_hours(om, dataset: dict, start_ms: int, end_ms: int, absent: set) -> list:
    funding = om.load_funding(dataset)
    hours = set() if funding is None else {int(t) // HOUR_MS * HOUR_MS for t in funding["timestamp"].tolist()}
    start = start_ms // HOUR_MS * HOUR_MS
    return [h for h in range(start, end_ms, HOUR_MS) if h not in hours and h not in absent]


def coverage() -> None:
    import numpy as np
    import offline_manifest as om
    proto = protocol()
    manifests = verify_inputs()
    block_network()
    rule = proto["coverage_rule"]
    rows = []
    for tf in proto["timeframes"]:
        m = manifests[tf]
        for coin in proto["coins"]:
            for wname in ("train", "judge"):
                row = {"coin": coin, "interval": tf, "window": wname}
                try:
                    ds = om.dataset_by_key(m, f"{coin} {tf}")
                    frame, win, cov = om.window_frame(m, ds, wname)
                except om.ManifestError as exc:
                    row.update({"status": "excluded", "reason": str(exc)})
                    rows.append(row)
                    continue
                inside = frame[(frame["timestamp"] >= win["start_ms"]) & (frame["timestamp"] < win["end_ms"])]
                flat = ((inside["open"] == inside["high"]) & (inside["high"] == inside["low"])
                        & (inside["low"] == inside["close"]) & (inside["volume"] <= 0))
                flat_frac = float(flat.mean()) if len(inside) else 1.0
                missing = unpriced_hours(om, ds, win["start_ms"], win["end_ms"], venue_absent_hours(coin))
                why = []
                if cov["warmup_missing_bars"]:
                    why.append(f"{cov['warmup_missing_bars']} missing warm-up bars")
                if cov["missing_bars"] > rule["max_missing_bar_fraction"] * cov["expected_bars"]:
                    why.append(f"{cov['missing_bars']} missing candles of {cov['expected_bars']}")
                if missing:
                    why.append(f"{len(missing)} unpriced funding hours, first {ms_str(missing[0])}")
                if flat_frac > rule["max_flat_zero_volume_fraction"]:
                    why.append(f"{flat_frac:.1%} flat zero-volume candles")
                row.update({"start": win["start"], "end": win["end"], "candles": cov,
                            "flat_zero_volume_fraction": round(flat_frac, 6),
                            "unpriced_funding_hours": len(missing), "warmup_first_bar": str(frame.index[0]),
                            "status": "excluded" if why else "included",
                            "reason": "; ".join(why) if why else "complete warm-up, candles and funding"})
                rows.append(row)
    out = {"study": proto["study"], "protocol_sha256": sha256_file(PROTOCOL_PATH), "inputs": inputs_digest(),
           "network_calls": len(NETWORK_CALLS), "rows": rows}
    write_json(COVERAGE_PATH, out)
    for r in rows:
        print(f"{r['coin']:<4} {r['interval']:<3} {r['window']:<5} {r['status']:<8} {r['reason']}")


def included(cov: dict, coin: str, tf: str, wname: str) -> bool:
    return any(r["coin"] == coin and r["interval"] == tf and r["window"] == wname and r["status"] == "included"
               for r in cov["rows"])


def probe_eligibility() -> None:
    import offline_manifest as om
    import run_backtest as rb
    from lead_lag_history import LEADER_INPUT_STRATEGIES
    from registry_loader import load_registry
    from closed_bar import bind_fixed_interval_params
    proto = protocol()
    st = styles()
    manifests = verify_inputs()
    block_network()
    canonical = load_registry("futures")._registry.STRATEGIES
    reg = load_registry("futures")
    input_sets = {
        "FUNDING_COLUMN_STRATEGIES": rb.FUNDING_COLUMN_STRATEGIES,
        "OBSERVATION_INPUT_STRATEGIES": rb.OBSERVATION_INPUT_STRATEGIES,
        "TRADE_FLOW_INPUT_STRATEGIES": rb.TRADE_FLOW_INPUT_STRATEGIES,
        "HTF_CANDLE_INPUT_STRATEGIES": rb.HTF_CANDLE_INPUT_STRATEGIES,
        "MACRO_EVENT_INPUT_STRATEGIES": rb.MACRO_EVENT_INPUT_STRATEGIES,
        "VOLUME_PROFILE_INPUT_STRATEGIES": rb.VOLUME_PROFILE_INPUT_STRATEGIES,
        "PREMIUM_INPUT_STRATEGIES": rb.PREMIUM_INPUT_STRATEGIES,
        "BOOK_INPUT_STRATEGIES": rb.BOOK_INPUT_STRATEGIES,
        "LEADER_INPUT_STRATEGIES": LEADER_INPUT_STRATEGIES,
    }
    missing = sorted(set(canonical) - set(st))
    extra = sorted(set(st) - set(canonical))
    if missing or extra:
        raise SystemExit(f"styles.json does not match the registry: missing {missing}, extra {extra}")
    m = manifests[TEMPLATE_TF]
    ds = om.dataset_by_key(m, f"{TEMPLATE_COIN} {TEMPLATE_TF}")
    candles = om.load_candles(ds)
    lo, hi = to_ms(PROBE_START), to_ms(PROBE_END)
    first = int((candles["timestamp"] < lo).sum()) - proto["manifests"]["warmup_bars"][TEMPLATE_TF]
    last = int((candles["timestamp"] < hi).sum())
    probe = candles.iloc[first:last].copy()
    from closed_bar import TIMESTAMP_KIND_OPEN, declare_frame_cadence
    declare_frame_cadence(probe, TEMPLATE_TF, TIMESTAMP_KIND_OPEN)
    rows = {}
    for name in sorted(canonical):
        entry = canonical[name]
        style = st[name]["style"]
        why = []
        if "futures" not in entry["platforms"]:
            why.append(f"not in the futures registry (platforms {list(entry['platforms'])}); no Hyperliquid perps support")
        if entry.get("quote"):
            why.append("quote capability: no scalar entry signal")
        for label, names in sorted(input_sets.items()):
            if name in names:
                why.append(f"entry input beyond OHLCV candles ({label})")
        if style == "other" and not st[name].get("exit_families"):
            why.append("other style with no declared exit family")
        row = {"style": style, "edge_status": entry.get("edge_status"), "short_entries": entry["short_entries"],
               "production_refused": entry.get("production_refused", False),
               "exit_families": (st[name].get("exit_families") if style == "other" else [style])}
        if not why:
            try:
                strat = reg.STRATEGY_REGISTRY[name]
                params = bind_fixed_interval_params(strat["default_params"], None, TEMPLATE_TF)
                t0 = time.time()
                sig = reg.apply_strategy(name, probe.copy(), params if params is not None else strat["default_params"])
                secs = time.time() - t0
                window = sig[sig["timestamp"] >= lo]
                longs = int((window["signal"] > 0).sum())
                shorts = int((window["signal"] < 0).sum())
                row.update({"probe_long_signals": longs, "probe_short_signals": shorts,
                            "probe_ms_per_bar": round(secs * 1000.0 / max(1, len(probe)), 3)})
                if longs == 0 and shorts > 0:
                    why.append(f"short-only entries on the probe frame ({shorts} short, 0 long signals); the deployed "
                               "direction long shape never opens a position")
                elif longs == 0:
                    why.append("no entry signal on the probe frame")
            except Exception as exc:
                why.append(f"open function failed on the probe frame: {type(exc).__name__}: {str(exc)[:200]}")
        row["eligible"] = not why
        row["exclusion"] = "; ".join(why) if why else None
        rows[name] = row
        print(f"{name:<36} {style:<15} {'eligible' if not why else 'EXCLUDED: ' + '; '.join(why)}", flush=True)
    write_json(ELIGIBILITY_PATH, {"study": proto["study"], "styles_sha256": sha256_file(STYLES_PATH),
                                  "probe": {"dataset": f"{TEMPLATE_COIN} {TEMPLATE_TF}", "start": PROBE_START,
                                            "end": PROBE_END},
                                  "registered": len(rows), "eligible": sum(1 for r in rows.values() if r["eligible"]),
                                  "strategies": rows})


def eligible_strategies() -> dict:
    return {n: r for n, r in sorted(load_json(ELIGIBILITY_PATH)["strategies"].items()) if r["eligible"]}


def families_of(row: dict) -> list:
    return list(row["exit_families"])


def default_ratchet_ladder(label: str) -> list:
    from trailing_tp_ratchet import DEFAULT_RATCHET_TIERS_BY_GROUP, ratchet_close_default_group
    return [dict(t) for t in DEFAULT_RATCHET_TIERS_BY_GROUP[ratchet_close_default_group(label)]]


def trend_ladder(label: str, drop_first: bool) -> list:
    out = []
    for t in default_ratchet_ladder(label):
        out.append({"atr_multiple": round(t["atr_multiple"] * 1.5, 6), "close_fraction": t["close_fraction"],
                    "trailing_mult_after": t["trailing_mult_after"]})
    return out[1:] if drop_first else out


def trail_block(proto: dict, mult: float) -> dict:
    return {"trend_regime": {label: {"atr_multiple": mult} for label in proto["labels"]}}


def arm_body(proto: dict, arm: str) -> dict:
    spec = proto["arms"][arm]
    if arm in ("trend_wide", "trend_wide_no_t1"):
        tiers = {label: trend_ladder(label, arm == "trend_wide_no_t1") for label in proto["labels"]}
        return {"close_strategy": {"name": "trailing_tp_ratchet_regime", "params": {"tp_tiers": tiers}},
                "trailing_stop_atr_mult_regime": trail_block(proto, spec["stop"]["trailing_stop_atr_mult_regime"])}
    body = {"close_strategy": copy.deepcopy(spec["close_strategy"])}
    if "trailing_stop_atr_mult_regime" in spec["stop"]:
        body["trailing_stop_atr_mult_regime"] = trail_block(proto, spec["stop"]["trailing_stop_atr_mult_regime"])
    else:
        body.update(copy.deepcopy(spec["stop"]))
    return body


def regime_section(proto: dict, extra: dict = None) -> dict:
    r = proto["regime"]
    windows = {r["control_window"]["name"]: {"classifier": r["classifier"], "period": r["control_window"]["period"],
                                             "thresholds": copy.deepcopy(r["thresholds"])}}
    for name, period in sorted((extra or {}).items()):
        windows[name] = {"classifier": r["classifier"], "period": period, "thresholds": copy.deepcopy(r["thresholds"])}
    return {"enabled": True, "windows": windows}


def config_arm_names(proto: dict) -> list:
    names = list(proto["arms"]) + list(proto["inversion"]["arms"])
    for tf in proto["regime_windows"]["timeframes"]:
        names += [f"window_bars_{tf}", f"window_time_{tf}"]
    return names


def strategy_entry(name: str, body: dict) -> dict:
    dep = load_json(DEPLOYED_PATH)["strategies"][0]
    sc = {
        "id": name, "type": "perps", "platform": "hyperliquid", "script": dep["script"],
        "args": [name, TEMPLATE_COIN, TEMPLATE_TF, "--mode=paper"], "open_strategy": {"name": name},
        "capital": 1000, "initial_capital": 1000, "leverage": 1, "interval_seconds": 300,
        "circuit_breaker": False, "max_drawdown_pct": dep["max_drawdown_pct"], "direction": "long",
        "trailing_stop_min_move_pct": dep["trailing_stop_min_move_pct"],
        "regime_gate_window": "composite_medium", "regime_directional_window": "composite_medium",
        "regime_atr_window": "composite_medium",
    }
    sc.update(copy.deepcopy(body))
    if "trailing_stop_atr_mult_regime" not in sc:
        sc.pop("trailing_stop_min_move_pct")
    if name in protocol()["closed_bar_required"]["strategies"]:
        sc["closed_bar_decisions"] = True
    return dict(sorted(sc.items()))


def policy_block(proto: dict, invert_labels: list) -> dict:
    inv = proto["inversion"]
    return {"trend_regime": {label: {"direction": d, "invert_signal": label in invert_labels}
                             for label, d in sorted(inv["mapping"].items())}}


def inversion_strategies(proto: dict, elig: dict) -> list:
    return [n for n in elig if n not in proto["closed_bar_required"]["strategies"]]


def build_arm_config(proto: dict, arm: str, elig: dict) -> dict:
    dep = load_json(DEPLOYED_PATH)
    top = {"config_version": 20, "atr_method": dep["atr_method"],
           "default_stop_loss_atr_mult": dep["default_stop_loss_atr_mult"]}
    strategies = []
    if arm in proto["arms"]:
        fam = proto["arms"][arm]["family"]
        regime = regime_section(proto)
        for name, row in elig.items():
            if fam != "common" and fam not in families_of(row):
                continue
            strategies.append(strategy_entry(name, arm_body(proto, arm)))
    elif arm in proto["inversion"]["arms"]:
        regime = regime_section(proto)
        for name in inversion_strategies(proto, elig):
            sc = strategy_entry(name, arm_body(proto, "control"))
            sc["regime_directional_policy"] = policy_block(proto, proto["inversion"]["arms"][arm]["invert_labels"])
            strategies.append(dict(sorted(sc.items())))
    else:
        kind, tf = arm.rsplit("_", 1)
        period = proto["regime_windows"]["scaled_period"][tf]
        regime = regime_section(proto, {"composite_time": period})
        for name in elig:
            sc = strategy_entry(name, arm_body(proto, "control"))
            if kind == "window_time":
                for key in proto["regime"]["selectors"]:
                    sc[key] = "composite_time"
            strategies.append(dict(sorted(sc.items())))
    return {**top, "regime": regime, "strategies": strategies}


def arm_path(arm: str) -> str:
    return os.path.join(ARMS_DIR, f"{arm}.json")


def build_arms(check: bool) -> None:
    proto = protocol()
    elig = eligible_strategies()
    for arm in config_arm_names(proto):
        want = dumps(build_arm_config(proto, arm, elig))
        path = arm_path(arm)
        if check:
            if not os.path.exists(path) or open(path).read() != want:
                raise SystemExit(f"{rel(path)} differs from a fresh build")
        else:
            os.makedirs(ARMS_DIR, exist_ok=True)
            with open(path, "w") as fh:
                fh.write(want)
    print("arms ok" if check else "arms written")


def arms_sha256(proto: dict) -> dict:
    return {arm: sha256_file(arm_path(arm)) for arm in config_arm_names(proto)}


def is_approximate(proto: dict, arm: str) -> bool:
    return bool(proto["arms"].get(arm, {}).get("approximate"))


def arm_candidate(proto: dict, arm: str, name: str, path: str = None) -> dict:
    import eval_windows as ew
    from run_backtest import load_strategy_config
    from tune_live import build_candidate
    mode = "approximate" if is_approximate(proto, arm) else None
    res = load_strategy_config(path or arm_path(arm), name, inject_user_defaults=True, comparison_mode=mode)
    open_ref = res["open_strategy"]
    cand = build_candidate(open_ref["name"], open_ref.get("params") or {}, res)
    cand["atr_method"] = res["atr_method"]
    if mode:
        cand["comparison_mode"] = mode
    if arm in proto["inversion"]["arms"]:
        cand["regime_directional_policy"] = copy.deepcopy(res["regime_directional_policy"])
    ew.validate_candidate(copy.deepcopy(cand))
    return cand


def stop_owner(cand: dict) -> str:
    from backtester import build_stop_capability_context
    from run_backtest import stop_kwargs_from_json
    kw = stop_kwargs_from_json(cand["stop_context"]) if cand.get("stop_context") else {}
    fields = {k: v for k, v in kw.items() if k not in ("stop_platform", "strategy_type", "capability_context",
                                                        "perps_sizing", "liquidation_model", "venue_margin")}
    ctx = build_stop_capability_context(platform=kw.get("stop_platform") or "hyperliquid",
                                        strategy_type=kw.get("strategy_type") or "perps",
                                        close_refs=cand.get("close_strategies"), fields=fields,
                                        regime_windows_spec=cand.get("regime_windows_spec"),
                                        capability_context=kw.get("capability_context"))
    owner = ctx.resolved_stop_owner
    return owner["name"] if owner else None


def resolve_ratchet_table(proto: dict, params: dict) -> dict:
    from trailing_tp_ratchet import resolve_tiers_for_regime
    out = {}
    for label in proto["labels"]:
        tiers, errs = resolve_tiers_for_regime(params, label, regime_table=True)
        out[label] = {"tiers": [list(t) for t in tiers], "errors": errs}
    return out


def resolve_trailing_table(proto: dict, raw: dict) -> dict:
    from regime_atr import SURFACE_TRAILING, parse_regime_atr_block, resolve_regime_atr
    block, errs = parse_regime_atr_block(raw, "trailing_stop_atr_mult_regime", SURFACE_TRAILING,
                                         tuple(proto["labels"]))
    return {"errors": errs, "values": {label: resolve_regime_atr(block, label) for label in proto["labels"]}}


def cand_without_close(cand: dict) -> dict:
    return {k: v for k, v in cand.items() if k not in ("close_strategies", "comparison_mode")}


def strip_selector(cand: dict) -> dict:
    out = {k: copy.deepcopy(v) for k, v in cand.items() if k not in ("regime_label_windows", "regime_vocabularies")}
    ev = (((out.get("stop_context") or {}).get("capability_context") or {}).get("input_evidence") or {})
    if "atr_regime_window" in ev:
        ev["atr_regime_window"] = dict(ev["atr_regime_window"], value="<selector>")
    return out


def validate_arms(go_binary: str) -> None:
    proto = protocol()
    build_arms(check=True)
    elig = eligible_strategies()
    out = {"protocol_sha256": sha256_file(PROTOCOL_PATH), "arms_sha256": arms_sha256(proto), "arms": {},
           "checks": {}, "go_inspect": {}, "measured_at_utc": now_utc(), "source_commit": git_head()}
    failures = []
    want_owner = {"control": "trailing_atr_regime", "trend_wide": "trailing_atr_regime",
                  "trend_wide_no_t1": "trailing_atr_regime", "mr_target": "fixed_atr", "mr_zscore": "fixed_atr",
                  "mr_time": "fixed_atr"}
    ref_ratchet = resolve_ratchet_table(proto, {"use_defaults": True})
    cands = {}
    for arm in config_arm_names(proto):
        cfg = load_json(arm_path(arm))
        names = [s["id"] for s in cfg["strategies"]]
        owners, closes, labels_plan = set(), set(), set()
        for name in names:
            cand = arm_candidate(proto, arm, name)
            cands[(arm, name)] = cand
            owners.add(str(stop_owner(cand)))
            closes.add(json.dumps(cand.get("close_strategies"), sort_keys=True))
            plan = cand.get("regime_label_windows") or {}
            labels_plan.add(json.dumps({"windows": plan.get("windows"), "limit": plan.get("limit")}, sort_keys=True))
        sc = cfg["strategies"][0]
        row = {"strategies": len(names), "stop_owners": sorted(owners), "close_strategies": sorted(closes),
               "label_plans": sorted(labels_plan), "approximate": is_approximate(proto, arm),
               "close_strategy": sc["close_strategy"]}
        base_arm = arm if arm in proto["arms"] else "control"
        row["expected_stop_owner"] = want_owner[base_arm]
        ok = row["stop_owners"] == [want_owner[base_arm]] and len(closes) == 1
        if sc["close_strategy"]["name"] == "trailing_tp_ratchet_regime":
            table = resolve_ratchet_table(proto, sc["close_strategy"]["params"])
            trail = resolve_trailing_table(proto, sc["trailing_stop_atr_mult_regime"])
            row["ratchet_table"] = table
            row["trailing_table"] = trail
            no_err = all(not table[l]["errors"] and table[l]["tiers"] for l in proto["labels"])
            want_trail = proto["arms"][base_arm]["stop"]["trailing_stop_atr_mult_regime"]
            trail_ok = not trail["errors"] and all(v == want_trail for v in trail["values"].values())
            if base_arm == "control":
                tiers_ok = table == ref_ratchet
            else:
                tiers_ok = all(
                    table[l]["tiers"] == [[t["atr_multiple"], t["close_fraction"], t["trailing_mult_after"]]
                                          for t in trend_ladder(l, base_arm == "trend_wide_no_t1")]
                    for l in proto["labels"])
            row["checks"] = {"every_label_has_tiers": no_err, "trail_values_ok": trail_ok, "tiers_as_defined": tiers_ok}
            ok = ok and no_err and trail_ok and tiers_ok
        if arm in proto["inversion"]["arms"]:
            pol = cands[(arm, names[0])].get("regime_directional_policy") or {}
            want = policy_block(proto, proto["inversion"]["arms"][arm]["invert_labels"])["trend_regime"]
            row["policy_ok"] = pol.get("trend_regime") == want
            ok = ok and row["policy_ok"]
        row["ok"] = ok
        if not ok:
            failures.append(f"arm {arm}")
        out["arms"][arm] = row
    for fam in ("mean_reversion", "trend"):
        lk = proto["families"][fam]["entry_locked"]
        same = True
        for (arm, name), cand in cands.items():
            if arm not in lk["candidates"]:
                continue
            base = cands[(lk["base"], name)]
            same = same and cand_without_close(cand) == cand_without_close(base)
        out["checks"][f"{fam}_entry_locked_arms_share_stop_block"] = same
        if not same:
            failures.append(f"{fam} entry-locked arms differ outside the close")
    same = all(cand_without_close(cands[("policy_plain", n)]) | {"regime_directional_policy": None}
               == cand_without_close(cands[("policy_invert", n)]) | {"regime_directional_policy": None}
               for n in inversion_strategies(proto, elig))
    out["checks"]["inversion_arms_differ_only_in_policy_invert"] = same
    if not same:
        failures.append("inversion arms differ outside the policy")
    for tf in proto["regime_windows"]["timeframes"]:
        a, b = f"window_bars_{tf}", f"window_time_{tf}"
        ok = True
        for n in elig:
            ca, cb = cands[(a, n)], cands[(b, n)]
            pa, pb = ca["regime_label_windows"], cb["regime_label_windows"]
            ok = ok and pa["limit"] == pb["limit"] and pa["windows_spec"] == pb["windows_spec"]
            ok = ok and set(pa["windows"].values()) == {"composite_medium"} and set(pb["windows"].values()) == {
                "composite_time"}
            ok = ok and strip_selector(ca) == strip_selector(cb)
        out["checks"][f"window_arms_{tf}_differ_only_in_selectors"] = ok
        if not ok:
            failures.append(f"window arms {tf}")
    portable = True
    tmpdir = os.path.join(HERE, ".portability_tmp")
    os.makedirs(tmpdir, exist_ok=True)
    try:
        for arm in ("control", "mr_target", "trend_wide", "policy_invert"):
            cfg = load_json(arm_path(arm))
            for coin, tf in (("ETH", "30m"), ("SOL", "4h"), ("HYPE", "5m")):
                c2 = copy.deepcopy(cfg)
                for s in c2["strategies"]:
                    s["args"] = [s["args"][0], coin, tf, "--mode=paper"]
                p = os.path.join(tmpdir, f"{arm}_{coin}_{tf}.json")
                write_json(p, c2)
                for name in list(elig)[:: max(1, len(elig) // 6)]:
                    if (arm, name) not in cands:
                        continue
                    portable = portable and arm_candidate(proto, arm, name, p) == cands[(arm, name)]
    finally:
        shutil.rmtree(tmpdir, ignore_errors=True)
    out["checks"]["candidate_independent_of_coin_and_timeframe"] = portable
    if not portable:
        failures.append("candidate depends on the template coin or timeframe")
    if go_binary:
        for arm in config_arm_names(proto):
            path = arm_path(arm)
            proc = subprocess.run([go_binary, "inspect", "--config", path, "--json", "--all"], capture_output=True,
                                  text=True, cwd=REPO, env={**os.environ, "HYPERLIQUID_SECRET_KEY": ""})
            rec = {"exit_code": proc.returncode, "stderr_tail": proc.stderr[-600:] if proc.returncode else ""}
            ok = proc.returncode == 0
            if ok:
                printed = json.loads(proc.stdout)
                cfg = load_json(path)
                want = {s["id"]: s for s in cfg["strategies"]}
                got = {s["id"]: s for s in printed}
                same_ids = sorted(want) == sorted(got)
                close_same = same_ids and all(
                    json.loads(json.dumps(got[i]["close_strategy"])) == want[i]["close_strategy"] for i in want)
                rec.update({"strategies": len(got), "ids_match": same_ids, "close_strategy_preserved": close_same,
                            "go_stop_display_sources": sorted({str((got[i].get("stop_loss") or {}).get("source"))
                                                               for i in got})})
                if "trailing_stop_atr_mult_regime" in cfg["strategies"][0]:
                    mult = cfg["strategies"][0]["trailing_stop_atr_mult_regime"]["trend_regime"]
                    want_detail = sorted(f"trailing_stop_atr_mult_regime: {v['atr_multiple']:g}×ATR"
                                         for v in mult.values())
                    rec["trailing_regime_preserved"] = all(
                        sorted(x.split(" (from")[0] for x in (got[i]["stop_loss"].get("detail") or [])) == want_detail
                        for i in want)
                    ok = ok and rec["trailing_regime_preserved"]
                ok = ok and same_ids and close_same
            rec["ok"] = ok
            out["go_inspect"][arm] = rec
            if not ok:
                failures.append(f"go inspect {arm}")
    out["failures"] = failures
    out["ok"] = not failures and bool(go_binary)
    write_json(ARM_VALIDATION_PATH, out)
    for f in failures:
        print("FAIL", f)
    print(f"wrote {rel(ARM_VALIDATION_PATH)}: {'ok' if out['ok'] else 'NOT ok'}")
    if failures:
        raise SystemExit(1)


def locked_files() -> dict:
    out = {"protocol.json": sha256_file(PROTOCOL_PATH), "styles.json": sha256_file(STYLES_PATH),
           "eligibility.json": sha256_file(ELIGIBILITY_PATH), "coverage_report.json": sha256_file(COVERAGE_PATH),
           "arm_validation.json": sha256_file(ARM_VALIDATION_PATH)}
    out.update(inputs_digest())
    return out


def lock() -> None:
    proto = protocol()
    if not load_json(ARM_VALIDATION_PATH).get("ok"):
        raise SystemExit("arm validation is not ok; refusing to lock")
    build_arms(check=True)
    build_manifests(check=True)
    write_json(LOCK_PATH, {"study": proto["study"], "locked_at_utc": now_utc(), "source_commit": git_head(),
                           "protocol_sha256": sha256_file(PROTOCOL_PATH), "files": locked_files(),
                           "arms_sha256": arms_sha256(proto), "code_sha256": code_sha256()})
    print(f"wrote {rel(LOCK_PATH)}")


def require_lock() -> dict:
    held = load_json(LOCK_PATH)
    proto = protocol()
    bad = []
    if held["files"] != locked_files():
        bad.append("locked files")
    if held["arms_sha256"] != arms_sha256(proto):
        bad.append("arms")
    if held["code_sha256"] != code_sha256():
        diff = sorted(k for k, v in code_sha256().items() if held["code_sha256"].get(k) != v)
        bad.append(f"code {diff}")
    if bad:
        raise SystemExit(f"protocol lock mismatch: {bad}")
    return held


class DiskLabelCache(MutableMapping):
    def __init__(self, root: str):
        self.root = root
        self.memo = {}
        os.makedirs(root, exist_ok=True)

    def _path(self, key: str) -> str:
        return os.path.join(self.root, key[:2], key + ".json.gz")

    def __contains__(self, key) -> bool:
        return key in self.memo or os.path.exists(self._path(key))

    def __getitem__(self, key):
        if key not in self.memo:
            try:
                with gzip.open(self._path(key), "rt") as fh:
                    self.memo[key] = json.load(fh)
            except FileNotFoundError:
                raise KeyError(key) from None
        return self.memo[key]

    def __setitem__(self, key, value) -> None:
        path = self._path(key)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        tmp = f"{path}.{os.getpid()}.tmp"
        with gzip.open(tmp, "wt") as fh:
            json.dump(value, fh)
        os.replace(tmp, path)
        self.memo[key] = value

    def __delitem__(self, key) -> None:
        self.memo.pop(key, None)
        os.remove(self._path(key))

    def __iter__(self):
        for sub in sorted(os.listdir(self.root)):
            for name in sorted(os.listdir(os.path.join(self.root, sub))):
                if name.endswith(".json.gz"):
                    yield name[:-8]

    def __len__(self) -> int:
        return sum(1 for _ in self)

    def trim(self) -> None:
        self.memo.clear()


def labeller_digest() -> str:
    paths = ("backtest/regime_label_columns.py", "shared_tools/regime.py", "shared_tools/atr.py",
             "shared_strategies/open/adx_trend.py", "shared_strategies/open/indicators_core.py")
    return sha256_bytes(json.dumps({p: sha256_file(os.path.join(REPO, p)) for p in paths}, sort_keys=True).encode())


def study_backtester_class():
    from backtester import Backtester

    class StudyBacktester(Backtester):
        def _calculate_metrics(self, equity_df, trades, df, timeframe="1d"):
            self.study_equity = equity_df["equity"].copy()
            self.study_trades = list(trades)
            return super()._calculate_metrics(equity_df, trades, df, timeframe)

    return StudyBacktester


class FrameCtx:
    pass


def funding_missing_column(frame, missing_hours: list):
    import numpy as np
    if not missing_hours:
        return np.zeros(len(frame), dtype=int)
    opens = frame["timestamp"].to_numpy()
    idx = np.searchsorted(opens, np.asarray(missing_hours, dtype=np.int64), side="right")
    out = np.zeros(len(frame), dtype=int)
    for i in idx:
        if 0 < i < len(frame):
            out[i] += 1
    return out


def prepare_frame(reg, name: str, cands: list, manifest: dict, coin: str, tf: str, wname: str, labels) -> FrameCtx:
    import offline_manifest as om
    from atr import ensure_atr_indicator, normalize_atr_method
    from closed_bar import bind_fixed_interval_params
    from regime_label_columns import attach_regime_label_columns
    strat = reg.STRATEGY_REGISTRY[name]
    params = bind_fixed_interval_params(strat["default_params"], cands[0].get("params"), tf)
    if strat.get("param_validator") is not None:
        reg.validate_params(name, params, strat["default_params"])
    strat_params = params if params is not None else strat["default_params"]
    dataset = om.dataset_by_key(manifest, f"{coin} {tf}")
    df, win, cov = om.window_frame(manifest, dataset, wname)
    df, fcov = om.attach_funding_cost(df, dataset, win)
    missing = unpriced_hours(om, dataset, int(df["timestamp"].iloc[0]), win["end_ms"], venue_absent_hours(coin))
    df["funding_missing_hours"] = funding_missing_column(df, missing)
    sig = reg.apply_strategy(name, df, strat_params)
    for col in ("funding_accrual", "funding_missing_hours"):
        sig[col] = df[col].reindex(sig.index).fillna(0).to_numpy()
    sig = ensure_atr_indicator(sig, method=normalize_atr_method(cands[0].get("atr_method") or "simple"))
    plans, cols = {}, {}
    for cand in cands:
        plan = cand["regime_label_windows"]
        key = json.dumps(plan, sort_keys=True, default=str)
        if key not in plans:
            sig, c = attach_regime_label_columns(sig, plan, label_cache=labels)
            plans[key] = plan
            cols[key] = c
    ctx = FrameCtx()
    ctx.name, ctx.coin, ctx.tf, ctx.wname = name, coin, tf, wname
    ctx.manifest, ctx.dataset, ctx.window, ctx.candle_cov, ctx.funding_cov = manifest, dataset, win, cov, fcov
    ctx.strat_params = strat_params
    ctx.plans, ctx.cols = plans, cols
    ctx.indicator = sig
    ctx.sig = om.slice_window(sig, win)
    ctx.pos = {ts: i for i, ts in enumerate(ctx.sig.index)}
    ctx.window_unpriced_hours = len([h for h in missing if win["start_ms"] <= h < win["end_ms"]])
    return ctx


def bt_kwargs(cand: dict, ctx: FrameCtx, capital: float) -> dict:
    import eval_windows as ew
    import offline_manifest as om
    from regime_label_columns import feature_label_kwargs
    plan = cand["regime_label_windows"]
    key = json.dumps(plan, sort_keys=True, default=str)
    if key not in ctx.cols:
        raise ValueError("arm label plan was not prepared on the frame")
    spec = om.execution_spec(ctx.manifest, ctx.dataset, 1.0)
    kw = dict(
        initial_capital=capital, platform=ew.FEE_PLATFORM,
        open_strategy={"name": cand["name"], "params": dict(ctx.strat_params or {})},
        close_strategies=cand.get("close_strategies"),
        direction=cand.get("direction") or "long", invert_signal=False,
        stop_loss_atr_mult=cand.get("stop_loss_atr_mult"),
        trailing_stop_atr_mult=cand.get("trailing_stop_atr_mult"),
        profile_allocation=None, regime_enabled=True,
        regime_period=int(cand.get("regime_period") or 14),
        regime_adx_threshold=float(cand.get("regime_adx_threshold") or 20.0),
        allowed_regimes=cand.get("allowed_regimes"),
        regime_windows_spec=cand.get("regime_windows_spec") or plan.get("windows_spec"),
        regime_gate_on_failure=cand.get("regime_gate_on_failure") or "open",
        regime_label_columns=ctx.cols[key], commission_pct=None, intrabar_resolution="ohlc_walk",
        comparison_mode=cand.get("comparison_mode"), atr_method=cand.get("atr_method") or "simple",
        execution_spec=spec,
    )
    if cand.get("regime_directional_policy"):
        kw["regime_directional_policy"] = cand["regime_directional_policy"]
        kw["regime_directional_certified"] = True
    for k, value in (ew.candidate_stop_kwargs(cand) or {}).items():
        if k in ("stop_loss_atr_mult", "trailing_stop_atr_mult"):
            if value != kw[k]:
                raise ValueError(f"stop_kwargs.{k}={value!r} disagrees with {kw[k]!r}")
            continue
        kw[k] = value
    kw.update(feature_label_kwargs(plan))
    return kw


def run_engine(cand: dict, ctx: FrameCtx, capital: float, frame=None):
    cls = study_backtester_class()
    bt = cls(**bt_kwargs(cand, ctx, capital))
    sig = ctx.sig if frame is None else frame
    results = bt.run(sig, strategy_name=cand["name"], symbol=ctx.coin, timeframe=ctx.tf,
                     params=ctx.strat_params, save=False, indicator_frame=ctx.indicator)
    return results, bt.study_trades


def positions_raw(trades: list) -> list:
    groups = OrderedDict()
    for t in trades:
        groups.setdefault((str(t.entry_date), t.side), []).append(t)
    out = []
    for (entry, side), legs in groups.items():
        notional = sum(float(t.shares) * float(t.entry_price) for t in legs)
        pnl = sum(float(t.pnl) for t in legs)
        funding = sum(float(getattr(t, "funding_pnl", 0.0) or 0.0) for t in legs)
        fees = sum(float(t.entry_fee) + float(t.exit_fee) for t in legs)
        out.append({"entry": entry, "side": side, "exit": str(legs[-1].exit_date), "legs": len(legs),
                    "notional_usd": notional, "pnl_usd": pnl, "funding_usd": funding, "fees_usd": fees,
                    "net_usd": pnl + funding,
                    "net_pct": (pnl + funding) / notional * 100.0 if notional > 0 else None,
                    "exit_reason": str(legs[-1].exit_reason), "exit_reasons": [str(t.exit_reason) for t in legs],
                    "bars_held": max(int(t.bars_held) for t in legs)})
    return out


def reason_class(reason: str) -> str:
    r = str(reason or "")
    head = r.split(":")[0]
    if head in ("trailing_tp_ratchet_regime", "trailing_tp_ratchet"):
        return "ratchet_tier"
    if head in ("tiered_tp_atr", "tiered_tp_atr_regime"):
        return "take_profit_tier"
    return head or "unknown"


def pack_ints(values) -> str:
    import numpy as np
    arr = np.asarray(list(values), dtype=np.int64)
    return base64.b64encode(zlib.compress(arr.astype("<i8").tobytes(), 9)).decode()


def unpack_ints(packed: str) -> list:
    import numpy as np
    return np.frombuffer(zlib.decompress(base64.b64decode(packed)), dtype="<i8").tolist()


def _count(xs) -> dict:
    out = {}
    for x in xs:
        out[x] = out.get(x, 0) + 1
    return dict(sorted(out.items()))


def run_record(results: dict, trades: list, capital: float, ctx: FrameCtx, extra_rows=None) -> dict:
    pos = positions_raw(trades)
    pnl = sum(float(t.pnl) for t in trades)
    funding = sum(float(getattr(t, "funding_pnl", 0.0) or 0.0) for t in trades)
    fees = sum(float(t.entry_fee) + float(t.exit_fee) for t in trades)
    final = capital + pnl + funding
    execution = results.get("execution") or {}
    nets = [p["net_pct"] for p in pos if p["net_pct"] is not None]
    bars = sorted(p["bars_held"] for p in pos)
    rec = {
        "positions": len(pos), "close_records": len(trades),
        "long_positions": sum(1 for p in pos if p["side"] == "long"),
        "short_positions": sum(1 for p in pos if p["side"] == "short"),
        "wins": sum(1 for x in nets if x > 0), "sum_net_pct": float(sum(nets)),
        "net_pnl_usd": final - capital, "fees_usd": fees, "funding_usd": funding,
        "return_pct": (final - capital) / capital * 100.0,
        "median_bars_held": (bars[len(bars) // 2] if len(bars) % 2 else
                             (bars[len(bars) // 2 - 1] + bars[len(bars) // 2]) / 2.0) if bars else None,
        "exit_classes": _count(reason_class(p["exit_reason"]) for p in pos),
        "exit_class_losses": _count(reason_class(p["exit_reason"]) for p in pos
                                    if p["net_pct"] is not None and p["net_pct"] <= 0),
        "partial_legs": sum(p["legs"] - 1 for p in pos),
        "funding_unpriced_held_hours": int(results.get("funding_unpriced_held_hours") or 0),
        "rejected_entries": execution.get("rejected_entry_count", 0),
        "skipped_partial_closes": execution.get("skipped_partial_close_count", 0),
        "engine_final_capital": results.get("final_capital"),
        "reconciled": abs(float(results.get("final_capital") or 0.0) - final) <= 0.006,
        "pos_net_pct_e4": pack_ints(int(round(x * 10_000)) for x in nets),
        "pos_bars": pack_ints(p["bars_held"] for p in pos if p["net_pct"] is not None),
        "trades_digest": sha256_bytes(json.dumps(
            [[str(t.entry_date), str(t.exit_date), t.side, repr(float(t.shares)), repr(float(t.pnl)),
              str(t.exit_reason)] for t in trades]).encode()),
    }
    if extra_rows is not None:
        rec["position_rows"] = extra_rows(pos)
    return rec


def replay(cand: dict, ctx: FrameCtx, capital: float, sig_pos: int, side: str) -> dict:
    n = len(ctx.sig)
    lo = max(0, sig_pos - LOCK_LEAD)
    hi = min(n, sig_pos + LOCK_HORIZON + 1)
    fill_ts = str(ctx.sig.index[sig_pos + 1]) if sig_pos + 1 < n else None
    extended = False
    while True:
        one = ctx.sig.iloc[lo:hi].copy()
        col = one.columns.get_loc("signal")
        one.iloc[:, col] = 0
        one.iloc[sig_pos - lo, col] = -1 if side == "short" else 1
        results, trades = run_engine(cand, ctx, capital, frame=one)
        pos = positions_raw(trades)
        if pos and pos[-1]["exit_reason"] == "end_of_data" and hi < n:
            hi, extended = n, True
            continue
        break
    if len(pos) != 1 or pos[0]["entry"] != fill_ts or pos[0]["side"] != side or pos[0]["net_pct"] is None:
        return {"matched": False, "why": f"{len(pos)} positions"}
    p = pos[0]
    return {"matched": True, "net_pct": p["net_pct"], "bars_held": p["bars_held"], "legs": p["legs"],
            "exit_class": reason_class(p["exit_reason"]), "extended": extended,
            "censored": p["exit_reason"] == "end_of_data",
            "unpriced": int(results.get("funding_unpriced_held_hours") or 0)}


_W = {}


def worker_init(work_dir: str) -> None:
    isolate_process(work_dir)
    from registry_loader import load_registry
    _W["proto"] = protocol()
    _W["reg"] = load_registry("futures")
    _W["labels"] = DiskLabelCache(os.path.join(work_dir, "labels", labeller_digest()))
    _W["manifests"] = verify_inputs()
    _W["cands"] = {}


def worker_cand(arm: str, name: str) -> dict:
    key = (arm, name)
    if key not in _W["cands"]:
        _W["cands"][key] = arm_candidate(_W["proto"], arm, name)
    return _W["cands"][key]


def unit_id(u: dict) -> str:
    return "_".join([u["phase"], u["strategy"], u["coin"], u["interval"], u["window"]])


def unit_ctx(u: dict) -> FrameCtx:
    cands = [worker_cand(a, u["strategy"]) for a in u["arms"]]
    return prepare_frame(_W["reg"], u["strategy"], cands, _W["manifests"][u["interval"]], u["coin"], u["interval"],
                         u["window"], _W["labels"])


def free_runs(u: dict, ctx: FrameCtx, extra_rows=None) -> dict:
    capital = _W["proto"]["capital_usd"]
    runs = {}
    for arm in u["arms"]:
        results, trades = run_engine(worker_cand(arm, u["strategy"]), ctx, capital)
        runs[arm] = run_record(results, trades, capital, ctx, extra_rows)
    return runs


def locked_unit(u: dict, ctx: FrameCtx) -> dict:
    import pandas as pd
    capital = _W["proto"]["capital_usd"]
    out = {}
    for fam, lk in sorted(u["locked"].items()):
        base = worker_cand(lk["base"], u["strategy"])
        results, trades = run_engine(base, ctx, capital)
        pos = [p for p in positions_raw(trades) if p["net_pct"] is not None]
        idx = list(range(len(pos)))
        if len(idx) > LOCK_CAP:
            idx = sorted({round(i * (len(pos) - 1) / (LOCK_CAP - 1)) for i in range(LOCK_CAP)})
        rows = []
        for i in idx:
            p = pos[i]
            fill = ctx.pos.get(pd.Timestamp(p["entry"]))
            row = {"entry": p["entry"], "side": p["side"], "base_net_pct": p["net_pct"],
                   "base_bars": p["bars_held"], "base_exit_class": reason_class(p["exit_reason"]), "arms": {}}
            if fill is None or fill < 1:
                row["skip"] = "no signal bar inside the window"
                rows.append(row)
                continue
            row["identity"] = replay(base, ctx, capital, fill - 1, p["side"])
            for arm in lk["candidates"]:
                row["arms"][arm] = replay(worker_cand(arm, u["strategy"]), ctx, capital, fill - 1, p["side"])
            rows.append(row)
        out[fam] = {"base": lk["base"], "base_positions": len(pos), "sampled": len(idx), "rows": rows,
                    "base_unpriced": int(results.get("funding_unpriced_held_hours") or 0)}
    return out


def side_rows_factory(ctx: FrameCtx, cand: dict):
    import pandas as pd
    from regime_label_columns import column_name
    dcol = column_name(cand["regime_label_windows"]["windows"]["directional"])

    def rows(pos):
        out = []
        for p in pos:
            fill = ctx.pos.get(pd.Timestamp(p["entry"]))
            if fill is None or fill < 1:
                out.append([None, None, p["side"], p["net_pct"]])
                continue
            sig_bar = ctx.sig.iloc[fill - 1]
            out.append([int(sig_bar["signal"]), str(sig_bar.get(dcol) or ""), p["side"], p["net_pct"]])
        return out
    return rows


def label_diff(ctx: FrameCtx, arms: list, name: str) -> dict:
    from regime_label_columns import column_name
    a = worker_cand(arms[0], name)["regime_label_windows"]["windows"]["atr"]
    b = worker_cand(arms[1], name)["regime_label_windows"]["windows"]["atr"]
    ca, cb = ctx.sig[column_name(a)], ctx.sig[column_name(b)]
    both = (ca != "") & (cb != "")
    return {"bars": int(len(ca)), "both_labelled": int(both.sum()),
            "differ": int(((ca != cb) & both).sum()),
            "labels_bars": _count(ca[both].tolist()), "labels_time": _count(cb[both].tolist())}


def unit_task(task) -> dict:
    u, path, fp = task
    t0 = time.time()
    out = {"unit": u}
    try:
        ctx = unit_ctx(u)
        out["range"] = {"scored_first_bar": str(ctx.sig.index[0]), "scored_last_bar": str(ctx.sig.index[-1]),
                        "scored_bars": int(len(ctx.sig)), "window_unpriced_hours": ctx.window_unpriced_hours}
        if u["phase"] in ("exits", "windows"):
            out["runs"] = free_runs(u, ctx)
            if u["phase"] == "windows" and u["coin_label_diff"]:
                out["label_diff"] = label_diff(ctx, u["arms"], u["strategy"])
        elif u["phase"] == "inversion":
            out["runs"] = {}
            capital = _W["proto"]["capital_usd"]
            for arm in u["arms"]:
                cand = worker_cand(arm, u["strategy"])
                results, trades = run_engine(cand, ctx, capital)
                out["runs"][arm] = run_record(results, trades, capital, ctx, side_rows_factory(ctx, cand))
        else:
            out["locked"] = locked_unit(u, ctx)
    except Exception as exc:
        out["error"] = f"{type(exc).__name__}: {str(exc)[:400]}"
    out["fingerprint"] = fp
    out["seconds"] = round(time.time() - t0, 1)
    out["finished_utc"] = now_utc()
    _W["labels"].trim()
    os.makedirs(os.path.dirname(path), exist_ok=True)
    write_gz_json(path, out)
    return {"unit": unit_id(u), "seconds": out["seconds"], "error": out.get("error")}


def label_task(u: dict) -> dict:
    t0 = time.time()
    try:
        unit_ctx(u)
        err = None
    except Exception as exc:
        err = f"{type(exc).__name__}: {str(exc)[:200]}"
    _W["labels"].trim()
    return {"unit": unit_id(u), "seconds": round(time.time() - t0, 1), "error": err}


def phase_units(proto: dict, phase: str) -> list:
    elig = eligible_strategies()
    cov = load_json(COVERAGE_PATH)
    units = []
    for name, row in elig.items():
        fams = families_of(row)
        if phase == "exits":
            arms = []
            for fam in fams:
                for a in proto["families"][fam]["full_run"]:
                    if a not in arms:
                        arms.append(a)
            cells = [(tf, w) for tf in proto["timeframes"] for w in ("train", "judge")]
        elif phase == "locked":
            arms = []
            locked = {}
            for fam in fams:
                lk = proto["families"][fam]["entry_locked"]
                locked[fam] = lk
                for a in [lk["base"]] + lk["candidates"]:
                    if a not in arms:
                        arms.append(a)
            cells = [(tf, "judge") for tf in proto["primary_timeframes"]]
        elif phase == "inversion":
            if name not in inversion_strategies(proto, elig):
                continue
            arms = list(proto["inversion"]["arms"])
            cells = [(tf, proto["inversion"]["window"]) for tf in proto["inversion"]["timeframes"]]
        else:
            arms = None
            cells = [(tf, proto["regime_windows"]["window"]) for tf in proto["regime_windows"]["timeframes"]]
        for tf, w in cells:
            for coin in proto["coins"]:
                if not included(cov, coin, tf, w):
                    continue
                u = {"phase": phase, "strategy": name, "coin": coin, "interval": tf, "window": w,
                     "style": row["style"],
                     "arms": arms if arms is not None else [f"window_bars_{tf}", f"window_time_{tf}"]}
                if phase == "locked":
                    u["locked"] = locked
                if phase == "windows":
                    u["coin_label_diff"] = name == sorted(elig)[0]
                units.append(u)
    return units


def unit_fingerprint(u: dict, held: dict) -> str:
    return sha256_bytes(json.dumps({"unit": u, "files": held["files"], "code": held["code_sha256"],
                                    "arms": {a: held["arms_sha256"][a] for a in u["arms"]}},
                                   sort_keys=True).encode())


def unit_weight(u: dict) -> float:
    proto = protocol()
    s, e = window_bounds(proto, u["interval"], u["window"])
    bars = (to_ms(e) - to_ms(s)) / TF_MS[u["interval"]]
    return bars * len(u["arms"]) * (8 if u["phase"] == "locked" else 1)


def run_units(units: list, phase: str, work_dir: str, workers: int, held: dict) -> dict:
    ckdir = os.path.join(work_dir, "ckpt", phase)
    tasks, todo = [], []
    for u in sorted(units, key=unit_weight, reverse=True):
        fp = unit_fingerprint(u, held)
        path = os.path.join(ckdir, unit_id(u) + ".json.gz")
        tasks.append((u, path, fp))
        fresh = False
        if os.path.exists(path):
            try:
                fresh = read_gz_json(path).get("fingerprint") == fp
            except (OSError, ValueError):
                fresh = False
        if not fresh:
            todo.append((u, path, fp))
    label_units = OrderedDict()
    for u, _p, _f in todo:
        plan_key = json.dumps(u["arms"]) if u["phase"] == "windows" else "composite_medium"
        label_units.setdefault((u["coin"], u["interval"], u["window"], plan_key), u)
    print(f"[{phase}] {len(tasks)} units, {len(todo)} to score, {len(label_units)} label frames, {workers} workers",
          flush=True)
    started = time.time()
    if todo:
        ctx = multiprocessing.get_context("spawn")
        with ctx.Pool(processes=max(1, min(workers, len(todo))), initializer=worker_init,
                      initargs=(work_dir,)) as pool:
            lus = sorted(label_units.values(), key=unit_weight, reverse=True)
            for i, res in enumerate(pool.imap_unordered(label_task, lus), 1):
                print(f"[{phase}] labels {i}/{len(lus)} {res['unit']} {res['seconds']}s"
                      f"{' ERROR ' + res['error'] if res['error'] else ''} (elapsed {round(time.time() - started)}s)",
                      flush=True)
            for i, res in enumerate(pool.imap_unordered(unit_task, todo), 1):
                if i % 25 == 0 or res["error"] or i == len(todo):
                    print(f"[{phase}] {i}/{len(todo)} {res['unit']} {res['seconds']}s"
                          f"{' ERROR ' + res['error'] if res['error'] else ''} "
                          f"(elapsed {round(time.time() - started)}s)", flush=True)
    out = {}
    for u, path, fp in tasks:
        rec = read_gz_json(path)
        if rec.get("fingerprint") != fp:
            raise SystemExit(f"unit {unit_id(u)} has no fresh checkpoint")
        out[unit_id(u)] = rec
    return out


def score_cmd(phase: str, work_dir: str, workers: int) -> None:
    held = require_lock()
    proto = protocol()
    units = phase_units(proto, phase)
    run_units(units, phase, work_dir, workers, held)
    print(f"[{phase}] done")


def load_phase(work_dir: str, phase: str) -> dict:
    held = require_lock()
    proto = protocol()
    out = {}
    for u in phase_units(proto, phase):
        path = os.path.join(work_dir, "ckpt", phase, unit_id(u) + ".json.gz")
        rec = read_gz_json(path)
        if rec.get("fingerprint") != unit_fingerprint(u, held):
            raise SystemExit(f"{unit_id(u)}: stale or missing checkpoint")
        out[unit_id(u)] = rec
    return out


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description="exit_style_timeframe_2174 study driver (suggest-only)")
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("copy-inputs")
    sub.add_parser("acquire")
    b = sub.add_parser("build-manifests")
    b.add_argument("--check", action="store_true")
    sub.add_parser("verify-inputs")
    sub.add_parser("coverage")
    sub.add_parser("eligibility")
    b = sub.add_parser("build-arms")
    b.add_argument("--check", action="store_true")
    v = sub.add_parser("validate-arms")
    v.add_argument("--go-binary", required=True)
    sub.add_parser("lock")
    sub.add_parser("verify-lock")
    s = sub.add_parser("score")
    s.add_argument("--phase", choices=PHASES, required=True)
    s.add_argument("--work-dir", required=True)
    s.add_argument("--workers", type=int, default=4)
    a = sub.add_parser("aggregate")
    a.add_argument("--work-dir", required=True)
    sub.add_parser("render")
    r = sub.add_parser("rerun-check")
    r.add_argument("--work-dir", required=True)
    r.add_argument("--workers", type=int, default=4)
    args = ap.parse_args(argv)
    if args.cmd == "copy-inputs":
        copy_inputs()
    elif args.cmd == "acquire":
        acquire()
    elif args.cmd == "build-manifests":
        build_manifests(args.check)
    elif args.cmd == "verify-inputs":
        verify_inputs()
        print("inputs ok")
    elif args.cmd == "coverage":
        coverage()
    elif args.cmd == "eligibility":
        probe_eligibility()
    elif args.cmd == "build-arms":
        build_arms(args.check)
    elif args.cmd == "validate-arms":
        validate_arms(args.go_binary)
    elif args.cmd == "lock":
        lock()
    elif args.cmd == "verify-lock":
        require_lock()
        print("lock ok")
    elif args.cmd == "score":
        score_cmd(args.phase, args.work_dir, args.workers)
    elif args.cmd == "aggregate":
        from study_aggregate import aggregate_cmd
        aggregate_cmd(args.work_dir)
    elif args.cmd == "render":
        from study_render import render_cmd
        render_cmd()
    elif args.cmd == "rerun-check":
        from study_aggregate import rerun_check_cmd
        rerun_check_cmd(args.work_dir, args.workers)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
