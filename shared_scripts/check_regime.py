#!/usr/bin/env python3

from __future__ import annotations

import argparse
import importlib.util
import json
import math
import os
import sys
import time
from datetime import datetime, timezone

_REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
sys.path.insert(0, os.path.join(_REPO_ROOT, "shared_tools"))

import egress_policy
from closed_bar import (
    RULE_HYPERLIQUID_NATIVE,
    RULE_OPENING_TIME,
    ClosedBarHold,
    interval_ms_for,
    opening_time_timings,
    require_yahoo_newest_closed,
    sealed_frame_timings,
    select_closed,
)
from market_payload import (
    MarketPayloadError,
    market_decision_cutoff_ms,
    market_frame_rows,
    market_frame_rows_with_timing,
)
from regime import (
    CLASSIFIER_ADX,
    CLASSIFIER_COMPOSITE,
    _DEFAULT_COMPOSITE_THRESHOLDS,
    compute_multi_regime,
    latest_regime,
    latest_regime_composite,
    parse_regime_windows_spec_json,
)


ROBINHOOD_ASSET_CLASSES = ("crypto", "stock")

CLOSED_HISTORY_VERSION = 1
OPENING_TIME_SOURCES = ("binanceus", "okx")


def _now_ms() -> int:
    return int(time.time() * 1000)


def _acquisition(source: str, cutoff_ms: int = 0, gap: str = "") -> dict:
    return {"source": source, "cutoff_ms": int(cutoff_ms or 0), "rows": None, "timings": None,
            "rule": "", "yahoo": False, "gap": gap}


def _opening_time_acquisition(source: str, cutoff_ms: int, rows) -> dict:
    acq = _acquisition(source, cutoff_ms)
    if source not in OPENING_TIME_SOURCES and source != "robinhood":
        acq["gap"] = f"the {source} candle source has no closed-bar timing rule"
        return acq
    acq["rows"] = [list(r) for r in rows or []]
    acq["timings"] = opening_time_timings(acq["rows"])
    acq["rule"] = RULE_OPENING_TIME
    return acq


def _hyperliquid_acquisition(rows, timing: dict, timeframe: str) -> dict:
    if not isinstance(timing, dict):
        return _acquisition("hyperliquid", 0, "the cached Hyperliquid candles carry no bar timing")
    acq = _acquisition("hyperliquid", int(timing.get("cutoff_ms") or 0))
    try:
        sidecar = {"rule": RULE_HYPERLIQUID_NATIVE, "interval_ms": interval_ms_for(timeframe),
                   "bars": timing.get("bars")}
        acq["timings"] = sealed_frame_timings(rows, sidecar, timeframe)
    except ClosedBarHold as e:
        acq["gap"] = e.reason
        return acq
    acq["rows"] = [list(r) for r in rows]
    acq["rule"] = RULE_HYPERLIQUID_NATIVE
    return acq


def _rows_from_frame(df) -> list:
    out = []
    for ts, o, h, low, c, v in zip(df["timestamp"].tolist(), df["open"].tolist(), df["high"].tolist(),
                                   df["low"].tolist(), df["close"].tolist(), df["volume"].tolist()):
        out.append([int(ts), float(o), float(h), float(low), float(c), float(v)])
    return out


def _emit_error(args, message: str) -> None:
    doc = {
        "platform": getattr(args, "platform", ""),
        "symbol": getattr(args, "symbol", ""),
        "timeframe": getattr(args, "timeframe", ""),
        "regime": None,
        "error": message,
        "timestamp": datetime.now(timezone.utc).isoformat(),
    }
    if getattr(args, "asset_class", ""):
        doc["asset_class"] = args.asset_class
    print(json.dumps(doc))
    sys.exit(1)


def _asset_class_error(args) -> str:
    platform = args.platform.strip().lower()
    if platform == "robinhood":
        if args.asset_class not in ROBINHOOD_ASSET_CLASSES:
            return (f"--asset-class must be one of {', '.join(ROBINHOOD_ASSET_CLASSES)} for platform robinhood, "
                    f"got {args.asset_class!r}")
        return ""
    if args.asset_class:
        return f"--asset-class is only for platform robinhood, not {args.platform!r}"
    return ""


def _robinhood_symbol_error(args) -> str:
    sys.path.insert(0, os.path.join(_REPO_ROOT, "platforms", "robinhood"))
    from adapter import UnsupportedRobinhoodSymbol, robinhood_yahoo_ticker

    try:
        robinhood_yahoo_ticker(args.asset_class, args.symbol)
    except UnsupportedRobinhoodSymbol as e:
        return str(e)
    return ""


def _load_adapter(platform: str, asset_class: str = ""):
    adapter_path = os.path.join(_REPO_ROOT, "platforms", platform, "adapter.py")
    if not os.path.exists(adapter_path):
        raise ImportError(f"No adapter found for platform '{platform}' at {adapter_path}")
    platform_dir = os.path.dirname(adapter_path)
    if platform_dir not in sys.path:
        sys.path.insert(0, platform_dir)
    spec = importlib.util.spec_from_file_location(f"{platform}_adapter", adapter_path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    kwargs = {"asset_class": asset_class} if platform == "robinhood" else {}
    for name in dir(module):
        if name.endswith("ExchangeAdapter"):
            return getattr(module, name)(**kwargs)
    raise AttributeError(f"No ExchangeAdapter class found in {adapter_path}")


def _make_dataframe(candles):
    import pandas as pd

    df = pd.DataFrame(candles, columns=["timestamp", "open", "high", "low", "close", "volume"])
    df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms", utc=True)
    df = df.set_index("datetime")
    df.sort_index(inplace=True)
    return df


def _fetch_dataframe(args):
    platform = args.platform.strip().lower()
    if platform == "binanceus":
        from data_fetcher import fetch_ohlcv

        cutoff_ms = _now_ms()
        df = fetch_ohlcv(symbol=args.symbol, timeframe=args.timeframe,
                         limit=args.ohlcv_limit, store=False)
        if df is None or len(df) == 0:
            return df, _acquisition("binanceus", cutoff_ms, "no candles")
        return df, _opening_time_acquisition("binanceus", cutoff_ms, _rows_from_frame(df))

    if platform == "robinhood":
        cutoff_ms = _now_ms()
        rows = _load_adapter(platform, args.asset_class).get_ohlcv(
            args.symbol, interval=args.timeframe, limit=args.ohlcv_limit)
        df = _make_dataframe(rows) if rows else None
        return df, _robinhood_acquisition(args, cutoff_ms, df)

    rows = None
    adapter_err = None
    source = platform
    timing = None
    timed = False
    cutoff_ms = _now_ms()
    try:
        adapter = _load_adapter(platform)
        timed_fn = getattr(adapter, "get_ohlcv_with_timing", None) if platform == "hyperliquid" else None
        ohlcv_fn = getattr(adapter, "get_ohlcv", None)
        if timed_fn is not None:
            rows, timing = timed_fn(args.symbol, interval=args.timeframe, limit=args.ohlcv_limit)
            timed = True
        elif ohlcv_fn is not None:
            rows = ohlcv_fn(args.symbol, interval=args.timeframe, limit=args.ohlcv_limit)
        elif not args.allow_spot_fallback:
            raise AttributeError(f"adapter for '{platform}' has no get_ohlcv")
    except Exception as e:
        if not args.allow_spot_fallback:
            raise
        adapter_err = e
        rows = None

    if not rows and args.allow_spot_fallback:
        if adapter_err is not None:
            print(f"adapter.get_ohlcv failed: {adapter_err}", file=sys.stderr)
        import ccxt

        exchange = egress_policy.pin_ccxt(ccxt.binanceus({"enableRateLimit": True}))
        source = "binanceus"
        timed = False
        cutoff_ms = _now_ms()
        rows = exchange.fetch_ohlcv(f"{args.symbol}/USDT", args.timeframe, limit=args.ohlcv_limit)

    if not rows:
        return None, _acquisition(source, cutoff_ms, "no candles")
    df = _make_dataframe(rows)
    if timed:
        return df, _hyperliquid_acquisition(rows, timing, args.timeframe)
    return df, _opening_time_acquisition(source, cutoff_ms, _rows_from_frame(df))


def _robinhood_acquisition(args, cutoff_ms: int, df) -> dict:
    if df is None or len(df) == 0:
        return _acquisition("robinhood", cutoff_ms, "no candles")
    if args.asset_class != "crypto":
        return _acquisition("robinhood", cutoff_ms,
                            "Robinhood stock bars follow exchange sessions and have no closed-bar timing rule")
    from adapter import ROBINHOOD_CLOSED_BAR_REFUSED

    refused = ROBINHOOD_CLOSED_BAR_REFUSED.get(args.timeframe)
    if refused:
        return _acquisition("robinhood", cutoff_ms, f"Robinhood {args.timeframe} bars have no closed-bar rule: {refused}")
    acq = _opening_time_acquisition("robinhood", cutoff_ms, _rows_from_frame(df))
    acq["yahoo"] = True
    return acq


def _market_dataframe(args, payload=None):
    if payload is None:
        payload = json.loads(sys.stdin.read())
    if not isinstance(payload, dict):
        raise ValueError("market stdin payload must be a JSON object")
    market = payload.get("market")
    rows = market_frame_rows(market, args.symbol, args.timeframe, limit=args.ohlcv_limit)
    return _make_dataframe(rows), _sealed_acquisition(args, market)


def _sealed_acquisition(args, market) -> dict:
    source = args.platform.strip().lower()
    try:
        cutoff_ms = market_decision_cutoff_ms(market, MarketPayloadError)
        rows, timing = market_frame_rows_with_timing(market, args.symbol, args.timeframe, MarketPayloadError,
                                                     limit=args.ohlcv_limit)
    except (MarketPayloadError, TypeError, ValueError) as e:
        return _acquisition(source, 0, f"the sealed market frame is unreadable for history: {e}")
    acq = _acquisition(source, cutoff_ms)
    try:
        acq["timings"] = sealed_frame_timings(rows, timing, args.timeframe)
    except ClosedBarHold as e:
        acq["gap"] = e.reason
        return acq
    acq["rows"] = rows
    acq["rule"] = RULE_HYPERLIQUID_NATIVE
    return acq


def _finite_number(value) -> bool:
    return not isinstance(value, bool) and isinstance(value, (int, float)) and math.isfinite(float(value))


def _history_window(name: str, snap: dict) -> dict:
    score = snap.get("score")
    if score is not None and not _finite_number(score):
        raise ClosedBarHold(f"window {name} carries a non-finite score")
    metrics = {}
    for key, value in sorted((snap.get("metrics") or {}).items()):
        if not _finite_number(value):
            raise ClosedBarHold(f"window {name} metric {key} is not a finite number")
        metrics[str(key)] = float(value)
    return {
        "ready": bool(snap.get("ready")),
        "bars": int(snap.get("bars") or 0),
        "need": int(snap.get("need") or 0),
        "regime": str(snap.get("regime") or ""),
        "score": None if score is None else float(score),
        "metrics": metrics,
    }


def closed_history(df, acq: dict, timeframe: str, windows_spec: dict) -> dict:
    doc = {
        "version": CLOSED_HISTORY_VERSION,
        "source": acq.get("source") or "",
        "cutoff_ms": int(acq.get("cutoff_ms") or 0),
        "last_open_ms": 0,
        "last_bar_ms": 0,
        "closed": None,
        "gap": "",
    }
    try:
        if acq.get("gap"):
            raise ClosedBarHold(acq["gap"])
        rows, timings = acq.get("rows"), acq.get("timings")
        if not rows or timings is None or len(rows) != len(timings):
            raise ClosedBarHold("no timed candle rows were acquired")
        frame_ts = [int(x) for x in df["timestamp"].tolist()]
        if frame_ts != [int(r[0]) for r in rows]:
            raise ClosedBarHold("the timed candle rows do not match the evaluated frame")
        doc["last_open_ms"] = int(timings[-1].open_ms)
        doc["last_bar_ms"] = int(rows[-1][0])
        sel = select_closed(rows, timings, timeframe=timeframe, cutoff_ms=doc["cutoff_ms"],
                            rule=acq.get("rule") or "", min_rows=1)
        if acq.get("yahoo"):
            require_yahoo_newest_closed(sel, timeframe, doc["cutoff_ms"], doc["cutoff_ms"])
        snaps = compute_multi_regime(_make_dataframe(sel.rows), windows_spec)
        windows = {name: _history_window(name, snaps[name]) for name in sorted(snaps)}
        doc["closed"] = {
            "rule": sel.rule,
            "interval_ms": int(sel.interval_ms),
            "cutoff_ms": int(sel.cutoff_ms),
            "bar_open_ms": int(sel.bar_open_ms),
            "boundary_ms": int(sel.boundary_ms),
            "forming_rows_dropped": int(sel.forming_rows_dropped),
            "rows": len(sel.rows),
            "windows": windows,
        }
    except ClosedBarHold as e:
        doc["closed"] = None
        doc["gap"] = e.reason
    except Exception as e:
        doc["closed"] = None
        doc["gap"] = f"the closed-bar history failed: {e}"
    return doc


def _window_adx_threshold(spec: dict) -> float:
    if spec.get("classifier") == CLASSIFIER_COMPOSITE:
        th = spec.get("thresholds") or {}
        return float(th.get("adx") or _DEFAULT_COMPOSITE_THRESHOLDS["adx"])
    return float(spec.get("adx_threshold") or 20.0)


def compute_regime_bundle(df, windows_spec: dict) -> dict:
    snapshots = compute_multi_regime(df, windows_spec)
    views: dict[str, dict[str, str]] = {}
    for name in sorted(windows_spec.keys()):
        spec = windows_spec[name]
        period = int(spec["period"])
        snap = snapshots.get(name) or {}
        adx3 = latest_regime(df, period=period, adx_threshold=_window_adx_threshold(spec))
        composite7 = latest_regime_composite(df, period, spec.get("thresholds"))
        views[name] = {"adx3": adx3, "composite7": composite7}
    return {"regime": snapshots, "views": views}


def main() -> None:
    parser = argparse.ArgumentParser(description="Compute one regime bundle (#879)")
    parser.add_argument("--platform", required=True,
                        help="data source: binanceus | hyperliquid | okx | topstep | robinhood | <options platform>")
    parser.add_argument("--symbol", required=True)
    parser.add_argument("--timeframe", required=True)
    parser.add_argument("--regime-windows-spec-json", required=True,
                        help="resolved window specs from Go regimeWindowsSpecJSON")
    parser.add_argument("--ohlcv-limit", type=int, default=200)
    parser.add_argument("--min-bars", type=int, default=30,
                        help="accepted for compatibility; each classifier reports its own readiness")
    parser.add_argument("--allow-spot-fallback", action="store_true", default=False,
                        help="options platforms: fall back to BinanceUS <symbol>/USDT when the adapter has no OHLCV")
    parser.add_argument("--market-stdin", action="store_true", default=False,
                        help="#1524: read a sealed market payload from stdin instead of fetching candles")
    parser.add_argument("--asset-class", default="",
                        help="#1909: robinhood only and required there: crypto (spot coin) or stock (options underlying)")
    parser.add_argument("--closed-history", action="store_true", default=False,
                        help="#2212: also emit the verified closed-bar history observation; the standard payload is unchanged")
    parser.add_argument("--probe-only", action="store_true", default=False)
    args = parser.parse_args()
    class_error = _asset_class_error(args)
    if class_error:
        _emit_error(args, class_error)
    if args.probe_only:
        sys.exit(0)
    if args.platform.strip().lower() == "robinhood":
        symbol_error = _robinhood_symbol_error(args)
        if symbol_error:
            _emit_error(args, symbol_error)

    try:
        windows_spec = parse_regime_windows_spec_json(args.regime_windows_spec_json)
        if not windows_spec:
            _emit_error(args, "empty --regime-windows-spec-json")

        if args.market_stdin:
            df, acq = _market_dataframe(args)
        else:
            df, acq = _fetch_dataframe(args)
        if df is None or len(df) == 0:
            got = 0 if df is None else len(df)
            _emit_error(args, f"Insufficient data: {got} candles (need 1)")

        bundle = compute_regime_bundle(df, windows_spec)

        bar_time = ""
        try:
            idx_last = df.index[-1]
            bar_time = idx_last.isoformat() if hasattr(idx_last, "isoformat") else str(idx_last)
        except Exception:
            bar_time = ""

        doc = {
            "platform": args.platform,
            "symbol": args.symbol,
            "timeframe": args.timeframe,
            "bar_time": bar_time,
            "regime": bundle["regime"],
            "views": bundle["views"],
            "timestamp": datetime.now(timezone.utc).isoformat(),
        }
        if args.asset_class:
            doc["asset_class"] = args.asset_class
        if args.closed_history:
            doc["closed_history"] = closed_history(df, acq, args.timeframe, windows_spec)
        print(json.dumps(doc))
    except SystemExit:
        raise
    except Exception as e:
        import traceback

        traceback.print_exc(file=sys.stderr)
        _emit_error(args, str(e))


if __name__ == "__main__":
    main()
