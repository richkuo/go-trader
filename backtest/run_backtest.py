#!/usr/bin/env python3

import contextlib
import sys
import os
import time
import argparse
import json
from copy import deepcopy
from typing import List, Optional

import numpy as np
import pandas as pd

sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..', 'shared_tools'))

from atr import ensure_atr_indicator, normalize_atr_method
from closed_bar import bind_fixed_interval_params
from data_fetcher import get_exchange, load_cached_data
from market_payload import TRADE_FLOW_STRATEGIES
from storage import store_ohlcv
from directional_certification import (
    config_directional_classifier,
    load_certifications,
    is_directional_certified,
    certified_states,
    backtest_classifier,
    directional_cert_identity,
    regime_side_certification_context,
)

FUNDING_COLUMN_STRATEGIES = {"funding_skew", "delta_neutral_funding"}

OBSERVATION_INPUT_STRATEGIES = {"open_interest_breakout"}

TRADE_FLOW_INPUT_STRATEGIES = TRADE_FLOW_STRATEGIES

HTF_CANDLE_INPUT_STRATEGIES = {"sweep_absorption_ifvg"}

MACRO_EVENT_INPUT_STRATEGIES = {"macro_event_breakout"}

VOLUME_PROFILE_INPUT_STRATEGIES = {"volume_profile_reclaim"}
PREMIUM_INPUT_STRATEGIES = {"perpetual_premium_reversion"}

BOOK_INPUT_STRATEGIES = {"order_book_imbalance"}


def refuse_book_input_strategy(name, consumer: str) -> None:
    from book_inputs import refuse_book_input_strategy as _refuse
    _refuse(name, consumer)


def attach_macro_event_inputs(params: dict, symbol: str, manifest=None, dataset=None, window=None):
    import macro_event_inputs as mi
    if manifest is not None:
        import offline_manifest as om
        return om.attach_macro_events(manifest, dataset, window, params)
    coin = str(symbol or "").split("/")[0]
    try:
        events, quotes, info = mi.research_inputs(params or {}, coin)
    except mi.MacroInputError as exc:
        raise ValueError(f"macro_event_breakout input rejected: {exc}")
    return {"event_records": events, "spread_records": quotes}, info

FUNDING_ACCRUAL_STRATEGIES = {"delta_neutral_funding"}


def attach_backtest_funding(*args, **kwargs):
    """Re-export of the shared helper for callers that import run_backtest."""
    from funding_fetcher import attach_backtest_funding as impl
    return impl(*args, **kwargs)


def _attach_funding_if_needed(df, strategy_name, symbol, since,
                              platform="hyperliquid", strategy_type="perps",
                              mode="charge", timeframe=None):
    if df is None or getattr(df, "empty", True):
        return df
    from funding_fetcher import attach_backtest_funding as impl
    coin = str(symbol).split("/")[0]
    out, block = impl(
        df, coin, timeframe, platform, strategy_type, strategy_name,
        mode=mode, since=since,
    )
    if strategy_name in FUNDING_COLUMN_STRATEGIES:
        if not block.get("available"):
            print(f"[WARN] funding history fetch failed for {coin}: "
                  f"{block.get('error', 'no rows')} — "
                  f"'{strategy_name}' will produce zero entries.")
        else:
            rate = out["funding_rate"] if "funding_rate" in out.columns else None
            have = int(rate.notna().sum()) if rate is not None else 0
            if have == 0:
                print(f"[WARN] no funding data attached for {coin} since {since} — "
                      f"'{strategy_name}' will produce zero entries.")
            else:
                print(f"  Funding: {have}/{len(out)} bars covered (HL hourly, coin={coin})")
    return out
from htf_filter import get_default_htf, apply_htf_filter
from htf_trend import htf_trend_from_candles
from registry_loader import load_registry, refuse_quote_capability
from strategy_engine import EngineUnavailable, MixedEngines, add_engine_arguments, select_engine
from lead_lag_history import (LEADER_INPUT_STRATEGIES, LeaderDataUnavailable, cached_leader_params,
                              manifest_leader_params, refuse_leader_input_strategy)
from backtester import (Backtester, CapabilityContext, CloseCapabilityError,
                        FundingIncompleteError, PLATFORM_FEE_PCT, _LABELS_UNSET,
                        STOP_FIELD_KEYS, STOP_GEOMETRY_INPUT_KEYS,
                        STOP_PERCENT_FIELD_KEYS, STOP_REGIME_FIELD_KEYS,
                        STOP_SCALAR_FIELD_KEYS, STOP_UNITS_LIVE_CONFIG,
                        STOP_UNITS_PREVIEW, _finite_number, _unified_close_params,
                        aggregate_close_validations, build_stop_capability_context,
                        format_close_validation, format_results, leverage_evidence,
                        regime_side_config_errors, stop_raw_fields,
                        validate_close_capabilities)
from optimizer import (walk_forward_optimize, DEFAULT_PARAM_RANGES,
                       DEFAULT_CLOSE_STACK_SPECS, generate_close_stack_grid)
from reporter import (
    format_single_report, format_comparison_report,
    format_multi_asset_report, format_walk_forward_report,
    generate_full_report,
)
from regime import (
    compute_regime,
    compute_regime_composite,
    ensure_regime_columns,
    normalize_regime_gate_on_failure,
    parse_regime_windows_spec_json,
    valid_labels_for_classifier,
    CLASSIFIER_ADX,
    CLASSIFIER_COMPOSITE,
    REGIME_PRIMARY_WINDOW_KEY,
    VALID_LABELS_COMPOSITE,
)

_REGIME_COLUMNS = ("regime", "regime_score", "adx", "plus_di", "minus_di")


def _normalize_regime_window_spec(spec) -> dict:
    if isinstance(spec, (int, float)) and not isinstance(spec, bool):
        return {"classifier": "adx", "period": int(spec)}
    spec = dict(spec or {})
    classifier = str(spec.get("classifier") or "adx").strip().lower() or "adx"
    out = {"classifier": classifier, "period": int(spec.get("period") or 0)}
    if classifier == "adx":
        out["adx_threshold"] = float(spec.get("adx_threshold") or 20.0)
    else:
        out["thresholds"] = dict(spec.get("thresholds") or {})
    return out


def _resolve_config_regime_spans(cfg: dict, sc: dict, label: str) -> Optional[str]:
    """Resolve span windows in cfg["regime"] in place for this strategy.

    Returns the regime candle timeframe the spans resolved on, or None when
    the config has no span windows or the spans were left unresolved.
    Period-only configs are left unchanged.
    """
    from regime import regime_config_has_spans, strategy_regime_candle_timeframe
    regime_cfg = cfg.get("regime")
    if not isinstance(regime_cfg, dict) or not regime_config_has_spans(regime_cfg):
        return None
    cfg["regime"] = regime_cfg_for_strategy(regime_cfg, sc, label)
    if regime_config_has_spans(cfg["regime"]):
        return None
    return strategy_regime_candle_timeframe(regime_cfg, sc) or None


def regime_cfg_for_strategy(regime_cfg: dict, sc: dict, label: str = "") -> dict:
    """Return regime_cfg with span windows resolved on this strategy's regime timeframe."""
    from regime import regime_config_has_spans, resolve_regime_for_strategy
    if not isinstance(regime_cfg, dict) or not regime_config_has_spans(regime_cfg):
        return regime_cfg
    return resolve_regime_for_strategy(regime_cfg, sc, label=label)


def require_regime_span_candles(config_path: str, strategy_id: str, candle_timeframe: str,
                                label: str = "") -> None:
    """Refuse a run whose classified candles differ from the frame its spans resolve on."""
    import json as _json
    from regime import regime_config_has_spans, resolve_regime_for_strategy, strategy_regime_candle_timeframe
    with open(config_path) as fh:
        cfg = _json.load(fh)
    regime_cfg = cfg.get("regime") if isinstance(cfg.get("regime"), dict) else {}
    if not regime_config_has_spans(regime_cfg):
        return
    sc = next((s for s in cfg.get("strategies", []) or [] if isinstance(s, dict) and s.get("id") == strategy_id), {})
    if regime_config_has_spans(resolve_regime_for_strategy(regime_cfg, sc)):
        return
    span_tf = strategy_regime_candle_timeframe(regime_cfg, sc)
    regime_tf = str(regime_cfg.get("timeframe") or "").strip().lower()
    classified = regime_tf or str(candle_timeframe or "").strip()
    if classified.lower() != span_tf.lower():
        prefix = f"{label}: " if label else ""
        raise ValueError(
            f"{prefix}regime span windows resolved on {span_tf!r} candles, but this run classifies "
            f"{classified or 'unknown'!r} candles; run on {span_tf!r} or use period windows")


def _resolve_regime_windows_spec(regime_cfg: dict) -> Optional[dict]:
    if not regime_cfg or not regime_cfg.get("enabled"):
        return None
    windows = regime_cfg.get("windows") or {}
    if not windows:
        return None
    from regime import regime_config_has_spans
    if regime_config_has_spans(regime_cfg):
        raise ValueError("regime span windows must be resolved with the regime candle timeframe "
                         "before the window spec is built")
    top_period = int(regime_cfg.get("period", 14) or 14)
    top_adx = float(regime_cfg.get("adx_threshold", 20.0) or 20.0)
    raw: dict = {}
    for name, spec in windows.items():
        if isinstance(spec, (int, float)) and not isinstance(spec, bool):
            entry: dict = {"classifier": "adx", "period": int(spec)}
        else:
            entry = dict(spec or {})
        classifier = str(entry.get("classifier") or "adx").strip().lower() or "adx"
        period = int(entry.get("period") or 0)
        if period <= 0:
            period = top_period
        out_entry: dict = {"classifier": classifier, "period": period}
        if classifier == "adx":
            adx_th = float(entry.get("adx_threshold") or 0.0)
            if adx_th <= 0:
                adx_th = top_adx if top_adx > 0 else 20.0
            out_entry["adx_threshold"] = adx_th
        else:
            th = dict(entry.get("thresholds") or {})
            if th:
                out_entry["thresholds"] = th
        raw[str(name)] = out_entry
    import json as _json
    return parse_regime_windows_spec_json(_json.dumps(raw))


def _primary_window_classifier(spec: Optional[dict]) -> str:
    if not spec:
        return CLASSIFIER_ADX
    primary_key = (
        REGIME_PRIMARY_WINDOW_KEY
        if REGIME_PRIMARY_WINDOW_KEY in spec
        else sorted(spec.keys())[0]
    )
    return str(spec[primary_key].get("classifier") or CLASSIFIER_ADX).strip().lower()


def _resolve_backtestable_hurst_gate(
    hurst_cfg: dict,
    sc: dict,
    regime_cfg: dict,
    strategy_id: str,
    config_path: str,
) -> dict:
    from hurst_gate import validate_hurst_gate_config

    prefix = f"{config_path}: strategy {strategy_id!r}"

    try:
        validate_hurst_gate_config(hurst_cfg)
    except ValueError as exc:
        raise ValueError(f"{prefix} {exc}") from exc

    strategy_type = str(sc.get("type") or "").strip().lower()
    if strategy_type in ("options", "manual"):
        raise ValueError(
            f"{prefix} configures a hurst_gate on type={strategy_type!r}, which the "
            f"live daemon rejects at config load — the gate wires into the "
            f"spot/perps/futures signal dispatch only (#1411)."
        )

    if not regime_cfg.get("enabled"):
        raise ValueError(
            f"{prefix} configures a hurst_gate but regime.enabled=false. The hurst "
            f"metric is produced by the regime bundle, so the live daemon rejects "
            f"this at config load (#1411)."
        )

    windows = regime_cfg.get("windows") or {}
    if not isinstance(windows, dict) or not windows:
        raise ValueError(
            f"{prefix} configures a hurst_gate but regime.windows is empty. Only the "
            f"composite classifier emits a hurst metric; the legacy single-lookback "
            f"regime path never does (#1411)."
        )

    explicit = str(hurst_cfg.get("window_key") or "").strip().lower()
    gate_window = str(sc.get("regime_gate_window") or "").strip().lower()
    key = explicit if explicit not in ("", "default") else gate_window
    normalized = {str(k).strip().lower(): (k, v) for k, v in windows.items()}
    primary_key = "medium" if "medium" in normalized else sorted(normalized)[0]
    if key in ("", "default"):
        key = primary_key
    if key not in normalized:
        raise ValueError(
            f"{prefix} configures a hurst_gate on window {key!r}, which is not in "
            f"regime.windows (valid: {', '.join(sorted(normalized))}) (#1411)."
        )

    if key != primary_key:
        raise ValueError(
            f"{prefix} gates hurst on window {key!r}, but the backtester classifies "
            f"only the PRIMARY window ({primary_key!r}) — a named non-primary window "
            f"has no bar-level parity path. Point hurst_gate.window_key at the "
            f"primary window, or drop the gate for backtesting (#1411)."
        )

    spec = normalized[key][1]
    classifier = ""
    if isinstance(spec, dict):
        classifier = str(spec.get("classifier") or "").strip().lower()
    classifier = classifier or "adx"
    if classifier != "composite":
        raise ValueError(
            f"{prefix} gates hurst on window {key!r}, whose classifier is "
            f"{classifier!r}. The hurst metric is emitted ONLY by the "
            f'"composite" classifier (shared_tools/regime.py '
            f"latest_regime_composite), so the live daemon rejects this at config "
            f"load (#1411)."
        )

    resolved = dict(hurst_cfg)
    from hurst_gate import normalize_hurst_on_failure

    per_raw = str(hurst_cfg.get("on_failure") or "").strip().lower()
    try:
        global_raw = normalize_hurst_on_failure(regime_cfg.get("hurst_gate_on_failure"))
    except ValueError as exc:
        raise ValueError(f"{config_path}: regime.{exc}") from exc
    resolved["on_failure"] = (
        normalize_hurst_on_failure(per_raw) if per_raw else global_raw
    )
    resolved["window_key"] = key
    return resolved


def allowed_regimes_vocabulary_error(
    allowed_regimes: Optional[List[str]],
    classifier: str,
    window_key: Optional[str] = None,
) -> Optional[str]:
    if not allowed_regimes:
        return None
    valid = valid_labels_for_classifier(classifier)
    invalid = [lab for lab in allowed_regimes if lab not in valid]
    if not invalid:
        return None
    if window_key:
        msg = (
            f"allowed_regimes {invalid!r}: not valid label(s) for gate window "
            f"{window_key!r} ({classifier!r} classifier). Valid: "
            f"{', '.join(sorted(valid))}."
        )
    else:
        msg = (
            f"--allowed-regimes {invalid!r}: not valid label(s) for the primary "
            f"regime window's {classifier!r} classifier. Valid: "
            f"{', '.join(sorted(valid))}."
        )
    if classifier == CLASSIFIER_ADX and any(lab in VALID_LABELS_COMPOSITE for lab in invalid):
        msg += (
            " (Composite 9-state labels require a composite primary window — "
            "supply --regime-windows-spec-json with a composite classifier, or "
            "use --config.)"
        )
    return msg


def _validate_allowed_regimes_vocabulary(
    allowed_regimes: Optional[List[str]],
    windows_spec: Optional[dict],
    window_key: Optional[str] = None,
    classifier: Optional[str] = None,
) -> None:
    if classifier is None:
        classifier = _primary_window_classifier(windows_spec)
    msg = allowed_regimes_vocabulary_error(allowed_regimes, classifier, window_key)
    if msg:
        print(msg)
        sys.exit(1)


def _build_profile_label_frame(df: pd.DataFrame, window_spec: dict) -> pd.DataFrame:
    classifier = window_spec.get("classifier", "adx")
    period = int(window_spec.get("period") or 14)
    if classifier == "composite":
        reg = compute_regime_composite(df, period=period,
                                       thresholds=window_spec.get("thresholds") or None)
    else:
        reg = compute_regime(df, period=period,
                             adx_threshold=float(window_spec.get("adx_threshold") or 20.0))
    return reg[["regime", "regime_ready", "regime_bars", "regime_need"]]


def _build_profile_label_series(df: pd.DataFrame, window_spec: dict) -> pd.Series:
    return _build_profile_label_frame(df, window_spec)["regime"].astype(str)


def _aligned_regime_columns(
    symbol: str,
    trade_index: pd.Index,
    regime_timeframe: str,
    since: str,
    *,
    regime_period: int = 14,
    regime_adx_threshold: float = 20.0,
    regime_windows_spec: Optional[dict] = None,
) -> Optional[pd.DataFrame]:
    regime_df = load_cached_data(symbol, regime_timeframe, start_date=since)
    if regime_df.empty:
        print(f"No regime data available for {symbol} {regime_timeframe}")
        return None
    source = regime_df.copy().sort_index()
    ensure_regime_columns(
        source,
        period=regime_period,
        adx_threshold=regime_adx_threshold,
        windows_spec=regime_windows_spec,
    )
    cols = source.loc[:, list(_REGIME_COLUMNS)].shift(1)
    aligned = cols.reindex(trade_index, method="ffill")
    aligned["regime"] = aligned["regime"].fillna("").astype(str)
    for col in _REGIME_COLUMNS:
        if col == "regime_ready":
            aligned[col] = aligned[col].fillna(False).astype(bool)
        elif col in ("regime_bars", "regime_need"):
            aligned[col] = aligned[col].fillna(0).astype(int)
        elif col != "regime":
            aligned[col] = aligned[col].fillna(0.0)
    return aligned


def _apply_regime_timeframe_override(
    df: pd.DataFrame,
    symbol: str,
    trade_timeframe: str,
    regime_timeframe: Optional[str],
    since: str,
    *,
    regime_period: int,
    regime_adx_threshold: float,
    regime_windows_spec: Optional[dict],
) -> Optional[pd.DataFrame]:
    tf = str(regime_timeframe or "").strip().lower()
    trade_tf = str(trade_timeframe or "").strip().lower()
    if not tf or tf == trade_tf:
        return df
    aligned = _aligned_regime_columns(
        symbol,
        df.index,
        tf,
        since,
        regime_period=regime_period,
        regime_adx_threshold=regime_adx_threshold,
        regime_windows_spec=regime_windows_spec,
    )
    if aligned is None:
        return None
    out = df.copy()
    for col in _REGIME_COLUMNS:
        out[col] = aligned[col].values
    return out


def _profile_label_series(
    df: pd.DataFrame,
    symbol: str,
    trade_timeframe: str,
    regime_timeframe: Optional[str],
    since: str,
    window_spec: dict,
    *,
    metadata: bool = False,
):
    tf = str(regime_timeframe or "").strip().lower()
    trade_tf = str(trade_timeframe or "").strip().lower()
    if not tf or tf == trade_tf:
        labeled = _build_profile_label_frame(df, window_spec)
    else:
        regime_df = load_cached_data(symbol, tf, start_date=since)
        if regime_df.empty:
            print(f"No regime profile data available for {symbol} {tf}")
            return None
        labeled = _build_profile_label_frame(regime_df.copy().sort_index(), window_spec).shift(1).reindex(df.index, method="ffill")
    labeled["regime"] = labeled["regime"].fillna("").astype(str)
    labeled["regime_ready"] = labeled["regime_ready"].fillna(False).astype(bool)
    for field in ("regime_bars", "regime_need"):
        labeled[field] = labeled[field].fillna(0).astype(int)
    return labeled if metadata else labeled["regime"]


class HTFCacheError(ValueError):
    pass


def _htf_trend_series(symbol: str, timeframe: str, ltf_index: pd.Index,
                      ema_period: int = 50, top_up_budget_s: Optional[float] = None) -> pd.Series:
    htf = get_default_htf(timeframe)
    interval = _HTF_INTERVALS.get(htf)
    if interval is None:
        raise HTFCacheError(
            f"higher-timeframe filter refused: the {htf} interval for {symbol} is unknown, "
            f"so cache coverage cannot be checked; disable --htf-filter")
    if len(ltf_index) and not isinstance(ltf_index, pd.DatetimeIndex):
        raise HTFCacheError(
            f"higher-timeframe filter refused: the candle frame for {symbol} has no datetime "
            f"index, so {htf} cache coverage cannot be checked")
    htf_df = _load_htf_cache(symbol, htf)
    problem = _htf_cache_problem(symbol, htf, interval, htf_df, ltf_index, ema_period)
    if problem:
        if htf_df is None or htf_df.empty:
            raise HTFCacheError(
                f"higher-timeframe filter refused: {problem}; the cache was empty, so this run "
                f"already fetched {htf} history from the exchange and got none; rerun when the "
                f"exchange serves {symbol} {htf} candles, or disable --htf-filter")
        since, outcome = _top_up_htf_cache(symbol, htf, interval, htf_df, ltf_index, ema_period,
                                           top_up_budget_s)
        htf_df = _load_htf_cache(symbol, htf)
        problem = _htf_cache_problem(symbol, htf, interval, htf_df, ltf_index, ema_period)
        if problem:
            raise HTFCacheError(
                f"higher-timeframe filter refused: {problem}; this run fetched {htf} candles "
                f"since {since} into the cache and {outcome}; every run keeps the rows it "
                f"fetched and continues from there, so rerun when the exchange serves {symbol} "
                f"{htf} candles for that range, or disable --htf-filter")

    return htf_trend_from_candles(htf_df, ltf_index, ema_period=ema_period)


_HTF_INTERVALS = {
    "15m": pd.Timedelta(minutes=15),
    "1h": pd.Timedelta(hours=1),
    "4h": pd.Timedelta(hours=4),
    "1d": pd.Timedelta(days=1),
    "1w": pd.Timedelta(weeks=1),
    "1M": pd.DateOffset(months=1),
}


def _load_htf_cache(symbol: str, htf: str) -> pd.DataFrame:
    with contextlib.redirect_stdout(sys.stderr):
        return load_cached_data(symbol, htf, exchange_id=_HTF_CACHE_EXCHANGE)


def _htf_cache_problem(symbol: str, htf: str, interval, htf_df: pd.DataFrame,
                       ltf_index: pd.Index, ema_period: int) -> str:
    if htf_df is None or htf_df.empty:
        return f"no cached {htf} candles for {symbol} (need at least {ema_period})"
    if len(htf_df) < ema_period:
        return f"{len(htf_df)} cached {htf} candles for {symbol} (need at least {ema_period})"
    if len(ltf_index) == 0:
        return ""
    htf_index = _htf_index_like(htf_df.index, ltf_index)
    if not isinstance(htf_index, pd.DatetimeIndex):
        return f"the {htf} cache for {symbol} has no datetime index, so its coverage cannot be checked"
    htf_first, htf_last = htf_index.min(), htf_index.max()
    ltf_first, ltf_last = ltf_index.min(), ltf_index.max()
    if htf_first > ltf_first + interval or htf_last < ltf_last - interval:
        return (f"cached {htf} candles for {symbol} span {htf_first} to {htf_last}, which does "
                f"not cover the requested range {ltf_first} to {ltf_last} (allowed gap: one "
                f"{htf} interval at each end)")
    return ""


def _utc_naive(ts: pd.Timestamp) -> pd.Timestamp:
    ts = pd.Timestamp(ts)
    return ts.tz_convert("UTC").tz_localize(None) if ts.tzinfo is not None else ts


_HTF_CACHE_EXCHANGE = "binanceus"
_HTF_TOP_UP_PAGE = 500
SIMULATOR_HTF_TOP_UP_BUDGET_S = 15.0


def _ms(ts: pd.Timestamp) -> int:
    return int(_utc_naive(ts).value // 1_000_000)


def _ms_ts(ms: int) -> pd.Timestamp:
    return pd.Timestamp(int(ms), unit="ms")


def _fetch_htf_rows(exchange, symbol: str, htf: str, interval, since_ms: int,
                    end_ms: Optional[int]) -> list:
    out = []
    cursor = since_ms
    while end_ms is None or cursor < end_ms:
        if out:
            time.sleep(exchange.rateLimit / 1000)
        page = exchange.fetch_ohlcv(symbol, htf, since=cursor, limit=_HTF_TOP_UP_PAGE) or []
        page = [list(r) for r in page if int(r[0]) >= cursor and (end_ms is None or int(r[0]) < end_ms)]
        if not page:
            break
        out.extend(page)
        cursor = int(page[-1][0]) + 1
        if end_ms is None or _ms(_ms_ts(page[-1][0]) + interval) >= end_ms:
            break
    return out


def _store_htf_rows(rows: list, symbol: str, htf: str) -> None:
    store_ohlcv(pd.DataFrame(rows, columns=["timestamp", "open", "high", "low", "close", "volume"]),
                _HTF_CACHE_EXCHANGE, symbol, htf)


def _top_up_htf_cache(symbol: str, htf: str, interval, htf_df: pd.DataFrame,
                      ltf_index: pd.Index, ema_period: int,
                      budget_s: Optional[float] = None):
    first = _utc_naive(htf_df.index.min())
    last = _utc_naive(htf_df.index.max())
    shortfall = max(0, ema_period - len(htf_df))
    target_first = first - interval * shortfall if shortfall else None
    ltf_last = None
    if len(ltf_index):
        ltf_first = _utc_naive(ltf_index.min())
        ltf_last = _utc_naive(ltf_index.max())
        if shortfall or first > ltf_first + interval:
            wanted = ltf_first - interval * ema_period
            target_first = wanted if target_first is None else min(target_first, wanted)
    forward = ltf_last is not None and last < ltf_last - interval
    since = (target_first if target_first is not None and target_first < first else last)
    since_text = since.strftime("%Y-%m-%d %H:%M")
    deadline = None if budget_s is None else time.monotonic() + budget_s
    requests = 0

    def out_of_time() -> bool:
        return requests > 0 and deadline is not None and time.monotonic() >= deadline

    try:
        exchange = get_exchange(_HTF_CACHE_EXCHANGE)
        while target_first is not None and first > target_first:
            if out_of_time():
                return since_text, (f"the top-up stopped at its {budget_s:g}s time budget with the "
                                    f"cache starting at {first}")
            if requests:
                time.sleep(exchange.rateLimit / 1000)
            chunk_start = max(target_first, first - interval * _HTF_TOP_UP_PAGE)
            rows = _fetch_htf_rows(exchange, symbol, htf, interval, _ms(chunk_start), _ms(first))
            requests += 1
            if not rows:
                break
            _store_htf_rows(rows, symbol, htf)
            new_first = _ms_ts(rows[0][0])
            if new_first >= first:
                break
            first = new_first
        while forward and last < ltf_last:
            if out_of_time():
                return since_text, (f"the top-up stopped at its {budget_s:g}s time budget with the "
                                    f"cache ending at {last}")
            if requests:
                time.sleep(exchange.rateLimit / 1000)
            rows = _fetch_htf_rows(exchange, symbol, htf, interval, _ms(last), None)
            requests += 1
            if not rows:
                break
            _store_htf_rows(rows, symbol, htf)
            new_last = _ms_ts(rows[-1][0])
            if new_last <= last:
                break
            last = new_last
    except Exception as exc:
        return since_text, f"the top-up failed: {type(exc).__name__}: {exc}"
    return since_text, "the exchange served no more of that range"


def _htf_index_like(htf_index: pd.Index, ltf_index: pd.Index) -> pd.Index:
    if not isinstance(htf_index, pd.DatetimeIndex) or not isinstance(ltf_index, pd.DatetimeIndex):
        return htf_index
    if ltf_index.tz is not None and htf_index.tz is None:
        return htf_index.tz_localize("UTC").tz_convert(ltf_index.tz)
    if ltf_index.tz is None and htf_index.tz is not None:
        return htf_index.tz_convert("UTC").tz_localize(None)
    return htf_index


def _apply_htf_filter_to_df(df: pd.DataFrame, symbol: str, timeframe: str,
                            top_up_budget_s: Optional[float] = None) -> pd.DataFrame:
    if "signal" not in df.columns:
        return df
    trend = _htf_trend_series(symbol, timeframe, df.index, top_up_budget_s=top_up_budget_s)
    df = df.copy()
    df["signal"] = [
        apply_htf_filter(int(s), int(t))
        for s, t in zip(df["signal"].fillna(0).astype(int), trend)
    ]
    return df


DEFAULT_SYMBOLS = ["BTC/USDT", "ETH/USDT", "SOL/USDT", "BNB/USDT"]
DEFAULT_TIMEFRAMES = ["4h", "1d"]


_USER_CLOSE_DEFAULTS_SUPPORTED = {
    "tiered_tp_pct",
    "tiered_tp_atr",
    "tiered_tp_atr_live",
    "trailing_tp_ratchet",
    "trailing_tp_ratchet_regime",
}
_USER_CLOSE_DEFAULT_REGIME_ATR_KEY = "regime_atr"

_LEGACY_V17_TRAIL_STOP_KEY = "trailing_stop_atr_regime"
_LEGACY_V18_TRAIL_STOP_KEY = "trail_stop_atr_regime"
_LEGACY_V18_STOP_LOSS_KEY = "stop_loss_atr_regime"
_V19_STOP_LOSS_KEY = "stop_loss_atr_mult_regime"
_V19_TRAIL_STOP_KEY = "trailing_stop_atr_mult_regime"

_ATR_REGIME_KEY_RENAMES = (
    (_LEGACY_V17_TRAIL_STOP_KEY, _V19_TRAIL_STOP_KEY),
    (_LEGACY_V18_TRAIL_STOP_KEY, _V19_TRAIL_STOP_KEY),
    (_LEGACY_V18_STOP_LOSS_KEY, _V19_STOP_LOSS_KEY),
)


class AtrRegimeKeyConflict(ValueError):
    """Two ATR-regime stop spellings normalize to one key with differing values."""


def _normalize_atr_regime_keys(node):
    if isinstance(node, dict):
        out = {}
        sources = {}
        for key in sorted(node.keys()):
            normalized = _normalize_atr_regime_keys(node[key])
            target = key
            for legacy, canon in _ATR_REGIME_KEY_RENAMES:
                if key == legacy:
                    target = canon
                    break
            if target in sources:
                if out[target] != normalized:
                    raise AtrRegimeKeyConflict(
                        f"conflicting ATR-regime stop keys {sources[target]!r} and "
                        f"{key!r} both normalize to {target!r} with differing values"
                    )
                continue
            sources[target] = key
            out[target] = normalized
        return out
    if isinstance(node, list):
        return [_normalize_atr_regime_keys(v) for v in node]
    return node


_STOP_OWNER_KEYS = (
    "stop_loss_atr_mult",
    "stop_loss_pct",
    "stop_loss_margin_pct",
    "trailing_stop_atr_mult",
    "trailing_stop_pct",
    _V19_STOP_LOSS_KEY,
    _V19_TRAIL_STOP_KEY,
)


def _user_close_default_entry(user_defaults: Optional[dict], name: str) -> Optional[dict]:
    if not isinstance(user_defaults, dict):
        return None
    want = str(name or "").strip().lower()
    entry = user_defaults.get(want)
    if isinstance(entry, dict):
        return entry
    for key in sorted(user_defaults):
        if str(key or "").strip().lower() == want:
            entry = user_defaults.get(key)
            return entry if isinstance(entry, dict) else None
    return None


def _json_equivalent(a, b) -> bool:
    return json.dumps(a, sort_keys=True, separators=(",", ":")) == json.dumps(
        b, sort_keys=True, separators=(",", ":")
    )


def _split_legacy_user_close_defaults(legacy: Optional[dict]) -> tuple[dict, object, bool]:
    if legacy is None:
        return {}, None, False
    if not isinstance(legacy, dict):
        raise ValueError("user_close_defaults: must be an object")
    close_defaults: dict = {}
    regime_atr = None
    regime_present = False
    for key in sorted(legacy):
        norm = str(key or "").strip().lower()
        value = legacy[key]
        if norm == _USER_CLOSE_DEFAULT_REGIME_ATR_KEY:
            if regime_present and not _json_equivalent(regime_atr, value):
                raise ValueError("user_close_defaults contains conflicting regime_atr entries")
            regime_atr = value
            regime_present = True
            continue
        if norm in close_defaults and not _json_equivalent(close_defaults[norm], value):
            raise ValueError(f"user_close_defaults contains conflicting {norm!r} entries")
        close_defaults[norm] = value
    return close_defaults, regime_atr, regime_present


def _effective_user_close_defaults(cfg: dict) -> Optional[dict]:
    user_defaults = cfg.get("user_defaults")
    if user_defaults is None:
        user_defaults = {}
    if not isinstance(user_defaults, dict):
        raise ValueError("user_defaults: must be an object")

    close_present = "close" in user_defaults and user_defaults.get("close") is not None
    close_defaults = user_defaults.get("close") if close_present else {}
    if not isinstance(close_defaults, dict):
        raise ValueError("user_defaults.close: must be an object")
    for key in close_defaults:
        if str(key or "").strip().lower() == _USER_CLOSE_DEFAULT_REGIME_ATR_KEY:
            raise ValueError('user_defaults.close["regime_atr"]: regime_atr moved to user_defaults.regime_atr')

    regime_present = "regime_atr" in user_defaults and user_defaults.get("regime_atr") is not None
    regime_atr = user_defaults.get("regime_atr") if regime_present else None

    legacy_present = "user_close_defaults" in cfg and cfg.get("user_close_defaults") is not None
    legacy_close, legacy_regime, legacy_regime_present = _split_legacy_user_close_defaults(
        cfg.get("user_close_defaults") if legacy_present else None
    )
    if legacy_close:
        if close_present and not _json_equivalent(close_defaults, legacy_close):
            raise ValueError("user_defaults.close conflicts with deprecated user_close_defaults")
        if not close_present:
            close_defaults = legacy_close
            close_present = True
    if legacy_regime_present:
        if regime_present and not _json_equivalent(regime_atr, legacy_regime):
            raise ValueError("user_defaults.regime_atr conflicts with deprecated user_close_defaults.regime_atr")
        if not regime_present:
            regime_atr = legacy_regime
            regime_present = True
    if regime_present and not isinstance(regime_atr, dict):
        raise ValueError("user_defaults.regime_atr: must be an object")

    combined = {}
    if close_present:
        combined.update(close_defaults)
    if regime_present:
        combined[_USER_CLOSE_DEFAULT_REGIME_ATR_KEY] = regime_atr
    return combined or None


def _uses_trailing_tp_ratchet_regime(close_refs: list) -> bool:
    return any(
        str(ref.get("name", "")).strip().lower() == "trailing_tp_ratchet_regime"
        for ref in close_refs
        if isinstance(ref, dict)
    )


def _has_explicit_stop_owner(sc: dict) -> bool:
    return any(sc.get(k) is not None for k in _STOP_OWNER_KEYS)


def _regime_atr_block_is_use_defaults_only(raw) -> bool:
    if not isinstance(raw, dict):
        return False
    if raw.get("trend_regime") is not None:
        return False
    return raw.get("use_defaults") is True


def _validate_user_close_defaults_regime_atr(user_defaults: Optional[dict]) -> None:
    entry = _user_close_default_entry(user_defaults, _USER_CLOSE_DEFAULT_REGIME_ATR_KEY)
    if entry is None:
        return
    section = "user_defaults.regime_atr"
    if not isinstance(entry, dict):
        raise ValueError(f"{section}: must be an object")
    if not entry:
        raise ValueError(f"{section}: must not be empty")
    allowed = {_V19_STOP_LOSS_KEY, _V19_TRAIL_STOP_KEY}
    for key in entry:
        if key not in allowed:
            raise ValueError(
                f'{section}: unknown key {key!r} '
                f"(only {_V19_STOP_LOSS_KEY} and {_V19_TRAIL_STOP_KEY} are allowed)"
            )
    _close_dir = os.path.join(
        os.path.dirname(__file__), "..", "shared_strategies", "close"
    )
    if _close_dir not in sys.path:
        sys.path.insert(0, _close_dir)
    from regime_atr import (
        CANONICAL_TREND_REGIME_LABELS,
        REGIME_CLASSIFIER_KEY,
        SURFACE_STOP_LOSS,
        SURFACE_TRAILING,
        parse_regime_atr_block,
    )

    def _validate_sub(sub_key: str, surface: str) -> None:
        raw = entry.get(sub_key)
        if raw is None:
            return
        ctx = f'{section}.{sub_key}'
        if not isinstance(raw, dict) or not raw:
            raise ValueError(f"{ctx}: must be a non-empty object")
        labels = list(CANONICAL_TREND_REGIME_LABELS)
        trend = raw.get(REGIME_CLASSIFIER_KEY)
        if isinstance(trend, dict) and trend:
            labels = sorted(trend.keys())
        _, errs = parse_regime_atr_block(raw, ctx, surface, labels)
        if errs:
            raise ValueError(errs[0])

    _validate_sub(_V19_STOP_LOSS_KEY, SURFACE_STOP_LOSS)
    _validate_sub(_V19_TRAIL_STOP_KEY, SURFACE_TRAILING)


def _apply_user_close_defaults(close_refs: list, user_defaults: Optional[dict],
                               sc: Optional[dict] = None) -> None:
    if not user_defaults:
        return
    for ref in close_refs:
        name = str(ref.get("name", "")).strip().lower()
        if name not in _USER_CLOSE_DEFAULTS_SUPPORTED:
            continue
        params = ref.setdefault("params", {})
        if params.get("tp_tiers") is not None:
            continue
        entry = _user_close_default_entry(user_defaults, name)
        if entry is None:
            continue
        tp = entry.get("tp_tiers")
        if (isinstance(tp, list) or isinstance(tp, dict)) and tp:
            params["tp_tiers"] = tp
    if sc is not None and _uses_trailing_tp_ratchet_regime(close_refs):
        if not _has_explicit_stop_owner(sc):
            entry = _user_close_default_entry(user_defaults, "trailing_tp_ratchet_regime")
            if entry is not None:
                trail = entry.get(_V19_TRAIL_STOP_KEY)
                if isinstance(trail, dict) and trail:
                    sc[_V19_TRAIL_STOP_KEY] = deepcopy(trail)
        return
    if sc is None:
        return
    regime_entry = _user_close_default_entry(user_defaults, _USER_CLOSE_DEFAULT_REGIME_ATR_KEY)
    if regime_entry is None:
        return
    sl_raw = regime_entry.get(_V19_STOP_LOSS_KEY)
    if (
        isinstance(sl_raw, dict)
        and sl_raw
        and _regime_atr_block_is_use_defaults_only(sc.get(_V19_STOP_LOSS_KEY))
    ):
        sc[_V19_STOP_LOSS_KEY] = deepcopy(sl_raw)
    trail_raw = regime_entry.get(_V19_TRAIL_STOP_KEY)
    if (
        isinstance(trail_raw, dict)
        and trail_raw
        and _regime_atr_block_is_use_defaults_only(sc.get(_V19_TRAIL_STOP_KEY))
    ):
        sc[_V19_TRAIL_STOP_KEY] = deepcopy(trail_raw)


_CLOSE_PROFILE_CLOSE_NAMES = (
    "tiered_tp_atr",
    "tiered_tp_atr_live",
    "tiered_tp_atr_live_regime",
    "tiered_tp_atr_regime",
    "trailing_tp_ratchet",
    "trailing_tp_ratchet_regime",
)
_CLOSE_PROFILE_LEGACY_REGIME = ("tiered_tp_atr_regime", "tiered_tp_atr_live_regime")
_CLOSE_PROFILE_SCALAR_TIERED = ("tiered_tp_atr", "tiered_tp_atr_live")
_CLOSE_PROFILE_STYLES = ("mean_reversion", "other", "trend")
_HL_CANDLE_INTERVALS = ("1m", "3m", "5m", "15m", "30m", "1h", "2h", "4h", "8h", "12h", "1d", "3d", "1w", "1M")
_CLOSE_PROFILE_KEYS = ("close_name", "match", "name", "tp_tiers", _V19_TRAIL_STOP_KEY)
_CLOSE_PROFILE_SOURCE_EXPLICIT = "explicit"
_CLOSE_PROFILE_SOURCE_PROFILE = "close_profile"
_CLOSE_PROFILE_SOURCE_USER = "user_defaults.close"
_CLOSE_PROFILE_SOURCE_SYSTEM = "system_default"
_CLOSE_PROFILE_SOURCE_NONE = "none"
_FUTURES_OPEN_STYLES = None


def _close_dir_on_path() -> None:
    close_dir = os.path.join(os.path.dirname(__file__), "..", "shared_strategies", "close")
    if close_dir not in sys.path:
        sys.path.insert(0, close_dir)


def futures_open_styles() -> dict:
    global _FUTURES_OPEN_STYLES
    if _FUTURES_OPEN_STYLES is None:
        import importlib.util
        path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "shared_strategies", "open",
                            "registry.py")
        spec = importlib.util.spec_from_file_location("_go_trader_close_profile_open_registry", path)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        styles = {}
        for name, entry in module.STRATEGIES.items():
            style = entry.get("style")
            if style not in _CLOSE_PROFILE_STYLES:
                raise ValueError(f"open registry entry {name!r} has style {style!r}")
            if "futures" in entry["platforms"]:
                styles[name] = style
        _FUTURES_OPEN_STYLES = styles
    return dict(_FUTURES_OPEN_STYLES)


def _close_profile_number(value) -> Optional[float]:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    value = float(value)
    if value != value or value in (float("inf"), float("-inf")):
        return None
    return value


def _close_profile_unknown_keys(obj: dict, allowed, ctx: str) -> list:
    return [f"{ctx}: unknown key {k!r} (allowed: {', '.join(allowed)})" for k in sorted(set(obj) - set(allowed))]


def _close_profile_authored_ladder(tiers: list, ctx: str) -> list:
    errs = []
    for i in range(1, len(tiers)):
        if tiers[i][0] <= tiers[i - 1][0]:
            errs.append(f"{ctx}: tier {i} atr_multiple {tiers[i][0]:g} must be greater than tier {i - 1} "
                        f"atr_multiple {tiers[i - 1][0]:g}")
        elif tiers[i][1] <= tiers[i - 1][1]:
            errs.append(f"{ctx}: tier {i} close_fraction {tiers[i][1]:g} must be greater than tier {i - 1} "
                        f"close_fraction {tiers[i - 1][1]:g}")
    return errs


def _validate_close_profile_scalar_tiers(raw, ctx: str) -> list:
    if not isinstance(raw, list):
        return [f"{ctx}: must be a list of tier objects"]
    if len(raw) < 2:
        return [f"{ctx}: must have at least 2 tiers, got {len(raw)}"]
    errs, tiers = [], []
    for i, item in enumerate(raw):
        tctx = f"{ctx}[{i}]"
        if not isinstance(item, dict):
            errs.append(f"{tctx}: must be an object")
            continue
        errs += _close_profile_unknown_keys(item, ("atr_multiple", "close_fraction", "sl_after"), tctx)
        mult = _close_profile_number(item.get("atr_multiple"))
        frac = _close_profile_number(item.get("close_fraction"))
        if mult is None or mult <= 0:
            errs.append(f"{tctx}.atr_multiple: must be a number > 0")
        if frac is None or not 0 < frac <= 1:
            errs.append(f"{tctx}.close_fraction: must be a number in (0, 1]")
        if "sl_after" in item and item["sl_after"] is None:
            errs.append(f"{tctx}.sl_after: must not be null")
        tiers.append((mult, frac))
    return errs or _close_profile_authored_ladder(tiers, ctx)


def _validate_close_profile_regime_tiers(raw, ctx: str) -> list:
    if not isinstance(raw, list):
        return [f"{ctx}: must be a list of per-regime tier objects"]
    if len(raw) < 2:
        return [f"{ctx}: must have at least 2 tiers, got {len(raw)}"]
    errs = []
    labels = set()
    for i, item in enumerate(raw):
        tctx = f"{ctx}[{i}]"
        if not isinstance(item, dict):
            errs.append(f"{tctx}: must be an object")
            continue
        errs += _close_profile_unknown_keys(item, ("close_fraction", "sl_after", "trend_regime"), tctx)
        trend = item.get("trend_regime")
        if not isinstance(trend, dict):
            errs.append(f"{tctx}: needs a trend_regime object")
        else:
            labels |= set(trend)
        if "close_fraction" in item:
            frac = _close_profile_number(item["close_fraction"])
            if frac is None or not 0 < frac <= 1:
                errs.append(f"{tctx}.close_fraction: must be a number in (0, 1]")
        if "sl_after" in item and item["sl_after"] is None:
            errs.append(f"{tctx}.sl_after: must not be null")
    if errs:
        return errs
    _close_dir_on_path()
    from regime_atr import parse_regime_tp_tiers
    specs, perrs = parse_regime_tp_tiers(raw, ctx, False, tuple(sorted(labels)))
    if perrs:
        return list(perrs)
    for label in sorted(labels):
        ladder = []
        for idx, item in enumerate(raw):
            entry = item["trend_regime"].get(label) or {}
            mult = _close_profile_number(entry.get("atr_multiple"))
            frac = _close_profile_number(entry.get("close_fraction", item.get("close_fraction")))
            if mult is None or frac is None:
                errs.append(f"{ctx}[{idx}]: regime {label!r} needs an atr_multiple and a close_fraction")
                break
            ladder.append((mult, frac))
        else:
            errs += _close_profile_authored_ladder(ladder, f"{ctx}[regime {label}]")
    return errs


def _validate_close_profile_ratchet_tiers(raw, ctx: str) -> list:
    if not isinstance(raw, list):
        return [f"{ctx}: must be a list of ratchet tier objects"]
    if not raw:
        return [f"{ctx}: must not be empty"]
    errs, tiers = [], []
    keys = ("atr_multiple", "close_fraction", "tp_atr_fraction", "trailing_mult_after")
    for i, item in enumerate(raw):
        tctx = f"{ctx}[{i}]"
        if not isinstance(item, dict):
            errs.append(f"{tctx}: must be an object")
            continue
        errs += _close_profile_unknown_keys(item, keys, tctx)
        bad = [k for k in keys if k in item and _close_profile_number(item[k]) is None]
        errs += [f"{tctx}.{k}: must be a number" for k in bad]
        if bad:
            continue
        mult = item.get("atr_multiple")
        frac = item.get("close_fraction", 0.0)
        if mult is None or mult <= 0:
            errs.append(f"{tctx}.atr_multiple: must be > 0")
            continue
        if not 0 <= frac <= 1:
            errs.append(f"{tctx}.close_fraction: must be in [0, 1]")
            continue
        if ("trailing_mult_after" in item) == ("tp_atr_fraction" in item):
            errs.append(f"{tctx}: needs exactly one of trailing_mult_after or tp_atr_fraction")
            continue
        trail = item.get("trailing_mult_after")
        if trail is None:
            trail = item["tp_atr_fraction"] * mult
        if trail <= 0:
            errs.append(f"{tctx}: the trailing distance must be > 0")
            continue
        tiers.append((float(mult), float(frac), float(trail)))
    if errs:
        return errs
    for i in range(1, len(tiers)):
        if tiers[i][0] <= tiers[i - 1][0]:
            errs.append(f"{ctx}: tier {i} atr_multiple {tiers[i][0]:g} must be greater than tier {i - 1} "
                        f"atr_multiple {tiers[i - 1][0]:g}")
        if tiers[i][2] > tiers[i - 1][2] + 1e-12:
            errs.append(f"{ctx}[{i}]: trailing distance must not widen")
        if tiers[i][1] + 1e-12 < tiers[i - 1][1]:
            errs.append(f"{ctx}[{i}]: close fractions are cumulative and must not decrease")
    return errs


def _validate_close_profile_tiers(close_name: str, raw, ctx: str) -> list:
    if close_name in _CLOSE_PROFILE_SCALAR_TIERED:
        return _validate_close_profile_scalar_tiers(raw, ctx)
    if close_name in _CLOSE_PROFILE_LEGACY_REGIME:
        return _validate_close_profile_regime_tiers(raw, ctx)
    if close_name == "trailing_tp_ratchet":
        return _validate_close_profile_ratchet_tiers(raw, ctx)
    if not isinstance(raw, dict):
        return [f"{ctx}: must be a regime-keyed object of ratchet tier lists"]
    if not raw:
        return [f"{ctx}: must not be empty"]
    errs = []
    for label in sorted(raw):
        errs += _validate_close_profile_ratchet_tiers(raw[label], f"{ctx}.{label}")
    return errs


def _parse_close_profile_match_list(raw, ctx: str, allowed) -> tuple:
    if raw is None:
        return None, [f"{ctx}: must be a nonempty list, got null (omit the field to match every value)"]
    if not isinstance(raw, list):
        return None, [f"{ctx}: must be a nonempty list of strings"]
    if not raw:
        return None, [f"{ctx}: must not be empty (omit the field to match every value)"]
    errs, out = [], []
    for i, value in enumerate(raw):
        if not isinstance(value, str):
            errs.append(f"{ctx}[{i}]: must be a string")
        elif value not in allowed:
            errs.append(f"{ctx}[{i}]: unknown value {value!r} (allowed: {', '.join(allowed)})")
        elif value in out:
            errs.append(f"{ctx}[{i}]: duplicate value {value!r}")
        else:
            out.append(value)
    return out, errs


def parse_close_profiles(cfg: dict) -> list:
    user_defaults = cfg.get("user_defaults")
    if not isinstance(user_defaults, dict) or "close_profiles" not in user_defaults:
        return []
    raw = user_defaults["close_profiles"]
    ctx = "user_defaults.close_profiles"
    if raw is None:
        raise ValueError(f"{ctx}: must be a list of profile objects, got null (omit the field for no profiles)")
    if not isinstance(raw, list):
        raise ValueError(f"{ctx}: must be a list of profile objects")
    errs, profiles, seen = [], [], {}
    for index, item in enumerate(raw):
        base = f"{ctx}[{index}]"
        if not isinstance(item, dict):
            errs.append(f"{base}: must be an object")
            continue
        perrs = _close_profile_unknown_keys(item, _CLOSE_PROFILE_KEYS, base)
        name = item.get("name")
        label = base
        if "name" not in item:
            perrs.append(f"{base}: missing name")
        elif not isinstance(name, str):
            perrs.append(f"{base}.name: must be a string")
        elif not name.strip():
            perrs.append(f"{base}.name: must not be empty")
        elif name.strip() != name:
            perrs.append(f"{base}.name: {name!r} must not have leading or trailing whitespace")
        else:
            label = f"{base}({json.dumps(name)})"
            if name in seen:
                perrs.append(f"{base}: duplicate name {json.dumps(name)} (also used by {ctx}[{seen[name]}])")
            else:
                seen[name] = index
        close_name = item.get("close_name")
        if "close_name" not in item:
            perrs.append(f"{label}: missing close_name")
        elif close_name not in _CLOSE_PROFILE_CLOSE_NAMES:
            perrs.append(f"{label}.close_name: {close_name!r} is not supported "
                         f"(allowed: {', '.join(_CLOSE_PROFILE_CLOSE_NAMES)})")
        styles = timeframes = None
        if "match" in item:
            match = item["match"]
            if match is None:
                perrs.append(f"{label}.match: must be an object, got null (omit match to match every style "
                             "and timeframe)")
            elif not isinstance(match, dict):
                perrs.append(f"{label}.match: must be an object")
            else:
                perrs += _close_profile_unknown_keys(match, ("styles", "timeframes"), f"{label}.match")
                if "styles" in match:
                    styles, serrs = _parse_close_profile_match_list(
                        match["styles"], f"{label}.match.styles", _CLOSE_PROFILE_STYLES)
                    perrs += serrs
                if "timeframes" in match:
                    timeframes, terrs = _parse_close_profile_match_list(
                        match["timeframes"], f"{label}.match.timeframes", _HL_CANDLE_INTERVALS)
                    perrs += terrs
        if "tp_tiers" not in item:
            perrs.append(f"{label}: missing tp_tiers")
        elif item["tp_tiers"] is None:
            perrs.append(f"{label}.tp_tiers: must not be null")
        elif close_name in _CLOSE_PROFILE_CLOSE_NAMES:
            perrs += _validate_close_profile_tiers(close_name, item["tp_tiers"], f"{label}.tp_tiers")
        trail = None
        if _V19_TRAIL_STOP_KEY in item:
            tctx = f"{label}.{_V19_TRAIL_STOP_KEY}"
            trail = item[_V19_TRAIL_STOP_KEY]
            if close_name in _CLOSE_PROFILE_CLOSE_NAMES and close_name != "trailing_tp_ratchet_regime":
                perrs.append(f"{tctx}: applies only to close_name trailing_tp_ratchet_regime")
            if not isinstance(trail, dict):
                perrs.append(f"{tctx}: must be an object")
            elif not trail:
                perrs.append(f"{tctx}: must not be empty")
            else:
                _close_dir_on_path()
                from regime_atr import CANONICAL_TREND_REGIME_LABELS, SURFACE_TRAILING, parse_regime_atr_block
                trend = trail.get("trend_regime")
                labels = tuple(sorted(trend)) if isinstance(trend, dict) and trend else CANONICAL_TREND_REGIME_LABELS
                _, terrs = parse_regime_atr_block(trail, tctx, SURFACE_TRAILING, labels)
                perrs += list(terrs)
        errs += perrs
        if not perrs:
            profiles.append({"index": index, "name": name, "close_name": close_name, "styles": styles,
                             "timeframes": timeframes, "tp_tiers": deepcopy(item["tp_tiers"]),
                             "trail": deepcopy(trail)})
    if errs:
        raise ValueError("; ".join(errs))
    return profiles


def _close_profile_label(profile: dict) -> str:
    return f"user_defaults.close_profiles[{profile['index']}]({json.dumps(profile['name'])})"


def _close_profile_matches(profile: dict, close_name: str, style: str, timeframe: str) -> bool:
    if profile["close_name"] != close_name:
        return False
    if profile["styles"] is not None and style not in profile["styles"]:
        return False
    if profile["timeframes"] is not None and timeframe not in profile["timeframes"]:
        return False
    return True


def _close_profile_eligible_close(sc: dict) -> Optional[str]:
    if str(sc.get("type") or "") != "perps" or live_strategy_platform(sc) != "hyperliquid":
        return None
    ref = sc.get("close_strategy")
    if not isinstance(ref, dict):
        legacy = sc.get("close_strategies") or []
        ref = legacy[0] if isinstance(legacy, list) and len(legacy) == 1 and isinstance(legacy[0], dict) else None
    if not isinstance(ref, dict):
        return None
    name = str(ref.get("name") or "").strip().lower()
    params = ref.get("params") if isinstance(ref.get("params"), dict) else {}
    if name not in _CLOSE_PROFILE_CLOSE_NAMES or params.get("use_defaults") is not True:
        return None
    if name in _CLOSE_PROFILE_LEGACY_REGIME and "trend_regime" in params:
        return None
    return name


def _strategy_open_name(sc: dict) -> str:
    open_ref = sc.get("open_strategy")
    name = str(open_ref.get("name") or "").strip() if isinstance(open_ref, dict) else ""
    if name:
        return name
    args = sc.get("args")
    return str(args[0] or "").strip() if isinstance(args, list) and args else ""


def _strategy_check_timeframe(sc: dict) -> str:
    args = sc.get("args")
    if not isinstance(args, list) or len(args) < 3:
        return ""
    symbol, timeframe = str(args[1] or "").strip(), str(args[2] or "").strip()
    if not symbol or not timeframe or symbol.startswith("-") or timeframe.startswith("-"):
        return ""
    return timeframe


def _ratchet_first_trail(tiers) -> Optional[float]:
    rows = []
    for tier in tiers if isinstance(tiers, list) else []:
        if not isinstance(tier, dict):
            continue
        mult = _close_profile_number(tier.get("atr_multiple"))
        if mult is None:
            continue
        trail = tier.get("trailing_mult_after")
        if trail is None and tier.get("tp_atr_fraction") is not None:
            trail = tier["tp_atr_fraction"] * mult
        rows.append((mult, _close_profile_number(trail)))
    rows.sort(key=lambda r: r[0])
    return rows[0][1] if rows else None


def _close_profile_pair_errors(profile: dict, sc: dict, cfg: dict, user_defaults: Optional[dict]) -> list:
    _close_dir_on_path()
    from regime_atr import CANONICAL_TREND_REGIME_LABELS, SURFACE_TRAILING, parse_regime_atr_block, parse_regime_tp_tiers
    regime_cfg = cfg.get("regime") if isinstance(cfg.get("regime"), dict) else {}
    ctx = f"{_close_profile_label(profile)} for strategy[{sc.get('id')}]"
    labels = tuple(CANONICAL_TREND_REGIME_LABELS)
    if regime_cfg.get("enabled"):
        regime_cfg = regime_cfg_for_strategy(regime_cfg, sc, ctx)
        from regime_label_columns import resolve_feature_windows
        plan = resolve_feature_windows(sc, regime_cfg, label=ctx)
        labels = tuple(plan["parser_labels"]["atr"] or labels)
    ref = sc.get("close_strategy") if isinstance(sc.get("close_strategy"), dict) else {}
    params = ref.get("params") if isinstance(ref.get("params"), dict) else {}
    explicit_tiers = "tp_tiers" in params
    close_name = profile["close_name"]
    errs = []
    if close_name in _CLOSE_PROFILE_LEGACY_REGIME and not explicit_tiers:
        _, perrs = parse_regime_tp_tiers(profile["tp_tiers"], f"{ctx}.tp_tiers", False, labels)
        errs += list(perrs)
    if close_name == "trailing_tp_ratchet_regime":
        table = params.get("tp_tiers") if explicit_tiers else profile["tp_tiers"]
        if not explicit_tiers and isinstance(table, dict):
            errs += [f"{ctx}.tp_tiers: unknown regime key {k!r} (valid: {', '.join(labels)})"
                     for k in sorted(table) if k not in labels]
            bare = table.get("ranging_directional") is not None
            errs += [f"{ctx}.tp_tiers: missing required regime key {k!r}" for k in labels
                     if k not in table and not (bare and k in ("ranging_directional_up", "ranging_directional_down"))]
        if _has_explicit_stop_owner(sc):
            trail = sc.get(_V19_TRAIL_STOP_KEY)
        elif profile["trail"]:
            trail = profile["trail"]
        else:
            entry = _user_close_default_entry(user_defaults, close_name)
            trail = entry.get(_V19_TRAIL_STOP_KEY) if isinstance(entry, dict) else None
        if isinstance(trail, dict) and trail and isinstance(table, dict):
            block, terrs = parse_regime_atr_block(trail, f"{ctx}.{_V19_TRAIL_STOP_KEY}", SURFACE_TRAILING, labels)
            errs += list(terrs)
            if not terrs:
                for label in labels:
                    tiers = table.get(label)
                    if tiers is None and label in ("ranging_directional_up", "ranging_directional_down"):
                        tiers = table.get("ranging_directional")
                    entry = block.resolve(label)
                    first = _ratchet_first_trail(tiers)
                    if entry is not None and first is not None and first > entry.atr + 1e-12:
                        errs.append(f"{ctx}.tp_tiers.{label}[0]: trailing distance {first:g}xATR must be <= the "
                                    f"opening trail {entry.atr:g}xATR; the first ratchet rung can only tighten")
    return errs


def resolve_close_profile_selections(cfg: dict, *, require_coverage: bool = True,
                                     styles: Optional[dict] = None) -> dict:
    profiles = parse_close_profiles(cfg)
    if not profiles:
        return {}
    user_defaults = _effective_user_close_defaults(cfg)
    styles = futures_open_styles() if styles is None else styles
    errs, selections = [], {}
    counts = [0] * len(profiles)
    for sc in cfg.get("strategies", []) or []:
        if not isinstance(sc, dict):
            continue
        close_name = _close_profile_eligible_close(sc)
        if close_name is None:
            continue
        open_name = _strategy_open_name(sc)
        if open_name not in styles:
            errs.append(f"strategy[{sc.get('id')}]: open strategy {open_name!r} has no futures entry in the "
                        "strategy registry, so its entry style for user_defaults.close_profiles is unknown")
            continue
        style, timeframe = styles[open_name], _strategy_check_timeframe(sc)
        selected = None
        for i, profile in enumerate(profiles):
            if _close_profile_matches(profile, close_name, style, timeframe):
                counts[i] += 1
                if selected is None:
                    selected = profile
                errs += _close_profile_pair_errors(profile, sc, cfg, user_defaults)
        selections[sc.get("id")] = {"profile": selected, "open_strategy": open_name, "style": style,
                                    "timeframe": timeframe, "close_name": close_name}
    if require_coverage:
        for i, profile in enumerate(profiles):
            if counts[i] == 0:
                errs.append(f"{_close_profile_label(profile)}: matches no eligible strategy")
    if errs:
        raise ValueError("; ".join(sorted(errs)))
    return selections


def apply_close_profile(close_refs: list, sc: dict, selection: Optional[dict],
                        user_defaults: Optional[dict]) -> Optional[dict]:
    if not selection or not close_refs:
        return None
    ref = close_refs[0]
    params = ref.setdefault("params", {})
    profile = selection["profile"]
    close_name = selection["close_name"]
    fields = {}
    if "tp_tiers" in params:
        fields["tp_tiers"] = {"source": _CLOSE_PROFILE_SOURCE_EXPLICIT}
    elif profile is not None:
        params["tp_tiers"] = deepcopy(profile["tp_tiers"])
        if close_name in _CLOSE_PROFILE_LEGACY_REGIME:
            params.pop("use_defaults", None)
        fields["tp_tiers"] = {"source": _CLOSE_PROFILE_SOURCE_PROFILE, "profile": profile["name"]}
    else:
        entry = _user_close_default_entry(user_defaults, close_name)
        source = _CLOSE_PROFILE_SOURCE_USER if entry and entry.get("tp_tiers") else _CLOSE_PROFILE_SOURCE_SYSTEM
        fields["tp_tiers"] = {"source": source}
    if close_name == "trailing_tp_ratchet_regime":
        entry = _user_close_default_entry(user_defaults, close_name)
        user_trail = entry.get(_V19_TRAIL_STOP_KEY) if isinstance(entry, dict) else None
        if _has_explicit_stop_owner(sc):
            fields[_V19_TRAIL_STOP_KEY] = {"source": _CLOSE_PROFILE_SOURCE_EXPLICIT}
        elif profile is not None and profile["trail"]:
            sc[_V19_TRAIL_STOP_KEY] = deepcopy(profile["trail"])
            fields[_V19_TRAIL_STOP_KEY] = {"source": _CLOSE_PROFILE_SOURCE_PROFILE, "profile": profile["name"]}
        elif isinstance(user_trail, dict) and user_trail:
            fields[_V19_TRAIL_STOP_KEY] = {"source": _CLOSE_PROFILE_SOURCE_USER}
        else:
            fields[_V19_TRAIL_STOP_KEY] = {"source": _CLOSE_PROFILE_SOURCE_NONE}
    return {"profile": profile["name"] if profile else None, "open_strategy": selection["open_strategy"],
            "style": selection["style"], "timeframe": selection["timeframe"], "close_name": close_name,
            "fields": fields}


def _effective_direction(sc: dict) -> str:
    if str(sc.get("type") or "perps") not in ("perps", "manual"):
        return "long"
    d = str(sc.get("direction") or "").strip().lower()
    if d in ("long", "short", "both"):
        return d
    return "both" if sc.get("allow_shorts") else "long"


def _capture_promotion_baseline(cfg: dict, sc: dict) -> dict:
    open_present = "open_strategy" in sc
    ud_present = "user_defaults" in cfg
    ucd_present = "user_close_defaults" in cfg
    baseline = {
        "open_strategy": deepcopy(sc["open_strategy"]) if open_present else None,
        "open_strategy_present": open_present,
        "user_defaults": deepcopy(cfg["user_defaults"]) if ud_present else None,
        "user_defaults_present": ud_present,
        "user_close_defaults": (
            deepcopy(cfg["user_close_defaults"]) if ucd_present else None
        ),
        "user_close_defaults_present": ucd_present,
    }
    if "live_atr_stop" in sc:
        baseline["live_atr_stop"] = deepcopy(sc["live_atr_stop"])
        baseline["live_atr_stop_present"] = True
    return baseline


_PLATFORM_ID_PREFIXES = (
    ("ibkr-", "ibkr"),
    ("deribit-", "deribit"),
    ("hl-", "hyperliquid"),
    ("ts-", "topstep"),
    ("rh-", "robinhood"),
    ("luno-", "luno"),
    ("okx-", "okx"),
)
_LIVE_DRAWDOWN_DEFAULT_PCT = {"options": 40.0, "perps": 50.0, "futures": 45.0}
_LIVE_DEFAULT_STOP_LOSS_ATR_MULT = 1.0


LIVE_STOP_KWARG_KEYS = STOP_FIELD_KEYS + STOP_GEOMETRY_INPUT_KEYS + (
    "stop_platform", "capability_context", "perps_sizing", "liquidation_model", "venue_margin", "live_atr_stop")


def live_stop_kwargs(loaded: dict) -> dict:
    return {k: loaded[k] for k in LIVE_STOP_KWARG_KEYS if k in loaded}


def stop_context_to_json(loaded: dict) -> dict:
    out = {k: deepcopy(loaded[k]) for k in STOP_FIELD_KEYS + STOP_GEOMETRY_INPUT_KEYS
           + ("stop_platform", "strategy_type") if loaded.get(k) is not None}
    for key in ("perps_sizing", "liquidation_model", "venue_margin", "live_atr_stop"):
        if loaded.get(key) is not None:
            out[key] = deepcopy(loaded[key])
    context = loaded.get("capability_context")
    if context is not None:
        out["capability_context"] = context.to_dict()
    out["stop_units"] = "engine_fraction"
    return out


def stop_kwargs_from_json(payload) -> dict:
    if not isinstance(payload, dict):
        raise ValueError(f"stop_context must be an object, got {type(payload).__name__}")
    if payload.get("stop_units") != "engine_fraction":
        raise ValueError(
            "stop_context.stop_units must be 'engine_fraction' (the translator already "
            f"converted live percent units once), got {payload.get('stop_units')!r}")
    allowed = set(STOP_FIELD_KEYS + STOP_GEOMETRY_INPUT_KEYS) | {
        "stop_platform", "strategy_type", "capability_context", "stop_units",
        "perps_sizing", "liquidation_model", "venue_margin", "live_atr_stop"}
    unknown = sorted(set(payload) - allowed)
    if unknown:
        raise ValueError(f"stop_context has unknown key(s) {unknown}")
    out = {k: deepcopy(v) for k, v in payload.items()
           if k not in ("capability_context", "stop_units")}
    context = payload.get("capability_context")
    if context is not None:
        if not isinstance(context, dict) or set(context) != {
                "raw_fields", "resolved_stop_owner", "input_evidence"}:
            raise ValueError("stop_context.capability_context must be a serialized "
                             "CapabilityContext")
        out["capability_context"] = CapabilityContext(**context)
    return out


def live_strategy_platform(sc: dict) -> str:
    raw = str(sc.get("platform") or "").strip()
    if raw:
        return raw.lower()
    sid = str(sc.get("id") or "")
    for prefix, name in _PLATFORM_ID_PREFIXES:
        if sid.startswith(prefix):
            return name
    return "deribit" if str(sc.get("type") or "") == "options" else "binanceus"


_FEE_PLATFORM_TYPES = ("spot", "perps", "manual")


def backtest_fee_platform(platform: str, strategy_type: str) -> str:
    plat = str(platform or "").strip().lower()
    stype = str(strategy_type or "").strip().lower()
    if stype in _FEE_PLATFORM_TYPES and plat in PLATFORM_FEE_PCT and plat != "okx-perps" \
            and (stype != "manual" or plat == "hyperliquid"):
        return "okx-perps" if plat == "okx" and stype == "perps" else plat
    raise ValueError(
        f"automatic fee selection does not support platform={plat!r} "
        f"type={stype!r}: the backtest fee table models spot and perps on "
        f"binanceus, hyperliquid, robinhood, luno and okx, and manual on "
        f"hyperliquid only. Pass an explicit --platform to choose a research "
        f"fee proxy; the proxy also selects funding and Hyperliquid tier "
        f"behavior, and every other config validation still applies.")


def platform_selection_warning(config_platform: str, strategy_type: str,
                               selected: str) -> Optional[str]:
    try:
        auto = backtest_fee_platform(config_platform, strategy_type)
    except ValueError as exc:
        return (f"[WARN] platform selection: explicit --platform {selected} is a "
                f"research proxy for config platform={config_platform!r} "
                f"type={strategy_type!r}; {exc}")
    if auto == selected:
        return None
    return (f"[WARN] platform selection: explicit --platform {selected} overrides "
            f"the automatic fee key {auto!r} for config platform="
            f"{config_platform!r} type={strategy_type!r}; the proxy also selects "
            f"funding and Hyperliquid tier behavior")


def _live_max_drawdown_pct(cfg: dict, sc: dict, platform: str, strategy_type: str) -> float:
    explicit = _finite_number(sc.get("max_drawdown_pct"))
    if explicit is not None and explicit != 0:
        return explicit
    platform_cfg = (cfg.get("platforms") or {}).get(platform)
    risk = platform_cfg.get("risk") if isinstance(platform_cfg, dict) else None
    if isinstance(risk, dict) and (_finite_number(risk.get("max_drawdown_pct")) or 0) > 0:
        return float(risk["max_drawdown_pct"])
    return _LIVE_DRAWDOWN_DEFAULT_PCT.get(strategy_type, 60.0)


def apply_live_scalar_stop_default(cfg: dict, sc: dict, platform: str, strategy_type: str,
                                   close_refs: list) -> None:
    default = cfg.get("default_stop_loss_atr_mult")
    default = _LIVE_DEFAULT_STOP_LOSS_ATR_MULT if default is None else _finite_number(default)
    if default is None or default < 0:
        raise ValueError(
            f"default_stop_loss_atr_mult must be >= 0, got {cfg.get('default_stop_loss_atr_mult')!r}")
    if default == 0 or strategy_type != "perps" or platform != "hyperliquid":
        return
    if any(sc.get(k) is not None for k in STOP_SCALAR_FIELD_KEYS):
        return
    if any(isinstance(sc.get(k), dict) and sc.get(k) for k in STOP_REGIME_FIELD_KEYS):
        return
    if _unified_close_params(close_refs) is not None:
        return
    sc["stop_loss_atr_mult"] = default


def _atr_window_evidence(sc: dict, regime_cfg: dict,
                         prepared_windows: Optional[set] = None) -> dict:
    """Admit a non-primary ATR window only when the caller prepared its column.

    `prepared_windows is None` keeps the ledger and raw-config path primary-only:
    a named non-primary window stays `missing` and the stop stays refused.
    """
    window = str(sc.get("regime_atr_window") or "").strip().lower()
    if window in ("", "default"):
        return {"status": "verified", "source": "regime_atr_window", "value": window or None}
    windows = regime_cfg.get("windows") if regime_cfg.get("enabled") else None
    names = sorted(str(k).strip().lower() for k in (windows or {}))
    primary = "medium" if "medium" in names else (names[0] if names else "")
    prepared = {str(k).strip().lower() for k in (prepared_windows or set())}
    if prepared_windows is None:
        status = "verified" if window == primary else "missing"
    else:
        status = "verified" if window in prepared else "missing"
    return {"status": status, "source": "regime_atr_window", "value": window}


def _jsonable_live_value(value):
    if isinstance(value, dict):
        return deepcopy(value)
    number = _finite_number(value)
    return number if number is not None else value


def live_stop_engine_inputs(resolved: dict, *, raw_fields: dict, source: str,
                            leverage: dict, extra_evidence: Optional[dict] = None):
    if source not in (STOP_UNITS_LIVE_CONFIG, STOP_UNITS_PREVIEW):
        raise ValueError(f"unknown live stop unit source {source!r}")
    kwargs: dict = {}
    for key in STOP_FIELD_KEYS + STOP_GEOMETRY_INPUT_KEYS:
        value = resolved.get(key)
        if key in STOP_PERCENT_FIELD_KEYS and value is not None:
            number = _finite_number(value)
            if number is None:
                raise ValueError(f"{key} must be a finite number in live percent units, "
                                 f"got {value!r}")
            value = number / 100.0
        kwargs[key] = deepcopy(value)
    evidence = {
        "stop_units": {"status": "verified", "source": source,
                       "value": "live_percent_to_engine_fraction"},
        "leverage": leverage,
        "resolved_live_units": {
            "status": "verified", "source": source,
            "value": {k: _jsonable_live_value(resolved.get(k))
                      for k in STOP_FIELD_KEYS + STOP_GEOMETRY_INPUT_KEYS}},
    }
    evidence.update(extra_evidence or {})
    return kwargs, CapabilityContext(raw_fields=raw_fields, input_evidence=evidence)


def live_stop_resolution(cfg: dict, sc: dict, raw_fields: dict, *, platform: str,
                         strategy_type: str, close_refs: list, regime_cfg: dict,
                         prepared_windows: Optional[set] = None):
    apply_live_scalar_stop_default(cfg, sc, platform, strategy_type, close_refs)
    resolved = {k: sc.get(k) for k in STOP_FIELD_KEYS}
    resolved["max_drawdown_pct"] = _live_max_drawdown_pct(cfg, sc, platform, strategy_type)
    resolved["trailing_stop_min_move_pct"] = sc.get("trailing_stop_min_move_pct")
    raw_leverage = sc.get("leverage")
    if strategy_type == "perps" and not ((_finite_number(raw_leverage) or 0) > 0):
        resolved["leverage"] = 1.0
        lev = {"status": "unverified", "source": "default", "value": 1.0}
    else:
        resolved["leverage"] = raw_leverage
        lev = leverage_evidence(raw_leverage, "config", True)
    kwargs, context = live_stop_engine_inputs(
        resolved, raw_fields=raw_fields, source=STOP_UNITS_LIVE_CONFIG, leverage=lev,
        extra_evidence={"atr_regime_window": _atr_window_evidence(
            sc, regime_cfg, prepared_windows)})
    kwargs["stop_platform"] = platform
    return kwargs, context


def live_stop_preflight(kwargs: dict, context, *, platform: str, strategy_type: str,
                        close_refs: list, regime_windows_spec, risk_per_trade_pct,
                        comparison_mode=None, consumer: str = "engine",
                        phase: str = "preflight", regime_labels=_LABELS_UNSET):
    preflight = build_stop_capability_context(
        platform=platform, strategy_type=strategy_type, close_refs=close_refs,
        fields=kwargs, regime_windows_spec=regime_windows_spec,
        risk_per_trade_pct=risk_per_trade_pct, capability_context=context,
        regime_labels=regime_labels)
    return validate_close_capabilities(
        close_refs=close_refs, comparison_mode=comparison_mode, platform=platform,
        strategy_type=strategy_type, consumer=consumer, phase=phase,
        capability_context=preflight)


def translate_live_stop_config(cfg: dict, sc: dict, raw_fields: dict, *, platform: str,
                               strategy_type: str, close_refs: list, regime_cfg: dict,
                               regime_windows_spec, risk_per_trade_pct,
                               comparison_mode=None, consumer: str = "engine",
                               phase: str = "preflight"):
    kwargs, context = live_stop_resolution(
        cfg, sc, raw_fields, platform=platform, strategy_type=strategy_type,
        close_refs=close_refs, regime_cfg=regime_cfg)
    validation = live_stop_preflight(
        kwargs, context, platform=platform, strategy_type=strategy_type,
        close_refs=close_refs, regime_windows_spec=regime_windows_spec,
        risk_per_trade_pct=risk_per_trade_pct, comparison_mode=comparison_mode,
        consumer=consumer, phase=phase)
    return kwargs, context, validation


def strategy_close_refs(sc: dict, label: str) -> list:
    close_refs = []
    single = sc.get("close_strategy")
    if isinstance(single, dict) and single.get("name"):
        close_refs.append({"name": single["name"], "params": dict(single.get("params") or {})})
        return close_refs
    legacy = sc.get("close_strategies", []) or []
    if len(legacy) > 1:
        raise ValueError(
            f"{label} has "
            f"{len(legacy)} close_strategies; the array model was "
            f"collapsed to a single close_strategy (#842). Keep one "
            f"profit-taking close and move risk backstops to "
            f"strategy-level stop fields."
        )
    for ref in legacy:
        if isinstance(ref, dict) and ref.get("name"):
            close_refs.append({"name": ref["name"], "params": dict(ref.get("params") or {})})
    return close_refs


def resolve_live_strategy_stops(cfg: dict, sc: dict, user_defaults: Optional[dict], *,
                                inject_user_defaults: bool, label: str,
                                prepared_windows: Optional[set] = None,
                                close_profile_selection: Optional[dict] = None) -> dict:
    raw_stop_fields = stop_raw_fields(sc)
    close_refs = strategy_close_refs(sc, label)
    close_profile = None
    if inject_user_defaults:
        for ref in close_refs:
            ref_name = str(ref.get("name") or "").strip().lower()
            ref_params = ref.get("params") or {}
            if (ref_name in _CLOSE_PROFILE_LEGACY_REGIME and ref_params.get("use_defaults") is True
                    and "tp_tiers" in ref_params):
                raise ValueError(f"{label}: close_strategy {ref_name} cannot combine use_defaults:true with "
                                 "explicit tiers (use_defaults is all-or-nothing)")
        close_profile = apply_close_profile(close_refs, sc, close_profile_selection, user_defaults)
        _apply_user_close_defaults(close_refs, user_defaults, sc)
    regime_cfg = cfg.get("regime") or {}
    if not isinstance(regime_cfg, dict):
        regime_cfg = {}
    platform = live_strategy_platform(sc)
    strategy_type = str(sc.get("type") or "perps")
    kwargs, context = live_stop_resolution(
        cfg, sc, raw_stop_fields, platform=platform, strategy_type=strategy_type,
        close_refs=close_refs, regime_cfg=regime_cfg,
        prepared_windows=prepared_windows)
    return {
        "raw_stop_fields": raw_stop_fields,
        "close_refs": close_refs,
        "regime_cfg": regime_cfg,
        "regime_windows_spec": _resolve_regime_windows_spec(regime_cfg),
        "platform": platform,
        "strategy_type": strategy_type,
        "stop_kwargs": kwargs,
        "stop_context": context,
        "close_profile": close_profile,
    }


def resolve_raw_config_stops(cfg: dict, strategy_id: str, label: str,
                             close_profile_coverage: bool = True) -> dict:
    cfg = _normalize_atr_regime_keys(cfg)
    user_defaults = _effective_user_close_defaults(cfg)
    _validate_user_close_defaults_regime_atr(user_defaults)
    selections = resolve_close_profile_selections(cfg, require_coverage=close_profile_coverage)
    for sc in cfg.get("strategies", []) or []:
        if sc.get("id") == strategy_id:
            return resolve_live_strategy_stops(
                cfg, sc, user_defaults, inject_user_defaults=True, label=label,
                close_profile_selection=selections.get(strategy_id))
    raise ValueError(f"{label}: no strategy with id={strategy_id!r}")


_UNIFIED_CLOSE_NAMES = (
    "tiered_tp_atr_regime",
    "tiered_tp_atr_live_regime",
    "tiered_tp_atr_live_regime_dynamic",
)
_MAX_AUTO_STOP_LOSS_PCT = 50.0


def _args_mode(args) -> str:
    if not isinstance(args, list):
        return ""
    for i, arg in enumerate(args):
        text = str(arg)
        if text.startswith("--mode="):
            return text.split("=", 1)[1]
        if text == "--mode" and i + 1 < len(args):
            return str(args[i + 1])
    return ""


def _is_live_args(args) -> bool:
    return _args_mode(args) == "live"


def resting_tp_trade_through_from_config(config_path: str, strategy_id: str) -> tuple:
    import json as _json
    with open(config_path) as fh:
        cfg = _json.load(fh)
    for sc in cfg.get("strategies", []) or []:
        if not isinstance(sc, dict) or sc.get("id") != strategy_id:
            continue
        live = _is_live_args(sc.get("args"))
        if "resting_tp_trade_through" not in sc:
            return False, live
        value = sc["resting_tp_trade_through"]
        if not isinstance(value, bool):
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} resting_tp_trade_through must be "
                f"the JSON literal true or false, got {_json.dumps(value)}")
        if value and live:
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} sets resting_tp_trade_through on a "
                "live strategy; the venue decides live fills, so the flag is paper-only "
                "(use --resting-tp-trade-through to model a live strategy)")
        return value, live
    raise ValueError(f"{config_path}: no strategy with id={strategy_id!r}")


def resolve_resting_tp_trade_through(*, cli: bool, config_path: Optional[str],
                                     strategy_id: str, mode: str, manifest: Optional[str]) -> bool:
    configured = False
    if config_path:
        configured, live = resting_tp_trade_through_from_config(config_path, strategy_id)
        if cli and not live and not configured:
            raise ValueError(
                f"--resting-tp-trade-through disagrees with paper strategy {strategy_id!r}, "
                "whose resting_tp_trade_through is false; a paper strategy's own flag owns "
                "the rule (set it in the config or drop the option)")
    enabled = bool(cli or configured)
    if not enabled:
        return False
    if mode != "single":
        raise ValueError("the resting take-profit trade-through rule needs --mode single")
    if not manifest:
        raise ValueError(
            "the resting take-profit trade-through rule needs --manifest: the tick grid "
            "comes from the manifest execution spec's size decimals, so without it the "
            "tick is unknown")
    return True


def _unified_regime_close(close_refs) -> bool:
    for ref in close_refs or []:
        if not isinstance(ref, dict):
            continue
        name = str(ref.get("name") or "").strip().lower()
        params = ref.get("params") or {}
        if name in _UNIFIED_CLOSE_NAMES and isinstance(params, dict) and "trend_regime" in params:
            return True
    return False


def _positive(value) -> float:
    try:
        number = float(value)
    except (TypeError, ValueError):
        return 0.0
    if number != number:
        return 0.0
    return number if number > 0 else 0.0


def refuse_live_isolated_bankruptcy(sc: dict, close_refs) -> None:
    """Mirror validateHLStopWithinBankruptcyBound. Paper, cross, and non-live skip."""
    if live_strategy_platform(sc) != "hyperliquid" or sc.get("type") != "perps":
        return
    if not _is_live_args(sc.get("args")):
        return
    if str(sc.get("margin_mode") or "").strip().lower() == "cross":
        return
    lev = _positive(sc.get("leverage")) or 1.0
    bound = 100.0 / lev
    unified = _unified_regime_close(close_refs)
    errs = []

    def report(field, pct):
        if pct <= 0 or pct < bound:
            return
        errs.append(
            f"{field} = {pct:g}% is at or beyond the isolated-margin bankruptcy "
            f"distance (100 / leverage = {bound:g}% at leverage {lev:g})")

    if not unified:
        if sc.get("stop_loss_pct") is not None:
            report("stop_loss_pct", _positive(sc.get("stop_loss_pct")))
        margin_pct = _positive(sc.get("stop_loss_margin_pct"))
        if margin_pct > 0:
            report("derived stop-loss price %% (stop_loss_margin_pct / leverage)", margin_pct / lev)
    drawdown_fallback = (
        not unified
        and _positive(sc.get("trailing_stop_atr_mult")) <= 0
        and _positive(sc.get("stop_loss_atr_mult")) <= 0
        and not sc.get("stop_loss_atr_mult_regime")
        and not sc.get("trailing_stop_atr_mult_regime")
        and sc.get("trailing_stop_pct") is None
        and sc.get("stop_loss_pct") is None
        and sc.get("stop_loss_margin_pct") is None
        and _positive(sc.get("max_drawdown_pct")) > 0
    )
    if drawdown_fallback:
        fallback = _positive(sc.get("max_drawdown_pct"))
        if fallback > _MAX_AUTO_STOP_LOSS_PCT:
            fallback = _MAX_AUTO_STOP_LOSS_PCT
        report("max_drawdown_pct", fallback)
    if errs:
        raise ValueError("; ".join(errs))


def shared_wallet_pool(cfg: dict) -> tuple:
    """Mirror validateConfiguredSharedWalletPools. Returns (pooled ids, errors)."""
    groups = {}
    for sc in cfg.get("strategies") or []:
        if not isinstance(sc, dict):
            continue
        platform = live_strategy_platform(sc)
        if platform not in ("hyperliquid", "okx") or sc.get("type") != "perps":
            continue
        if not _is_live_args(sc.get("args")):
            continue
        groups.setdefault(platform, []).append(sc)
    pooled = set()
    errs = []
    for platform, members in groups.items():
        if len(members) < 2:
            continue
        if not any(_positive(sc.get("capital")) == 0 and _positive(sc.get("capital_pct")) == 0
                   for sc in members):
            continue
        for sc in members:
            sid = sc.get("id")
            if _positive(sc.get("capital")) != 0 or _positive(sc.get("capital_pct")) != 0:
                errs.append(
                    f"shared-wallet pool {platform}/perps: strategy[{sid}] uses a virtual "
                    "capital allocation; every member must omit capital and capital_pct")
                continue
            pooled.add(sid)
            if _positive(sc.get("margin_per_trade_usd")) <= 0:
                errs.append(
                    f"strategy[{sid}]: shared-wallet pool members require positive "
                    "margin_per_trade_usd as the per-open hard cap")
            if _positive(sc.get("initial_capital")) != 0:
                errs.append(
                    f"strategy[{sid}]: initial_capital is not supported in shared-wallet pool mode")
            if _positive(sc.get("risk_per_trade_pct")) > 0:
                errs.append(
                    f"strategy[{sid}]: risk_per_trade_pct requires a per-strategy capital "
                    "denominator and is not supported in shared-wallet pool mode")
    return pooled, errs


def resolve_perps_sizing(cfg: dict, sc: dict) -> Optional[dict]:
    """Live sizing contract for a Hyperliquid perps --config strategy. None otherwise."""
    if live_strategy_platform(sc) != "hyperliquid" or sc.get("type") != "perps":
        return None
    pooled, errs = shared_wallet_pool(cfg)
    sid = sc.get("id")
    own = [e for e in errs if f"strategy[{sid}]" in e or f"[{sid}]" in e]
    if own:
        raise ValueError("; ".join(own))
    exchange = _positive(sc.get("leverage")) or 1.0
    sizing = _positive(sc.get("sizing_leverage")) or exchange
    margin = _positive(sc.get("margin_per_trade_usd"))
    mode = str(sc.get("margin_mode") or "isolated").strip().lower() or "isolated"
    budget = "shared_wallet_pool" if sid in pooled else "strategy_cash"
    raw = {
        "exchange_leverage": exchange,
        "sizing_leverage": sizing,
        "margin_per_trade_usd": margin if margin > 0 else None,
        "margin_mode": mode,
        "budget_source": budget,
        "pool_evidence": "unverified" if budget == "shared_wallet_pool" else "verified",
        "provenance": "load_strategy_config",
    }
    from backtester import normalize_perps_sizing
    return normalize_perps_sizing(raw, exchange)


def load_strategy_config(config_path: str, strategy_id: str,
                         inject_user_defaults: bool = False,
                         include_promotion_baseline: bool = False,
                         comparison_mode: Optional[str] = None) -> dict:
    import json as _json
    with open(config_path) as fh:
        raw = _json.load(fh)
    return load_strategy_config_data(
        raw, config_path, strategy_id,
        inject_user_defaults=inject_user_defaults,
        include_promotion_baseline=include_promotion_baseline,
        comparison_mode=comparison_mode)


def load_strategy_config_data(raw_cfg: dict, config_path: str, strategy_id: str,
                              inject_user_defaults: bool = False,
                              include_promotion_baseline: bool = False,
                              comparison_mode: Optional[str] = None) -> dict:
    if not isinstance(raw_cfg, dict):
        raise ValueError(f"{config_path}: config root must be a JSON object")
    cfg = _normalize_atr_regime_keys(deepcopy(raw_cfg))
    user_defaults = _effective_user_close_defaults(cfg)
    _validate_user_close_defaults_regime_atr(user_defaults)
    close_profile_selections = (resolve_close_profile_selections(cfg)
                                if inject_user_defaults else {})
    version = int(cfg.get("config_version", 0) or 0)
    if version < 15:
        raise ValueError(
            f"{config_path}: config_version={version} predates the v15 "
            f"close-param canonicalization (tiers->tp_tiers, atr/multiple/"
            f"fraction->atr_multiple/close_fraction). The backtest close "
            f"evaluators read only the canonical runtime keys, so a pre-v15 "
            f"config's legacy close params would silently no-op (diverging from "
            f"live, which canonicalizes on read). Run go-trader once against "
            f"this file to migrate it, then retry."
        )
    for sc in cfg.get("strategies", []) or []:
        if sc.get("id") != strategy_id:
            continue
        configured_regime = cfg.get("regime") if isinstance(cfg.get("regime"), dict) else {}
        _resolve_config_regime_spans(cfg, sc, f"{config_path}: strategy {strategy_id!r}")
        promotion_baseline = (
            _capture_promotion_baseline(cfg, sc)
            if include_promotion_baseline else None
        )
        open_ref = sc.get("open_strategy")
        if not isinstance(open_ref, dict):
            open_ref = {}
        open_name = str(open_ref.get("name") or "").strip()
        if not open_name:
            args_list = sc.get("args")
            if isinstance(args_list, list) and args_list:
                open_name = str(args_list[0] or "").strip()
        if not open_name:
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} has neither "
                f"open_strategy.name nor a positional args[0] strategy arg to "
                f"resolve the open strategy from."
            )
        regime_cfg = cfg.get("regime") or {}
        if not isinstance(regime_cfg, dict):
            regime_cfg = {}
        regime_timeframe = str(regime_cfg.get("timeframe") or "").strip().lower() or None
        regime_directional_policy = sc.get("regime_directional_policy")
        if regime_directional_policy and not regime_cfg.get("enabled"):
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} uses "
                f"regime_directional_policy, which requires regime.enabled=true "
                f"for backtest/live parity."
            )
        if sc.get("regime_window_divergence"):
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} uses "
                f"regime_window_divergence, which is HL-live-only in this "
                f"release (backtester parity deferred — see #907). Use the "
                f"static `direction` / `invert_signal` fields for backtesting."
            )
        hedge_cfg = sc.get("hedge")
        if isinstance(hedge_cfg, dict) and hedge_cfg.get("enabled"):
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} configures a correlated "
                f"hedge leg (hedge block on {hedge_cfg.get('symbol')!r}), which is "
                f"HL-live-only in phase 1 (#1159). The backtester models a single "
                f"instrument and would silently drop the hedge's PnL, fees and "
                f"slippage — reporting the unhedged primary as if it were the "
                f"strategy. Set hedge.enabled=false (or remove the block) to "
                f"backtest the primary leg alone."
            )
        from regime_label_columns import (prepared_window_keys,
                                          resolve_feature_windows)
        label_plan = resolve_feature_windows(
            sc, regime_cfg, label=f"{config_path}: strategy {strategy_id!r}")
        prepared = prepared_window_keys(label_plan) if regime_cfg.get("enabled") else None
        side_errs = regime_side_config_errors(
            {**sc, "platform": live_strategy_platform(sc), "type": str(sc.get("type") or "")},
            regime_cfg,
            directional_labels=(label_plan["vocabularies"]["directional"]
                                if regime_cfg.get("enabled") else None))
        if side_errs:
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} " + "; ".join(side_errs))
        stops = resolve_live_strategy_stops(
            cfg, sc, user_defaults, inject_user_defaults=inject_user_defaults,
            label=f"{config_path}: strategy {strategy_id!r}",
            prepared_windows=prepared,
            close_profile_selection=close_profile_selections.get(strategy_id))
        close_refs = stops["close_refs"]
        stop_kwargs = stops["stop_kwargs"]
        stop_context = stops["stop_context"]
        direction = _effective_direction(sc)
        invert_signal = bool(sc.get("invert_signal"))
        strategy_type = stops["strategy_type"]
        try:
            close_validation = live_stop_preflight(
                stop_kwargs, stop_context,
                platform=stops["platform"],
                strategy_type=strategy_type,
                close_refs=close_refs,
                regime_windows_spec=stops["regime_windows_spec"],
                risk_per_trade_pct=sc.get("risk_per_trade_pct"),
                comparison_mode=comparison_mode,
                regime_labels=(label_plan["parser_labels"]["atr"]
                               if regime_cfg.get("enabled") else _LABELS_UNSET),
            )
        except CloseCapabilityError as exc:
            raise exc.with_context(
                f"{config_path}: strategy {strategy_id!r}") from exc
        if invert_signal and strategy_type not in ("perps", "manual"):
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} sets invert_signal "
                f"on type={strategy_type!r}, but invert_signal is HL-perps/"
                f"manual-only (the live daemon rejects this config at startup — "
                f"config.go). Remove invert_signal or backtest a perps/manual "
                f"strategy."
            )
        if not close_refs and direction == "both":
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} has "
                f"direction='both' but no close_strategy. The backtester's "
                f"plain signal path runs one leg at a time (long/flat, or "
                f"short/flat under direction='short'), so the short side of a "
                f"'both' config would be silently dropped. Add a "
                f"close_strategy (the open/close engine models both sides) or "
                f"backtest each leg separately."
            )
        profile_allocation = None
        pal = sc.get("regime_profile_allocation")
        if pal:
            window = str(pal.get("window") or "").strip()
            regime_cfg = cfg.get("regime") or {}
            windows = regime_cfg.get("windows") or {}
            spec = windows.get(window)
            if not regime_cfg.get("enabled"):
                raise ValueError(
                    f"{config_path}: strategy {strategy_id!r} uses "
                    f"regime_profile_allocation but regime.enabled is not true."
                )
            if spec is None:
                raise ValueError(
                    f"{config_path}: regime_profile_allocation.window={window!r} "
                    f"not found in regime.windows (have: {sorted(windows)})."
                )
            profile_allocation = {
                "window": window,
                "window_spec": _normalize_regime_window_spec(spec),
                "profiles": dict(pal.get("profiles") or {}),
                "param_sets": {
                    k: dict(v or {}) for k, v in (pal.get("param_sets") or {}).items()
                },
                "confirm_bars": int(pal.get("confirm_bars") or 0),
                "initial_profile": str(pal.get("initial_profile") or "").strip(),
            }
        allowed_regimes = sc.get("allowed_regimes") or None
        _per_raw = str(sc.get("regime_gate_on_failure") or "").strip().lower()
        try:
            _global_gate = normalize_regime_gate_on_failure(
                regime_cfg.get("gate_on_failure")
            )
        except ValueError as exc:
            raise ValueError(f"{config_path}: {exc}") from exc
        try:
            regime_gate_on_failure = (
                normalize_regime_gate_on_failure(_per_raw)
                if _per_raw
                else _global_gate
            )
        except ValueError as exc:
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} {exc}"
            ) from exc
        if allowed_regimes and regime_cfg.get("enabled"):
            vocab_err = allowed_regimes_vocabulary_error(
                allowed_regimes,
                label_plan["classifiers"]["gate"],
                label_plan["windows"]["gate"],
            )
            if vocab_err:
                raise ValueError(
                    f"{config_path}: strategy {strategy_id!r} {vocab_err}")
        hurst_gate_cfg = sc.get("hurst_gate")
        if isinstance(hurst_gate_cfg, dict) and hurst_gate_cfg.get("enabled"):
            hurst_gate_cfg = _resolve_backtestable_hurst_gate(
                hurst_gate_cfg, sc, regime_cfg, strategy_id, config_path
            )
        else:
            hurst_gate_cfg = None
        try:
            _global_atr = normalize_atr_method(cfg.get("atr_method"))
        except ValueError as exc:
            raise ValueError(f"{config_path}: {exc}") from exc
        _per_atr_raw = str(sc.get("atr_method") or "").strip().lower()
        try:
            atr_method = (
                normalize_atr_method(_per_atr_raw) if _per_atr_raw else _global_atr
            )
        except ValueError as exc:
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} {exc}"
            ) from exc
        risk_per_trade_pct = sc.get("risk_per_trade_pct")
        if risk_per_trade_pct is not None:
            if sc.get("sizing_leverage"):
                raise ValueError(
                    f"{config_path}: strategy {strategy_id!r} combines "
                    f"risk_per_trade_pct with sizing_leverage — mutually "
                    f"exclusive sizing modes (the live daemon rejects this "
                    f"config at startup; #1268)."
                )
            if sc.get("margin_per_trade_usd") is not None:
                raise ValueError(
                    f"{config_path}: strategy {strategy_id!r} combines "
                    f"risk_per_trade_pct with margin_per_trade_usd — mutually "
                    f"exclusive sizing modes (the live daemon rejects this "
                    f"config at startup; #1268)."
                )
            if sc.get("allow_scale_in"):
                raise ValueError(
                    f"{config_path}: strategy {strategy_id!r} combines "
                    f"risk_per_trade_pct with allow_scale_in — the live "
                    f"daemon rejects this config at startup (#1268: add legs "
                    f"re-size off frozen SL geometry, breaking the "
                    f"constant-dollar-risk invariant)."
                )
        cfg_args = sc.get("args") or []
        allow_scale_in = bool(sc.get("allow_scale_in"))
        scale_in_cfg = sc.get("scale_in")
        if allow_scale_in:
            platform_cfg = str(sc.get("platform") or "").strip().lower()
            if strategy_type not in ("perps", "manual"):
                raise ValueError(
                    f"{config_path}: strategy {strategy_id!r} sets "
                    f"allow_scale_in on type={strategy_type!r}, but scale-in "
                    f"is perps/manual-only (the live daemon rejects this "
                    f"config at startup; #873)."
                )
            if platform_cfg != "hyperliquid":
                raise ValueError(
                    f"{config_path}: strategy {strategy_id!r} sets "
                    f"allow_scale_in on platform={platform_cfg!r}, but "
                    f"scale-in is hyperliquid-only (the live daemon rejects "
                    f"this config at startup; #873)."
                )
            _is_live_args = False
            for _ai, _arg in enumerate(cfg_args):
                if _arg == "--mode=live" or (
                    _arg == "--mode"
                    and _ai + 1 < len(cfg_args)
                    and cfg_args[_ai + 1] == "live"
                ):
                    _is_live_args = True
                    break
            if strategy_type == "perps" and _is_live_args:
                _has_trailing = (
                    (sc.get("trailing_stop_pct") or 0) > 0
                    or (sc.get("trailing_stop_atr_mult") or 0) > 0
                    or bool(sc.get(_V19_TRAIL_STOP_KEY))
                    or (str((sc.get("close_strategy") or {}).get("name") or "")
                        .strip().lower()
                        in ("trailing_tp_ratchet", "trailing_tp_ratchet_regime"))
                )
                _has_static_scalar_sl = (
                    (sc.get("stop_loss_pct") or 0) > 0
                    or (sc.get("stop_loss_margin_pct") or 0) > 0
                )
                if not _has_trailing and _has_static_scalar_sl:
                    raise ValueError(
                        f"{config_path}: strategy {strategy_id!r} sets "
                        f"allow_scale_in on live perps with a static scalar "
                        f"stop (stop_loss_pct/stop_loss_margin_pct), which "
                        f"the live scale-in resize path cannot grow — the "
                        f"live daemon rejects this config at startup (#873). "
                        f"Use stop_loss_atr_mult, {_V19_STOP_LOSS_KEY}, or a "
                        f"trailing stop."
                    )
        elif scale_in_cfg:
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} has a scale_in "
                f"block but allow_scale_in is false — enable allow_scale_in "
                f"or remove the block (the live daemon rejects this config "
                f"at startup; #873)."
            )
        cert_symbol = str(cfg_args[1]) if len(cfg_args) > 1 else ""
        cert_timeframe = regime_timeframe or (str(cfg_args[2]) if len(cfg_args) > 2 else "")
        regime_directional_certified = False
        regime_directional_certified_states = None
        if regime_directional_policy and cert_symbol and cert_timeframe:
            _certs = load_certifications()
            _clf = config_directional_classifier(regime_cfg, sc)
            _identity = directional_cert_identity(sc, configured_regime) or {}
            regime_directional_certified_states = certified_states(
                _certs, cert_symbol, cert_timeframe, _clf,
                window=_identity.get("window") or "",
                require_window=bool(_identity.get("require_window")),
            )
            regime_directional_certified = regime_directional_certified_states is not None
        regime_side = bool(sc.get("regime_side"))
        if regime_side and not close_refs:
            raise ValueError(
                f"{config_path}: strategy {strategy_id!r} regime_side requires an explicit "
                f"close_strategy after defaults resolve")
        regime_side_certification = (
            regime_side_certification_context(sc, configured_regime, live=_args_mode(cfg_args) == "live")
            if regime_side else None)
        refuse_live_isolated_bankruptcy(sc, close_refs)
        perps_sizing = resolve_perps_sizing(cfg, sc)
        out = {
            "open_strategy": {
                "name": open_name,
                "params": dict(open_ref.get("params") or {}),
            },
            "close_strategies": close_refs,
            **stop_kwargs,
            "capability_context": stop_context,
            "strategy_type": strategy_type,
            "direction": direction,
            "invert_signal": invert_signal,
            "regime_directional_policy": regime_directional_policy,
            "regime_directional_certified": regime_directional_certified,
            "regime_directional_certified_states": regime_directional_certified_states,
            "regime_side": regime_side,
            "allow_uncertified_regime_side": bool(sc.get("allow_uncertified_regime_side")),
            "regime_side_certification": regime_side_certification,
            "regime_enabled": bool(regime_cfg.get("enabled")),
            "regime_period": int(regime_cfg.get("period", 14) or 14),
            "regime_adx_threshold": float(regime_cfg.get("adx_threshold", 20.0) or 20.0),
            "regime_timeframe": regime_timeframe,
            "regime_windows_spec": _resolve_regime_windows_spec(regime_cfg),
            "regime_label_windows": label_plan if regime_cfg.get("enabled") else None,
            "allowed_regimes": allowed_regimes,
            "regime_gate_on_failure": regime_gate_on_failure,
            "hurst_gate": hurst_gate_cfg,
            "profile_allocation": profile_allocation,
            "risk_per_trade_pct": risk_per_trade_pct,
            "allow_scale_in": allow_scale_in,
            "scale_in": dict(scale_in_cfg) if scale_in_cfg else None,
            "atr_method": atr_method,
            "platform": live_strategy_platform(sc),
            "comparison_mode": close_validation.mode,
            "perps_sizing": perps_sizing,
        }
        if sc.get("live_atr_stop") is not None:
            out["live_atr_stop"] = deepcopy(sc.get("live_atr_stop"))
        if include_promotion_baseline:
            out["promotion_baseline"] = promotion_baseline
        return out
    raise ValueError(
        f"{config_path}: no strategy with id={strategy_id!r}. "
        f"Available: {[s.get('id') for s in cfg.get('strategies', []) or []]}"
    )


def run_single_backtest(
    strategy_name: str = "sma_crossover",
    symbol: str = "BTC/USDT",
    timeframe: str = "1d",
    since: str = "2022-01-01",
    capital: float = 1000.0,
    params: dict = None,
    registry: str = "spot",
    platform: str = "binanceus",
    htf_filter: bool = False,
    close_strategies: Optional[List[dict]] = None,
    regime_enabled: bool = False,
    regime_period: int = 14,
    regime_adx_threshold: float = 20.0,
    regime_timeframe: Optional[str] = None,
    regime_windows_spec: Optional[dict] = None,
    hurst_gate: Optional[dict] = None,
    allowed_regimes: Optional[List[str]] = None,
    regime_gate_on_failure: str = "open",
    stop_loss_atr_mult: Optional[float] = None,
    stop_loss_pct: Optional[float] = None,
    stop_loss_margin_pct: Optional[float] = None,
    trailing_stop_atr_mult: Optional[float] = None,
    trailing_stop_pct: Optional[float] = None,
    stop_loss_atr_mult_regime: Optional[dict] = None,
    trailing_stop_atr_mult_regime: Optional[dict] = None,
    strategy_type: str = "perps",
    direction: Optional[str] = None,
    invert_signal: bool = False,
    regime_directional_policy: Optional[dict] = None,
    regime_directional_certified: Optional[bool] = None,
    regime_directional_certified_states: Optional[dict] = None,
    directional_cert_path: Optional[str] = None,
    profile_allocation: Optional[dict] = None,
    intrabar_resolution: str = "ohlc_walk",
    risk_per_trade_pct: Optional[float] = None,
    allow_scale_in: bool = False,
    scale_in: Optional[dict] = None,
    atr_method: str = "simple",
    manifest_path: Optional[str] = None,
    manifest_dataset: Optional[str] = None,
    manifest_window: Optional[str] = None,
    cost_multiplier: float = 1.0,
    comparison_mode: Optional[str] = None,
    leverage: Optional[float] = None,
    max_drawdown_pct: Optional[float] = None,
    trailing_stop_min_move_pct: Optional[float] = None,
    stop_platform: Optional[str] = None,
    capability_context: Optional[CapabilityContext] = None,
    funding_mode: str = "charge",
    perps_sizing: Optional[dict] = None,
    liquidation_model: str = "none",
    venue_margin: Optional[dict] = None,
    regime_label_plan: Optional[dict] = None,
    resting_tp_trade_through: bool = False,
    regime_side: bool = False,
    allow_uncertified_regime_side: bool = False,
    regime_side_certification: Optional[dict] = None,
    okx_instrument: Optional[dict] = None,
    live_atr_stop: Optional[dict] = None,
    okx_marks: Optional[dict] = None,
) -> Optional[dict]:
    if strategy_name in BOOK_INPUT_STRATEGIES:
        try:
            refuse_book_input_strategy(strategy_name, "run_backtest.py single runs (cached or --manifest)")
        except ValueError as exc:
            raise SystemExit(str(exc))
    if resting_tp_trade_through and not manifest_path:
        raise SystemExit(
            "the resting take-profit trade-through rule needs --manifest (the tick grid "
            "comes from the manifest execution spec)")
    if regime_side and not (regime_enabled and regime_label_plan):
        raise SystemExit(
            "regime_side needs the live config's regime label plan (use --config); the side "
            "is read from the directional window column, never the primary label")
    manifest = None
    manifest_dataset_entry = None
    if manifest_path:
        import offline_manifest as om
        unsupported = [
            label for label, active in (
                ("--htf-filter", htf_filter),
                ("a regime timeframe override", bool(regime_timeframe)),
                ("profile allocation", bool(profile_allocation)),
                ("funding-input strategies other than the frozen funding_skew entry input",
                 strategy_name in FUNDING_COLUMN_STRATEGIES and strategy_name not in om.FUNDING_ENTRY_INPUT_STRATEGIES),
                ("scale-in", allow_scale_in),
                ("no close strategy (the execution spec needs the open/close engine)",
                 not close_strategies),
            ) if active
        ]
        if unsupported:
            raise SystemExit(f"--manifest does not support: {', '.join(unsupported)}")
        if strategy_name in LEADER_INPUT_STRATEGIES and profile_allocation:
            raise SystemExit(f"{strategy_name}: profile allocation does not attach the BTC leader series")
        if not manifest_dataset or not manifest_window:
            raise SystemExit("--manifest needs --manifest-dataset and --manifest-window")
        try:
            manifest = om.load_manifest(manifest_path)
            manifest_dataset_entry = om.dataset_by_key(manifest, manifest_dataset)
        except om.ManifestError as exc:
            raise SystemExit(f"manifest error: {exc}")
        if strategy_name in OBSERVATION_INPUT_STRATEGIES and manifest_dataset_entry.get("open_interest") is None:
            raise SystemExit(f"--manifest: {strategy_name} reads open interest as an entry input; dataset "
                             f"{manifest_dataset} attaches no open_interest series (schema {om.SCHEMA_V2})")
        if strategy_name in TRADE_FLOW_INPUT_STRATEGIES and manifest_dataset_entry.get("trade_flow") is None:
            raise SystemExit(f"--manifest: {strategy_name} reads recorded trade flow as an entry input; dataset "
                             f"{manifest_dataset} attaches no trade_flow series (schema {om.SCHEMA_V3})")
        if strategy_name in HTF_CANDLE_INPUT_STRATEGIES and manifest_dataset_entry.get("htf_candles") is None:
            raise SystemExit(f"--manifest: {strategy_name} reads pinned one-hour candles as an entry input; dataset "
                             f"{manifest_dataset} attaches no htf_candles series (schema {om.SCHEMA_V7})")
        if strategy_name in VOLUME_PROFILE_INPUT_STRATEGIES and manifest_dataset_entry.get("volume_profile") is None:
            raise SystemExit(f"--manifest: {strategy_name} reads executed-trade volume profiles as an entry input; dataset "
                             f"{manifest_dataset} attaches no volume_profile series (schema {om.SCHEMA_V5})")
        if strategy_name in PREMIUM_INPUT_STRATEGIES and manifest_dataset_entry.get("perp_premium") is None:
            raise SystemExit(f"--manifest: {strategy_name} reads recorded quote/oracle premium samples as an entry input; "
                             f"dataset {manifest_dataset} attaches no perp_premium series (schema {om.SCHEMA_V6})")
        if strategy_name in FUNDING_COLUMN_STRATEGIES and not manifest.get("funding_entry_input"):
            raise SystemExit(f"--manifest: {strategy_name} reads funding as an entry input; this manifest attaches funding "
                             f"only as a cost (declare funding_entry_input: true in schema {om.SCHEMA_V6})")
        if manifest_window not in manifest["windows"]:
            raise SystemExit(f"manifest error: unknown window {manifest_window!r}; "
                             f"known: {sorted(manifest['windows'])}")
        symbol = manifest_dataset_entry["symbol"]
        timeframe = manifest["interval"]
        platform = manifest["venue"]
        since = manifest["windows"][manifest_window]["start"]
    elif strategy_name in OBSERVATION_INPUT_STRATEGIES:
        raise SystemExit(f"{strategy_name} reads recorded open interest; run it only with --manifest "
                         f"(schema {'offline_candle_manifest/v2'}) on a dataset that attaches an open_interest series")
    elif strategy_name in TRADE_FLOW_INPUT_STRATEGIES:
        raise SystemExit(f"{strategy_name} reads recorded trade flow; run it only with --manifest "
                         f"(schema {'offline_candle_manifest/v3'}) on a dataset that attaches a trade_flow series")
    elif strategy_name in VOLUME_PROFILE_INPUT_STRATEGIES:
        raise SystemExit(f"{strategy_name} reads executed-trade volume profiles; run it only with --manifest "
                         f"(schema {'offline_candle_manifest/v5'}) on a dataset that attaches a volume_profile series")
    elif strategy_name in PREMIUM_INPUT_STRATEGIES:
        raise SystemExit(f"{strategy_name} reads recorded quote/oracle premium samples; run it only with --manifest "
                         f"(schema {'offline_candle_manifest/v6'}) on a dataset that attaches a perp_premium series")
    elif manifest_dataset or manifest_window:
        raise SystemExit("--manifest-dataset and --manifest-window need --manifest")
    elif cost_multiplier != 1.0:
        raise SystemExit("--cost-multiplier needs --manifest")
    validate_close_capabilities(
        close_refs=close_strategies,
        comparison_mode=comparison_mode,
        platform=platform,
        strategy_type=strategy_type,
        phase="preflight",
    )
    reg = load_registry(registry)
    refuse_quote_capability(reg, strategy_name)
    strat = reg.STRATEGY_REGISTRY.get(strategy_name)
    if not strat:
        print(f"Unknown strategy '{strategy_name}' in '{registry}' registry")
        print(f"Available: {reg.list_strategies()}")
        return None

    try:
        params = bind_fixed_interval_params(strat["default_params"], params, timeframe)
    except ValueError as exc:
        raise SystemExit(f"{strategy_name}: {exc}")
    strat_params = params or strat["default_params"]
    print(f"\n▶ Strategy: {strat['description']}")
    print(f"  Params: {strat_params}")
    print(f"  Symbol: {symbol} | Timeframe: {timeframe} | Since: {since}")
    if close_strategies:
        print(f"  Close strategies: {[r.get('name') for r in close_strategies]}")

    window_spec = None
    execution_spec = None
    observation_params = {}
    if manifest is not None:
        import offline_manifest as om
        try:
            df, window_spec, candle_cov = om.window_frame(
                manifest, manifest_dataset_entry, manifest_window)
            df, funding_cov = om.attach_funding_cost(
                df, manifest_dataset_entry, window_spec)
            if strategy_name in FUNDING_COLUMN_STRATEGIES:
                df, entry_cov = om.attach_funding_entry_input(df, manifest_dataset_entry, window_spec)
                print(f"  Funding entry input: {entry_cov}")
            if strategy_name in PREMIUM_INPUT_STRATEGIES:
                prem_obs, prem_cov = om.attach_perp_premium(
                    manifest, manifest_dataset_entry, window_spec)
                observation_params = {"premium_observations": prem_obs}
                print(f"  Premium coverage: {prem_cov}")
            if strategy_name in OBSERVATION_INPUT_STRATEGIES:
                oi_obs, oi_cov = om.attach_open_interest(
                    manifest, manifest_dataset_entry, window_spec)
                observation_params = {"open_interest_observations": oi_obs}
                print(f"  Open-interest coverage: {oi_cov}")
            if strategy_name in TRADE_FLOW_INPUT_STRATEGIES:
                flow_obs, flow_cov = om.attach_trade_flow(
                    manifest, manifest_dataset_entry, window_spec)
                observation_params = {"trade_flow_observations": flow_obs}
                print(f"  Trade-flow coverage: {flow_cov}")
            if strategy_name in HTF_CANDLE_INPUT_STRATEGIES:
                htf_obs, htf_cov = om.attach_htf_candles(
                    manifest, manifest_dataset_entry, window_spec, int(df["timestamp"].iloc[0]))
                observation_params = {**observation_params, "htf_candles": htf_obs}
                print(f"  HTF candle coverage: {htf_cov}")
            if strategy_name in VOLUME_PROFILE_INPUT_STRATEGIES:
                profile_obs, profile_cov = om.attach_volume_profile(
                    manifest, manifest_dataset_entry, window_spec)
                observation_params = {"volume_profile_observations": profile_obs}
                print(f"  Volume-profile coverage: {profile_cov}")
            if strategy_name in MACRO_EVENT_INPUT_STRATEGIES:
                observation_params, macro_cov = attach_macro_event_inputs(
                    strat_params, symbol, manifest, manifest_dataset_entry, window_spec)
                print(f"  Macro-event coverage: {macro_cov}")
            if strategy_name in LEADER_INPUT_STRATEGIES:
                observation_params, leader_info = manifest_leader_params(
                    manifest, manifest_window, df, symbol)
                print(f"  Leader input: {json.dumps(leader_info, sort_keys=True, default=str)}")
        except om.ManifestError as exc:
            raise SystemExit(f"manifest error: {exc}")
        execution_spec = om.execution_spec(manifest, manifest_dataset_entry, cost_multiplier)
        print(f"  Manifest: {manifest['study']} ({manifest['provenance']['kind']}: "
              f"{manifest['provenance']['label']}) window {manifest_window} "
              f"[{window_spec['start']}, {window_spec['end']})")
        print(f"  Candle coverage: {candle_cov}")
        print(f"  Funding coverage: {funding_cov}")
        print(f"  Execution spec: {execution_spec}")
    else:
        df = load_cached_data(symbol, timeframe, start_date=since)
        if df.empty:
            print("No data available!")
            return None
        df = _attach_funding_if_needed(
            df, strategy_name, symbol, since,
            platform=platform, strategy_type=strategy_type,
            mode=funding_mode, timeframe=timeframe,
        )
        if strategy_name in MACRO_EVENT_INPUT_STRATEGIES:
            try:
                observation_params, macro_info = attach_macro_event_inputs(strat_params, symbol)
            except ValueError as exc:
                raise SystemExit(str(exc))
            print(f"  Macro-event inputs: {macro_info}")
        if strategy_name in LEADER_INPUT_STRATEGIES:
            if profile_allocation:
                raise SystemExit(f"{strategy_name}: profile allocation does not attach the BTC leader series")
            try:
                observation_params, leader_info = cached_leader_params(df, symbol, timeframe, since)
            except LeaderDataUnavailable as exc:
                raise SystemExit(f"{strategy_name}: {exc}")
            print(f"  Leader input: {json.dumps(leader_info, sort_keys=True, default=str)}")

    print(f"  Data: {len(df)} candles from {df.index[0]} to {df.index[-1]}")

    if profile_allocation:
        param_sets = profile_allocation["param_sets"]
        names = sorted(param_sets)
        df_signals = None
        for p in names:
            p_params = {**(strat_params or {}), **(param_sets[p] or {})}
            res = reg.apply_strategy(strategy_name, df, p_params)
            if df_signals is None:
                df_signals = res.copy()
                df_signals["signal__" + p] = df_signals.pop("signal")
            else:
                df_signals["signal__" + p] = res["signal"].values
        if close_strategies:
            df_signals = ensure_atr_indicator(df_signals, method=atr_method)
        profile_labels = _profile_label_series(
            df_signals,
            symbol,
            timeframe,
            regime_timeframe,
            since,
            profile_allocation["window_spec"],
            metadata=True,
        )
        if profile_labels is None:
            return None
        df_signals["_profile_label"] = profile_labels["regime"].values
        for field in ("ready", "bars", "need"):
            df_signals["_profile_label_" + field] = profile_labels["regime_" + field].values
        print(f"  Profile allocation: window={profile_allocation['window']} "
              f"profiles={names} confirm_bars={profile_allocation['confirm_bars']}")
    else:
        df_signals = reg.apply_strategy(strategy_name, df, {**(strat_params or {}), **observation_params}
                                        if observation_params else strat_params)

        if close_strategies:
            df_signals = ensure_atr_indicator(df_signals, method=atr_method)

    if htf_filter and regime_side:
        df_signals = df_signals.copy()
        df_signals["htf_trend"] = _htf_trend_series(symbol, timeframe, df_signals.index).values
        print(f"  HTF filter: applied to the regime_side mapped side (HTF={get_default_htf(timeframe)})")
    elif htf_filter:
        df_signals = _apply_htf_filter_to_df(df_signals, symbol, timeframe)
        print(f"  HTF filter: applied (HTF={get_default_htf(timeframe)})")

    label_columns = None
    if regime_enabled and regime_label_plan:
        from regime_label_columns import (attach_regime_label_columns,
                                          feature_label_kwargs)
        regime_frame = None
        regime_tf = str(regime_timeframe or "").strip().lower()
        trade_tf = str(timeframe or "").strip().lower()
        if regime_tf and regime_tf != trade_tf:
            regime_frame = load_cached_data(symbol, regime_tf, start_date=since)
            if regime_frame.empty:
                print(f"No regime data available for {symbol} {regime_tf}")
                return None
        df_signals, label_columns = attach_regime_label_columns(
            df_signals, regime_label_plan,
            regime_frame=regime_frame if regime_frame is not None else None)
    elif regime_enabled:
        df_signals = _apply_regime_timeframe_override(
            df_signals,
            symbol,
            timeframe,
            regime_timeframe,
            since,
            regime_period=regime_period,
            regime_adx_threshold=regime_adx_threshold,
            regime_windows_spec=regime_windows_spec,
        )
        if df_signals is None:
            return None

    indicator_frame = None
    if window_spec is not None:
        import offline_manifest as om
        if regime_enabled and "regime" not in df_signals.columns:
            ensure_regime_columns(
                df_signals,
                period=regime_period,
                adx_threshold=regime_adx_threshold,
                windows_spec=regime_windows_spec,
            )
        indicator_frame = df_signals
        df_signals = om.slice_window(df_signals, window_spec)
        print(f"  Scored window: {len(df_signals)} candles from {df_signals.index[0]} "
              f"to {df_signals.index[-1]} (warm-up bars excluded)")

    if (regime_directional_policy and regime_directional_certified_states is None
            and regime_directional_certified is None):
        certs = load_certifications(directional_cert_path)
        clf = backtest_classifier(regime_windows_spec)
        cert_timeframe = str(regime_timeframe or timeframe).strip().lower()
        regime_directional_certified_states = certified_states(
            certs, symbol, cert_timeframe, clf,
        )
        if regime_directional_certified_states is None:
            print(f"  [#1085] regime_directional_policy default-off: "
                  f"({symbol},{cert_timeframe},{clf}) not certified — base direction "
                  f"(matches live; #1076 negative result).")
    regime_directional_certified = bool(regime_directional_certified)

    if liquidation_model not in ("none", "venue_isolated"):
        raise SystemExit(f"liquidation_model must be none or venue_isolated, got {liquidation_model!r}")
    if liquidation_model == "venue_isolated":
        if manifest is None:
            raise SystemExit("--liquidation-model venue_isolated requires --manifest")
        if venue_margin is None:
            import offline_manifest as om
            try:
                venue_margin = om.venue_margin(manifest, manifest_dataset_entry)
            except om.ManifestError as exc:
                raise SystemExit(f"manifest error: {exc}")
    bt = Backtester(
        initial_capital=capital, platform=platform,
        open_strategy={"name": strategy_name, "params": dict(strat_params or {})},
        close_strategies=close_strategies,
        regime_enabled=regime_enabled,
        regime_period=regime_period,
        regime_adx_threshold=regime_adx_threshold,
        regime_windows_spec=regime_windows_spec,
        hurst_gate=hurst_gate,
        allowed_regimes=allowed_regimes,
        regime_gate_on_failure=regime_gate_on_failure,
        stop_loss_atr_mult=stop_loss_atr_mult,
        stop_loss_pct=stop_loss_pct,
        stop_loss_margin_pct=stop_loss_margin_pct,
        trailing_stop_atr_mult=trailing_stop_atr_mult,
        trailing_stop_pct=trailing_stop_pct,
        stop_loss_atr_mult_regime=stop_loss_atr_mult_regime,
        trailing_stop_atr_mult_regime=trailing_stop_atr_mult_regime,
        leverage=leverage,
        max_drawdown_pct=max_drawdown_pct,
        trailing_stop_min_move_pct=trailing_stop_min_move_pct,
        stop_platform=stop_platform,
        capability_context=capability_context,
        strategy_type=strategy_type,
        direction=direction,
        invert_signal=invert_signal,
        regime_directional_policy=regime_directional_policy,
        regime_directional_certified=regime_directional_certified,
        regime_directional_certified_states=regime_directional_certified_states,
        profile_allocation=profile_allocation,
        intrabar_resolution=intrabar_resolution,
        risk_per_trade_pct=risk_per_trade_pct,
        allow_scale_in=allow_scale_in,
        scale_in=scale_in,
        atr_method=atr_method,
        execution_spec=execution_spec,
        comparison_mode=comparison_mode,
        perps_sizing=perps_sizing,
        liquidation_model=liquidation_model,
        venue_margin=venue_margin,
        resting_tp_trade_through=resting_tp_trade_through,
        regime_label_columns=label_columns,
        regime_side=bool(regime_side),
        allow_uncertified_regime_side=bool(allow_uncertified_regime_side),
        regime_side_certification=regime_side_certification if regime_side else None,
        htf_filter=bool(htf_filter and regime_side),
        okx_instrument=okx_instrument,
        live_atr_stop=live_atr_stop,
        **(feature_label_kwargs(regime_label_plan) if label_columns else {}),
    )
    if regime_side:
        cert = bt._regime_side_certification
        print(f"  Regime side: context={cert['context']} "
              f"acknowledged_uncertified={bool(allow_uncertified_regime_side)} "
              f"cell={cert.get('cell') or '-'} source={cert.get('source') or '-'}")
    print(f"  Fee model: platform={platform} commission_pct={bt.commission_pct} "
          f"slippage_pct={bt.slippage_pct}")
    if manifest is None:
        from funding_fetcher import rejoin_funding_columns
        df_signals = rejoin_funding_columns(df_signals, df)
    if okx_marks is not None:
        marks = pd.to_numeric(df_signals["timestamp"].astype(str).map(okx_marks), errors="coerce")
        valid = marks.gt(0) & marks.lt(float("inf"))
        if not valid.all():
            missing = df_signals.loc[~valid, "timestamp"].iloc[0]
            raise SystemExit(f"OKX stop backtest needs a positive mark at candle-open timestamp {missing}")
        df_signals = df_signals.assign(okx_mark=marks)
    results = bt.run(
        df_signals,
        strategy_name=strategy_name,
        symbol=symbol,
        timeframe=timeframe,
        params=strat_params,
        save=manifest is None,
        indicator_frame=indicator_frame,
    )

    print(format_single_report(results))
    margin = results.get("margin") if isinstance(results, dict) else None
    if margin:
        exchange = margin.get("exchange_leverage")
        budget = margin.get("margin_per_trade_usd")
        if budget:
            print(f"  Sizing model: {margin.get('sizing_model')}; "
                  f"open notional = min({budget}, sizing cash) × {exchange}")
        else:
            print(f"  Sizing model: {margin.get('sizing_model')}; "
                  f"open notional = sizing cash × {margin.get('sizing_leverage')}")
        print(f"  Liquidation model: {margin.get('liquidation_model')} "
              f"({margin.get('liquidation_formula')})")
        if margin.get("pool_cap_unverified"):
            print("  Pool cap: pool_cap_unverified (no per-entry available wallet margin)")
    if regime_label_plan and isinstance(results, dict):
        from regime_label_columns import regime_label_report
        results["regime_label_windows"] = regime_label_report(regime_label_plan)
    return results


def _htf_refusal(strategy: str, symbol: str, exc: HTFCacheError) -> dict:
    print(f"  HTF FILTER REFUSED: {strategy} {symbol}: {exc}")
    return {"strategy": strategy, "symbol": symbol, "htf": str(exc)}


def _print_htf_refusals(refused: list) -> None:
    listed = sorted(f"{item['strategy']} {item['symbol']}" for item in refused if "htf" in item)
    if listed:
        print(f"  HTF FILTER REFUSED: {', '.join(listed)}")


def _funding_refusal(strategy: str, symbol: str, exc: FundingIncompleteError) -> dict:
    """Record one charge-mode refusal. The caller keeps going and exits 1 later."""
    block = (exc.metrics or {}).get("funding") or {}
    print(f"  FUNDING REFUSED: {strategy} {symbol}")
    print(json.dumps(block, sort_keys=True, default=str))
    return {"strategy": strategy, "symbol": symbol, "funding": block}


def run_all_strategies(
    symbol: str = "BTC/USDT",
    timeframe: str = "1d",
    since: str = "2022-01-01",
    capital: float = 1000.0,
    strategies: Optional[List[str]] = None,
    registry: str = "spot",
    platform: str = "binanceus",
    htf_filter: bool = False,
    close_strategies: Optional[List[dict]] = None,
    regime_enabled: bool = False,
    regime_period: int = 14,
    regime_adx_threshold: float = 20.0,
    allowed_regimes: Optional[List[str]] = None,
    direction: Optional[str] = None,
    intrabar_resolution: str = "ohlc_walk",
    atr_method: str = "simple",
    comparison_mode: Optional[str] = None,
    funding_mode: str = "charge",
) -> tuple:
    validate_close_capabilities(close_refs=close_strategies,
                                comparison_mode=comparison_mode,
                                platform=platform, phase="preflight")
    reg = load_registry(registry)
    strat_list = strategies or reg.list_strategies()
    print(f"\n{'#'*60}")
    print(f"  RUNNING {len(strat_list)} STRATEGIES ({registry} / {platform})")
    print(f"  {symbol} | {timeframe} | since {since} | ${capital:,.0f}")
    print(f"{'#'*60}")

    all_results = []
    refused = []
    for name in strat_list:
        try:
            result = run_single_backtest(
                name, symbol, timeframe, since, capital,
                registry=registry, platform=platform, htf_filter=htf_filter,
                close_strategies=close_strategies,
                regime_enabled=regime_enabled, regime_period=regime_period,
                regime_adx_threshold=regime_adx_threshold,
                allowed_regimes=allowed_regimes,
                direction=direction,
                intrabar_resolution=intrabar_resolution,
                atr_method=atr_method,
                comparison_mode=comparison_mode,
                funding_mode=funding_mode,
            )
        except FundingIncompleteError as exc:
            refused.append(_funding_refusal(name, symbol, exc))
            continue
        except HTFCacheError as exc:
            refused.append(_htf_refusal(name, symbol, exc))
            continue
        if result:
            all_results.append(result)

    if all_results:
        print(format_comparison_report(all_results))
        print("  " + format_close_validation(aggregate_close_validations(
            r.get("close_validation") for r in all_results)))
    funding_refused = [item for item in refused if "funding" in item]
    if funding_refused:
        listed = ", ".join(sorted(item["strategy"] for item in funding_refused))
        print(f"  FUNDING REFUSED strategies: {listed}")
    _print_htf_refusals(refused)

    return all_results, refused


def run_multi_asset(
    strategies: Optional[List[str]] = None,
    symbols: Optional[List[str]] = None,
    timeframe: str = "1d",
    since: str = "2022-01-01",
    capital: float = 1000.0,
    registry: str = "spot",
    platform: str = "binanceus",
    htf_filter: bool = False,
    close_strategies: Optional[List[dict]] = None,
    regime_enabled: bool = False,
    regime_period: int = 14,
    regime_adx_threshold: float = 20.0,
    allowed_regimes: Optional[List[str]] = None,
    direction: Optional[str] = None,
    intrabar_resolution: str = "ohlc_walk",
    atr_method: str = "simple",
    comparison_mode: Optional[str] = None,
    funding_mode: str = "charge",
) -> tuple:
    validate_close_capabilities(close_refs=close_strategies,
                                comparison_mode=comparison_mode,
                                platform=platform, phase="preflight")
    reg = load_registry(registry)
    strat_list = strategies or reg.list_strategies()
    sym_list = symbols or DEFAULT_SYMBOLS

    print(f"\n{'#'*60}")
    print(f"  MULTI-ASSET BACKTEST ({registry} / {platform})")
    print(f"  Strategies: {len(strat_list)} | Assets: {len(sym_list)}")
    print(f"  Timeframe: {timeframe} | Since: {since}")
    print(f"{'#'*60}")

    results_by_asset = {}
    refused = []
    for symbol in sym_list:
        print(f"\n{'─'*40}")
        print(f"  Asset: {symbol}")
        print(f"{'─'*40}")
        results_by_asset[symbol] = []
        for strat_name in strat_list:
            try:
                result = run_single_backtest(
                    strat_name, symbol, timeframe, since, capital,
                    registry=registry, platform=platform, htf_filter=htf_filter,
                    close_strategies=close_strategies,
                    regime_enabled=regime_enabled, regime_period=regime_period,
                    regime_adx_threshold=regime_adx_threshold,
                    allowed_regimes=allowed_regimes,
                    direction=direction,
                    intrabar_resolution=intrabar_resolution,
                    atr_method=atr_method,
                    comparison_mode=comparison_mode,
                    funding_mode=funding_mode,
                )
            except FundingIncompleteError as exc:
                refused.append(_funding_refusal(strat_name, symbol, exc))
                continue
            except HTFCacheError as exc:
                refused.append(_htf_refusal(strat_name, symbol, exc))
                continue
            if result:
                results_by_asset[symbol].append(result)

    print(format_multi_asset_report(results_by_asset))
    print("  " + format_close_validation(aggregate_close_validations(
        r.get("close_validation")
        for results in results_by_asset.values() for r in results)))
    funding_refused = [item for item in refused if "funding" in item]
    if funding_refused:
        listed = ", ".join(sorted(
            f"{item['strategy']} {item['symbol']}" for item in funding_refused))
        print(f"  FUNDING REFUSED symbols: {listed}")
    _print_htf_refusals(refused)
    return results_by_asset, refused


def run_walk_forward(
    strategy_name: str,
    symbol: str = "BTC/USDT",
    timeframe: str = "1d",
    since: str = "2020-01-01",
    n_splits: int = 5,
    capital: float = 1000.0,
    registry: str = "spot",
    platform: str = "binanceus",
    regime_enabled: bool = False,
    regime_period: int = 14,
    regime_adx_threshold: float = 20.0,
    allowed_regimes: Optional[List[str]] = None,
    stop_loss_atr_mult: Optional[float] = None,
    trailing_stop_atr_mult: Optional[float] = None,
    close_strategies: Optional[List[dict]] = None,
    close_stack_grid: Optional[List[dict]] = None,
    optimize_metric: str = "sharpe_ratio",
    direction: Optional[str] = None,
    comparison_mode: Optional[str] = None,
    strategy_type: str = "perps",
    funding_mode: str = "charge",
) -> Optional[dict]:
    for stack in (close_stack_grid or [{"close_strategies": close_strategies}]):
        validate_close_capabilities(close_refs=stack.get("close_strategies"),
                                    comparison_mode=comparison_mode,
                                    platform=platform, phase="preflight")
    reg = load_registry(registry)
    refuse_quote_capability(reg, strategy_name)
    refuse_leader_input_strategy(strategy_name, "walk-forward optimization")
    refuse_book_input_strategy(strategy_name, "walk-forward optimization")
    if strategy_name in VOLUME_PROFILE_INPUT_STRATEGIES:
        from volume_profile_replay import refuse_volume_profile_strategy
        refuse_volume_profile_strategy(strategy_name, "walk-forward optimization")
    strat = reg.STRATEGY_REGISTRY.get(strategy_name)
    if not strat:
        print(f"Unknown strategy '{strategy_name}' in '{registry}' registry")
        return None

    param_ranges = DEFAULT_PARAM_RANGES.get(strategy_name)
    if not param_ranges:
        print(f"[warn] No DEFAULT_PARAM_RANGES for '{strategy_name}' — "
              f"using single-point grid from default_params. "
              f"Add a range entry in optimizer.DEFAULT_PARAM_RANGES for "
              f"meaningful walk-forward results.")
        param_ranges = {k: [v] for k, v in strat["default_params"].items()}
        if not param_ranges:
            print(f"[warn] '{strategy_name}' has no default_params either — skipping.")
            return None

    df = load_cached_data(symbol, timeframe, start_date=since)
    if df.empty:
        print("No data available!")
        return None
    df = _attach_funding_if_needed(
        df, strategy_name, symbol, since,
        platform=platform, strategy_type=strategy_type,
        mode=funding_mode, timeframe=timeframe,
    )

    result = walk_forward_optimize(
        df, strategy_name, param_ranges,
        n_splits=n_splits,
        initial_capital=capital,
        symbol=symbol,
        timeframe=timeframe,
        registry=registry,
        platform=platform,
        verbose=True,
        regime_enabled=regime_enabled,
        regime_period=regime_period,
        regime_adx_threshold=regime_adx_threshold,
        allowed_regimes=allowed_regimes,
        stop_loss_atr_mult=stop_loss_atr_mult,
        trailing_stop_atr_mult=trailing_stop_atr_mult,
        close_strategies=close_strategies,
        close_stack_grid=close_stack_grid,
        optimize_metric=optimize_metric,
        direction=direction,
        comparison_mode=comparison_mode,
    )

    print(f"  Funding-skipped folds: {int(result.get('funding_skipped_folds') or 0)}")
    print(f"  Funding-skipped candidates: {int(result.get('funding_skipped_candidates') or 0)}")
    if result.get("error"):
        print(f"  {result['error']}")
    print(format_walk_forward_report(result))
    return result


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description="Crypto Trading Bot — Backtester")
    add_engine_arguments(parser)
    parser.add_argument("--strategy", "-s", default="all",
                        help="Strategy name or 'all'")
    parser.add_argument("--registry", choices=["spot", "futures"], default="spot",
                        help="Strategy registry to load (spot or futures)")
    parser.add_argument("--funding",
                        choices=["charge", "partial", "off"],
                        default="charge",
                        help="Hyperliquid perps funding: charge refuses an "
                             "incomplete result, partial keeps a flagged "
                             "result, off reproduces the pre-change numbers "
                             "(cash still includes delta-neutral accrual; "
                             "per-trade statistics stay on price PnL)")
    parser.add_argument("--platform",
                        choices=["binanceus", "hyperliquid", "robinhood",
                                 "luno", "okx", "okx-perps"],
                        default=None,
                        help="Exchange fee model (matches fees.go). Default: "
                             "with --config, the strategy's platform and type "
                             "(okx perps -> okx-perps); options, futures, "
                             "non-Hyperliquid manual and unknown platforms "
                             "refuse automatic selection. Without --config, "
                             "binanceus. An explicit value is a research proxy "
                             "that also selects funding and Hyperliquid tier "
                             "behavior and warns when it differs from the "
                             "automatic key or automatic selection refuses. "
                             "--manifest ignores it: the manifest "
                             "venue and execution spec own platform and costs")
    parser.add_argument("--symbol", default="BTC/USDT",
                        help="Trading pair")
    parser.add_argument("--symbols", nargs="+", default=None,
                        help="Multiple trading pairs for multi-asset mode")
    parser.add_argument("--timeframe", "-tf", default="1d",
                        help="Candle timeframe (1h, 4h, 1d)")
    parser.add_argument("--since", default="2022-01-01",
                        help="Start date")
    parser.add_argument("--capital", type=float, default=1000.0,
                        help="Starting capital")
    parser.add_argument("--mode", choices=["single", "compare", "multi", "optimize"],
                        default="compare",
                        help="Run mode: single/compare/multi/optimize")
    parser.add_argument("--splits", type=int, default=5,
                        help="Walk-forward splits (optimize mode)")
    parser.add_argument("--htf-filter", action="store_true",
                        help="Apply HTF trend filter (matches live "
                             "shared_tools/htf_filter.py); 50-EMA on the "
                             "default HTF for the chosen timeframe.")
    parser.add_argument("--close-strategy", action="append", dest="close_strategies",
                        default=None, metavar="REF",
                        help="Close-evaluator ref. Two accepted shapes (#641):\n"
                             "  - bare name: --close-strategy tp_at_pct\n"
                             "  - JSON ref:  --close-strategy '{\"name\":\"tp_at_pct\",\"params\":{\"pct\":0.03}}'\n"
                             "Repeat for multiple. Each runs per-bar against the simulated position; "
                             "max close_fraction wins. Replaces the pre-#641 --close-strategy NAME + "
                             "--close-params JSON pair.")
    parser.add_argument("--okx-stop-inputs", metavar="PATH",
                        help="Single-mode JSON with instrument metadata and marks keyed by candle-open Unix milliseconds")
    parser.add_argument("--liquidation-model", choices=["none", "venue_isolated"],
                        default="none",
                        help="Hyperliquid isolated liquidation model. venue_isolated "
                             "requires --manifest and a perps_sizing contract; strict "
                             "comparison still refuses until a recorded liquidation price "
                             "verifies the formula.")
    parser.add_argument("--config", default=None,
                        help="Path to a live go-trader config.json. Loads a single strategy by "
                             "--strategy ID and uses its open_strategy/close_strategies refs verbatim "
                             "for the backtest. Lets you backtest a live config without reshaping (#641).")
    parser.add_argument("--defaults", choices=["system", "user"], default=None,
                        help="Which close-default layer to apply when a close ref omits tp_tiers (#866): "
                             "'user' applies the user_defaults block from --config (the default for "
                             "--config, matching live); 'system' uses the built-in defaults (the "
                             "default without --config, or an explicit baseline override). "
                             "Per-strategy tp_tiers always wins.")
    parser.add_argument("--regime-enabled", action="store_true", default=False,
                        help="Enable market regime detection. Injects vectorized regime "
                             "column from shared_tools/regime.py before the per-bar loop, "
                             "matching the live check-script contract (#482).")
    parser.add_argument("--regime-period", type=int, default=14,
                        help="ADX lookback period for regime detection (default: 14).")
    parser.add_argument("--regime-adx-threshold", type=float, default=20.0,
                        help="ADX threshold below which market is 'ranging' (default: 20.0).")
    parser.add_argument("--regime-windows-spec-json", default=None,
                        dest="regime_windows_spec_json", metavar="JSON",
                        help="Composite (9-state) regime windows spec, same shape as the live "
                             "--regime-windows-spec-json arg: a JSON object mapping window name "
                             "-> {classifier,period,...} (bare int = ADX period). The PRIMARY "
                             "window (medium-first) is classified into the per-bar regime label "
                             "the entry gate and close evaluators read (#1058). Mutually exclusive "
                             "with --config (the config's regime.windows owns it). Single mode only.")
    parser.add_argument("--allowed-regimes", action="append", dest="allowed_regimes",
                        default=None, metavar="LABEL",
                        help="Regime label to allow entries for (repeat for multiple). "
                             "Empty = allow all. Validated against the PRIMARY regime "
                             "window's classifier vocabulary (#1058): ADX (default / no "
                             "--regime-windows-spec-json) accepts trending_up, "
                             "trending_down, ranging; a composite primary window accepts "
                             "the 9-state substates (trending_up_clean, ranging_quiet, ...).")
    parser.add_argument("--stop-loss-atr-mult", type=float, default=None,
                        dest="stop_loss_atr_mult", metavar="MULT",
                        help="Fixed ATR-multiple stop loss (e.g. 2.0). Applied in "
                             "single and optimize/walk-forward modes.")
    parser.add_argument("--trailing-stop-atr-mult", type=float, default=None,
                        dest="trailing_stop_atr_mult", metavar="MULT",
                        help="Trailing ATR-multiple stop (e.g. 2.5). Applied in "
                             "optimize/walk-forward mode.")
    parser.add_argument("--sweep-close", action="store_true",
                        help="Optimize mode (#996): sweep the built-in close-stack "
                             "grid (DEFAULT_CLOSE_STACK_SPECS — baseline, ATR "
                             "stops, tiered-TP ladders) jointly with the open-"
                             "param grid.")
    parser.add_argument("--close-stacks-json", default=None, metavar="PATH",
                        help="Optimize mode (#996): JSON file with a list of "
                             "close-stack sweep specs (see optimizer."
                             "generate_close_stack_grid) swept jointly with "
                             "the open-param grid. Overrides --sweep-close.")
    parser.add_argument("--optimize-metric", default="sharpe_ratio",
                        choices=["sharpe_ratio", "total_return_pct",
                                 "dd_adjusted_return"],
                        help="Selection metric for optimize mode (default: "
                             "sharpe_ratio). dd_adjusted_return = return / "
                             "|max DD| (#963 DDadj).")
    parser.add_argument("--direction", default=None,
                        choices=["long", "short", "both"],
                        help="Side the engine may OPEN; forwarded to every "
                             "mode (#989). 'short' on the plain single-leg "
                             "path runs the short/flat mirror (signal=-1 "
                             "opens, +1 closes); 'both' requires a close "
                             "evaluator. In optimize mode defaults to long "
                             "when a close-stack grid is swept so every "
                             "stack scores on the same entry universe.")
    parser.add_argument("--atr-method", dest="atr_method",
                        choices=["simple", "wilder"], default=None,
                        help="ATR smoothing for the injected standard-ATR "
                             "series (#1277). simple (default): frozen legacy "
                             "rolling mean with the >=100 integer rounding — "
                             "byte-identical to documented baselines. wilder: "
                             "published Wilder RMA, never rounded. Not allowed "
                             "alongside --config (the live config's atr_method "
                             "owns it). Regime classification stays pinned to "
                             "simple either way.")
    parser.add_argument("--manifest", default=None, metavar="PATH",
                        help="#1649 frozen offline manifest (offline_manifest.py). "
                             "Single mode only: replays one manifest dataset and "
                             "window from hash-verified venue candles with warm-up "
                             "excluded from scoring, funding attached as a cost, "
                             "and the manifest's fee/spread/slippage/lot/minimum "
                             "execution spec. Needs a close strategy. No network "
                             "fetch and no results-DB write. Default: off.")
    parser.add_argument("--manifest-dataset", default=None,
                        help="Manifest dataset key, e.g. 'BTC 4h'")
    parser.add_argument("--manifest-window", default=None,
                        help="Manifest window name, e.g. 'train'")
    parser.add_argument("--cost-multiplier", type=float, default=1.0,
                        help="With --manifest: scale spread and slippage")
    parser.add_argument("--intrabar-resolution", dest="intrabar_resolution",
                        choices=["ohlc_walk", "bar_close"],
                        default="ohlc_walk",
                        help="SL race resolution (#1271). ohlc_walk "
                             "(default): a bar whose range touches the armed "
                             "stop trigger exits ON that bar at the trigger "
                             "price (or at the open on a gap-through), "
                             "winning adverse-move-first over a same-bar TP. "
                             "bar_close: legacy pre-#1271 semantics (hit "
                             "detected on the close only, filled at the next "
                             "bar's open) for reproducing documented "
                             "baselines. Single mode only.")
    parser.add_argument("--resting-tp-trade-through", dest="resting_tp_trade_through",
                        action="store_true", default=False,
                        help="#1727 Hyperliquid resting take-profit rule: a tier fills "
                             "only when a completed bar traded at least one tick beyond "
                             "the adapter-rounded limit (the entry bar counts only its "
                             "close). Needs --mode single and --manifest. A paper "
                             "--config strategy uses its own resting_tp_trade_through "
                             "flag; this option models a live strategy. Default: off.")
    parser.add_argument("--comparison-mode", dest="comparison_mode", default=None,
                        metavar="MODE",
                        help="#1683 close comparison mode, every --mode. Omitted = "
                             "strict on every platform: refuses closes that need "
                             "inputs no live close context supplies (time_stop "
                             "bars_held, zscore_target zscore) and always refuses "
                             "HL-live-only closes. 'approximate' opts research into "
                             "those simulator-only exits; results carry "
                             "close_validation with incomplete parity. Any other "
                             "value is an error.")
    parser.add_argument("--probe-only", action="store_true", dest="probe_only",
                        help="Scheduler compatibility probe: validate the argv shape and "
                             "the imports and exit 0 without candles or a run.")
    return parser


def _parse_close_strategy_arg(raw: str) -> dict:
    import json as _json
    s = raw.strip()
    if not s.startswith(("{", "[")):
        return {"name": s, "params": {}}
    try:
        ref = _json.loads(s)
    except _json.JSONDecodeError as exc:
        raise SystemExit(f"--close-strategy not valid JSON: {exc}\nGot: {raw}")
    if not isinstance(ref, dict):
        raise SystemExit(f"--close-strategy JSON must be an object, got {type(ref).__name__}")
    name = (ref.get("name") or "").strip()
    if not name:
        raise SystemExit(f"--close-strategy ref missing 'name': {raw}")
    return {"name": name, "params": dict(ref.get("params") or {})}


def _resolve_defaults_mode(args) -> str:
    if args.defaults:
        if args.defaults == "user" and not args.config:
            print("--defaults user requires --config (user_defaults lives in the config); "
                  "falling back to system defaults")
            return "system"
        return args.defaults
    return "user" if args.config else "system"


def _engine_config(path: Optional[str]) -> Optional[dict]:
    if not path:
        return None
    try:
        with open(path) as fh:
            cfg = json.load(fh)
    except (OSError, ValueError):
        return None
    return cfg if isinstance(cfg, dict) else None


def main():
    try:
        _main()
    except (EngineUnavailable, MixedEngines) as exc:
        raise SystemExit(f"strategy engine: {exc}")
    except CloseCapabilityError as exc:
        print(str(exc))
        print(json.dumps(exc.to_dict(), sort_keys=True))
        sys.exit(1)


def _main():
    args = _build_parser().parse_args()
    if args.probe_only:
        print(json.dumps({"contract": "run_backtest_v1", "probe": True}))
        return
    args.defaults = _resolve_defaults_mode(args)
    select_engine(args, args.config, _engine_config(args.config), args.strategy)

    if args.mode != "single":
        manifest_flags = [
            flag for flag, active in (
                ("--manifest", args.manifest is not None),
                ("--manifest-dataset", args.manifest_dataset is not None),
                ("--manifest-window", args.manifest_window is not None),
                ("--cost-multiplier", args.cost_multiplier != 1.0),
            ) if active
        ]
        if manifest_flags:
            print(f"--mode {args.mode} does not support {', '.join(manifest_flags)} "
                  "(manifest replay is single mode only); use --mode single or "
                  "eval_windows.py --manifest")
            sys.exit(1)
        if args.strategy in OBSERVATION_INPUT_STRATEGIES:
            print(f"--mode {args.mode} cannot run {args.strategy}: it reads recorded open interest, "
                  "which only --mode single --manifest (or eval_windows.py --manifest) attaches")
            sys.exit(1)
        if args.strategy in TRADE_FLOW_INPUT_STRATEGIES:
            print(f"--mode {args.mode} cannot run {args.strategy}: it reads recorded trade flow, "
                  "which only --mode single --manifest (or eval_windows.py --manifest) attaches")
            sys.exit(1)
        if args.strategy in PREMIUM_INPUT_STRATEGIES:
            print(f"--mode {args.mode} cannot run {args.strategy}: it reads recorded quote/oracle premium samples, "
                  "which only --mode single --manifest (or eval_windows.py --manifest) attaches")
            sys.exit(1)
        if args.strategy in MACRO_EVENT_INPUT_STRATEGIES:
            print(f"--mode {args.mode} cannot run {args.strategy}: it reads point-in-time calendar and quote "
                  "artifacts, which only --mode single (cached or --manifest) and eval_windows.py attach")
            sys.exit(1)
        if args.strategy in LEADER_INPUT_STRATEGIES:
            print(f"--mode {args.mode} cannot run {args.strategy}: it reads a pinned BTC leader series, "
                  "which only --mode single (or eval_windows.py) attaches")
            sys.exit(1)
        if args.strategy in VOLUME_PROFILE_INPUT_STRATEGIES:
            print(f"--mode {args.mode} cannot run {args.strategy}: it reads executed-trade volume profiles, "
                  "which only --mode single --manifest (or eval_windows.py --manifest) attaches")
            sys.exit(1)
        if args.strategy in BOOK_INPUT_STRATEGIES:
            try:
                refuse_book_input_strategy(args.strategy, f"run_backtest.py --mode {args.mode}")
            except ValueError as exc:
                print(str(exc))
                sys.exit(1)

    close_refs = None
    if args.close_strategies:
        close_refs = [_parse_close_strategy_arg(v) for v in args.close_strategies]

    args.regime_windows_spec = None
    if args.regime_windows_spec_json:
        try:
            args.regime_windows_spec = parse_regime_windows_spec_json(
                args.regime_windows_spec_json)
        except (ValueError, TypeError) as exc:
            print(f"--regime-windows-spec-json: {exc}")
            sys.exit(1)
        if args.mode != "single":
            print("--regime-windows-spec-json is only valid with --mode single")
            sys.exit(1)

    if not args.config:
        _validate_allowed_regimes_vocabulary(
            args.allowed_regimes, args.regime_windows_spec)

    open_params: Optional[dict] = None
    live_stop_kwargs: dict = {}
    config_platform = ""
    config_type = ""
    try:
        resting_tp_trade_through = resolve_resting_tp_trade_through(
            cli=args.resting_tp_trade_through, config_path=args.config,
            strategy_id=args.strategy, mode=args.mode, manifest=args.manifest)
    except (OSError, ValueError) as exc:
        print(exc)
        sys.exit(1)
    if args.config:
        if args.mode != "single":
            print("--config is only valid with --mode single (loads one strategy by --strategy <id>)")
            sys.exit(1)
        try:
            live_kwargs = load_strategy_config(
                args.config, args.strategy,
                inject_user_defaults=(args.defaults == "user"),
                comparison_mode=args.comparison_mode)
        except ValueError as exc:
            print(exc)
            sys.exit(1)
        try:
            require_regime_span_candles(args.config, args.strategy, args.timeframe,
                                        f"{args.config}: strategy {args.strategy!r}")
        except ValueError as exc:
            print(exc)
            sys.exit(1)
        config_platform = live_kwargs.get("platform", "")
        config_type = live_kwargs.get("strategy_type", "")
        if close_refs:
            print("--close-strategy is not allowed alongside --config (refs come from the live config)")
            sys.exit(1)
        if args.direction:
            print("--direction is not allowed alongside --config (the live "
                  "config's `direction` field owns the entry transform); "
                  "edit the config or backtest the strategy by name")
            sys.exit(1)
        if args.allowed_regimes:
            print("--allowed-regimes is not allowed alongside --config (the "
                  "live config's `allowed_regimes` field owns the regime gate); "
                  "edit the config or backtest the strategy by name")
            sys.exit(1)
        if args.atr_method:
            print("--atr-method is not allowed alongside --config (the live "
                  "config's `atr_method` field owns the ATR smoothing); "
                  "edit the config or backtest the strategy by name")
            sys.exit(1)
        if args.regime_windows_spec is not None:
            print("--regime-windows-spec-json is not allowed alongside --config "
                  "(the live config's `regime.windows` owns the composite spec); "
                  "edit the config or backtest the strategy by name")
            sys.exit(1)
        close_refs = live_kwargs["close_strategies"]
        args.strategy = live_kwargs["open_strategy"]["name"]
        open_params = dict(live_kwargs["open_strategy"]["params"]) or None
        stop_keys = (
            "stop_loss_atr_mult",
            "stop_loss_pct",
            "stop_loss_margin_pct",
            "trailing_stop_atr_mult",
            "trailing_stop_pct",
            "stop_loss_atr_mult_regime",
            "trailing_stop_atr_mult_regime",
            "strategy_type",
            "direction",
            "invert_signal",
            "regime_directional_policy",
            "regime_directional_certified",
            "regime_directional_certified_states",
            "regime_side",
            "allow_uncertified_regime_side",
            "regime_side_certification",
            "regime_gate_on_failure",
            "profile_allocation",
            "regime_timeframe",
            "regime_windows_spec",
            "risk_per_trade_pct",
            "allow_scale_in",
            "scale_in",
            "atr_method",
            "hurst_gate",
            "leverage",
            "max_drawdown_pct",
            "trailing_stop_min_move_pct",
            "stop_platform",
            "capability_context",
            "perps_sizing",
            "liquidation_model",
            "venue_margin",
            "live_atr_stop",
        )
        live_stop_kwargs = {k: live_kwargs[k] for k in stop_keys if k in live_kwargs}
        latr_cfg = live_kwargs.get("live_atr_stop")
        latr_policy = (str(latr_cfg.get("policy") or "tighten_only").strip().lower()
                       if isinstance(latr_cfg, dict) else ("" if latr_cfg is None else "invalid"))
        if latr_policy not in ("", "frozen") and args.mode != "single":
            print(f"--mode {args.mode} does not carry the strategy's live_atr_stop policy "
                  f"({latr_policy}); backtest it with --mode single")
            sys.exit(1)
        args.regime_enabled = live_kwargs.get("regime_enabled", args.regime_enabled)
        args.regime_period = live_kwargs.get("regime_period", args.regime_period)
        args.regime_adx_threshold = live_kwargs.get(
            "regime_adx_threshold", args.regime_adx_threshold,
        )
        args.allowed_regimes = live_kwargs.get(
            "allowed_regimes", args.allowed_regimes,
        )
        label_plan = live_kwargs.get("regime_label_windows")
        if label_plan:
            _validate_allowed_regimes_vocabulary(
                args.allowed_regimes, label_plan.get("windows_spec"),
                window_key=label_plan["windows"]["gate"],
                classifier=label_plan["classifiers"]["gate"])
            if any(label_plan["named"].values()) and args.mode != "single":
                print(f"--mode {args.mode} cannot model a named regime window; "
                      "use --mode single")
                sys.exit(1)
            live_stop_kwargs["regime_label_plan"] = label_plan
        else:
            _validate_allowed_regimes_vocabulary(
                args.allowed_regimes, live_kwargs.get("regime_windows_spec"))

    if args.config and not args.manifest:
        if args.platform is None:
            try:
                args.platform = backtest_fee_platform(config_platform, config_type)
            except ValueError as exc:
                print(exc)
                sys.exit(1)
        else:
            warning = platform_selection_warning(config_platform, config_type,
                                                 args.platform)
            if warning:
                print(warning)
    if args.platform is None:
        args.platform = "binanceus"

    if args.stop_loss_atr_mult is not None:
        live_stop_kwargs.setdefault("stop_loss_atr_mult", args.stop_loss_atr_mult)
    if args.trailing_stop_atr_mult is not None:
        live_stop_kwargs.setdefault("trailing_stop_atr_mult", args.trailing_stop_atr_mult)

    if args.regime_windows_spec is not None:
        live_stop_kwargs["regime_windows_spec"] = args.regime_windows_spec

    if args.direction == "both" and not close_refs \
            and not (args.sweep_close or args.close_stacks_json):
        print("--direction both requires a close evaluator (--close-strategy "
              "or a close-stack sweep); backtest each leg separately with "
              "--direction long / --direction short")
        sys.exit(1)
    if args.direction == "short" and args.mode == "optimize":
        print("--direction short is not supported in optimize mode (the "
              "walk-forward warmup seeder passes no prefix to an engine that "
              "can open a short, so every fold would start flat and drop a "
              "short the prefix still holds); use --mode single "
              "--direction short or eval_windows.py --direction short")
        sys.exit(1)
    if args.direction:
        live_stop_kwargs["direction"] = args.direction

    if args.atr_method and args.mode == "optimize":
        print("--atr-method is not supported in optimize mode (the optimizer's "
              "engines run on the default simple ATR); use --mode single/"
              "compare/multi for wilder runs")
        sys.exit(1)
    if args.atr_method:
        live_stop_kwargs.setdefault("atr_method", args.atr_method)

    live_stop_kwargs["intrabar_resolution"] = args.intrabar_resolution
    if args.intrabar_resolution != "ohlc_walk" and args.mode == "optimize":
        print("--intrabar-resolution bar_close is not supported in optimize "
              "mode (the optimizer's engines run on the default ohlc_walk "
              "semantics); use --mode single, or eval_windows.py, for legacy-"
              "baseline reproduction")
        sys.exit(1)

    if args.okx_stop_inputs and args.mode != "single":
        raise SystemExit("--okx-stop-inputs requires --mode single")
    stop_platform = live_stop_kwargs.get("stop_platform") or args.platform
    if stop_platform in ("okx", "okx-perps") and live_stop_kwargs.get("strategy_type", "perps") == "perps":
        context = build_stop_capability_context(
            platform="okx", strategy_type="perps", close_refs=close_refs,
            fields=live_stop_kwargs, capability_context=live_stop_kwargs.get("capability_context"))
        owner = context.resolved_stop_owner
        if owner is not None and owner["parameters"].get("geometry") == "okx":
            if args.mode != "single":
                raise SystemExit("OKX exchange stops require --mode single with recorded OKX mark inputs")
            if not args.okx_stop_inputs:
                raise SystemExit("OKX stop backtest needs --okx-stop-inputs with instrument metadata and candle-open marks")
            try:
                with open(args.okx_stop_inputs, encoding="utf-8") as source:
                    stop_inputs = json.load(source)
                instrument, marks = stop_inputs["instrument"], stop_inputs["marks"]
                if not isinstance(instrument, dict) or not isinstance(marks, dict) or not marks:
                    raise ValueError("instrument and marks must be objects, with at least one mark")
                for field in ("tick", "lot", "ct_val", "mmr", "fee", "equity"):
                    if instrument.get(field) is None or str(instrument[field]).strip() == "":
                        raise ValueError(f"instrument.{field} is required")
            except (OSError, ValueError, TypeError, KeyError) as exc:
                raise SystemExit(f"--okx-stop-inputs: {exc}") from exc
            live_stop_kwargs.update(stop_platform="okx", okx_instrument=instrument, okx_marks=marks)

    reg = load_registry(args.registry)

    if args.mode == "single":
        if args.strategy == "all":
            print("Specify a strategy for single mode: --strategy <name>")
            sys.exit(1)
        try:
            run_single_backtest(args.strategy, args.symbol, args.timeframe,
                                args.since, args.capital,
                                params=open_params,
                                registry=args.registry, platform=args.platform,
                                htf_filter=args.htf_filter,
                                close_strategies=close_refs,
                                regime_enabled=args.regime_enabled,
                                regime_period=args.regime_period,
                                regime_adx_threshold=args.regime_adx_threshold,
                                allowed_regimes=args.allowed_regimes,
                                manifest_path=args.manifest,
                                manifest_dataset=args.manifest_dataset,
                                manifest_window=args.manifest_window,
                                cost_multiplier=args.cost_multiplier,
                                comparison_mode=args.comparison_mode,
                                funding_mode=args.funding,
                                liquidation_model=args.liquidation_model,
                                resting_tp_trade_through=resting_tp_trade_through,
                                **live_stop_kwargs)
        except FundingIncompleteError as exc:
            _funding_refusal(args.strategy, args.symbol, exc)
            sys.exit(1)
        except HTFCacheError as exc:
            _htf_refusal(args.strategy, args.symbol, exc)
            sys.exit(1)

    elif args.mode == "compare":
        strategies = None if args.strategy == "all" else [args.strategy]
        _results, refused = run_all_strategies(
            args.symbol, args.timeframe, args.since, args.capital,
            strategies,
            registry=args.registry, platform=args.platform,
            htf_filter=args.htf_filter,
            close_strategies=close_refs,
            regime_enabled=args.regime_enabled,
            regime_period=args.regime_period,
            regime_adx_threshold=args.regime_adx_threshold,
            allowed_regimes=args.allowed_regimes,
            direction=args.direction,
            intrabar_resolution=args.intrabar_resolution,
            atr_method=args.atr_method or "simple",
            comparison_mode=args.comparison_mode,
            funding_mode=args.funding)
        if refused:
            sys.exit(1)

    elif args.mode == "multi":
        strategies = None if args.strategy == "all" else [args.strategy]
        symbols = args.symbols or DEFAULT_SYMBOLS
        _results, refused = run_multi_asset(
            strategies, symbols, args.timeframe, args.since,
            args.capital,
            registry=args.registry, platform=args.platform,
            htf_filter=args.htf_filter,
            close_strategies=close_refs,
            regime_enabled=args.regime_enabled,
            regime_period=args.regime_period,
            regime_adx_threshold=args.regime_adx_threshold,
            allowed_regimes=args.allowed_regimes,
            direction=args.direction,
            intrabar_resolution=args.intrabar_resolution,
            atr_method=args.atr_method or "simple",
            comparison_mode=args.comparison_mode,
            funding_mode=args.funding)
        if refused:
            sys.exit(1)

    elif args.mode == "optimize":
        close_stack_grid = None
        if args.close_stacks_json or args.sweep_close:
            if close_refs or args.stop_loss_atr_mult is not None \
                    or args.trailing_stop_atr_mult is not None:
                print("--sweep-close/--close-stacks-json is mutually exclusive "
                      "with --close-strategy/--stop-loss-atr-mult/"
                      "--trailing-stop-atr-mult (the grid owns the close stack)")
                sys.exit(1)
            if args.close_stacks_json:
                import json as _json
                with open(args.close_stacks_json) as fh:
                    specs = _json.load(fh)
                if not isinstance(specs, list):
                    print(f"{args.close_stacks_json}: expected a JSON list of "
                          f"close-stack specs")
                    sys.exit(1)
            else:
                specs = DEFAULT_CLOSE_STACK_SPECS
            close_stack_grid = generate_close_stack_grid(specs)
            if args.direction == "both" and any(
                    not s.get("close_strategies") for s in close_stack_grid):
                print("--direction both requires a close evaluator on every "
                      "swept close stack, but the grid contains no-close "
                      "baseline stacks (the default --sweep-close grid always "
                      "does); supply --close-stacks-json with close-evaluator "
                      "stacks only, or backtest each leg separately")
                sys.exit(1)

        if args.strategy == "all":
            for strat in reg.list_strategies():
                run_walk_forward(strat, args.symbol, args.timeframe,
                                 args.since, args.splits, args.capital,
                                 registry=args.registry, platform=args.platform,
                                 regime_enabled=args.regime_enabled,
                                 regime_period=args.regime_period,
                                 regime_adx_threshold=args.regime_adx_threshold,
                                 allowed_regimes=args.allowed_regimes,
                                 stop_loss_atr_mult=args.stop_loss_atr_mult,
                                 trailing_stop_atr_mult=args.trailing_stop_atr_mult,
                                 close_strategies=close_refs,
                                 close_stack_grid=close_stack_grid,
                                 optimize_metric=args.optimize_metric,
                                 direction=args.direction,
                                 comparison_mode=args.comparison_mode,
                                 strategy_type=live_stop_kwargs.get("strategy_type", "perps"),
                                 funding_mode=args.funding)
        else:
            run_walk_forward(args.strategy, args.symbol, args.timeframe,
                             args.since, args.splits, args.capital,
                             registry=args.registry, platform=args.platform,
                             regime_enabled=args.regime_enabled,
                             regime_period=args.regime_period,
                             regime_adx_threshold=args.regime_adx_threshold,
                             allowed_regimes=args.allowed_regimes,
                             stop_loss_atr_mult=args.stop_loss_atr_mult,
                             trailing_stop_atr_mult=args.trailing_stop_atr_mult,
                             close_strategies=close_refs,
                             close_stack_grid=close_stack_grid,
                             optimize_metric=args.optimize_metric,
                             direction=args.direction,
                             comparison_mode=args.comparison_mode,
                             strategy_type=live_stop_kwargs.get("strategy_type", "perps"),
                             funding_mode=args.funding)


if __name__ == "__main__":
    main()
