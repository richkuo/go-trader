#!/usr/bin/env python3

import sys
import os
import json
import math
import re
import time
import traceback
from datetime import datetime, timezone
from decimal import Decimal, InvalidOperation


class SafeEncoder(json.JSONEncoder):

    def default(self, obj):
        return super().default(obj)

    def encode(self, o):
        return super().encode(self._sanitize(o))

    def _sanitize(self, obj):
        if isinstance(obj, float):
            if math.isnan(obj) or math.isinf(obj):
                return None
            return obj
        if isinstance(obj, dict):
            return {k: self._sanitize(v) for k, v in obj.items()}
        if isinstance(obj, (list, tuple)):
            return [self._sanitize(v) for v in obj]
        return obj

_REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _REPO_ROOT not in sys.path:
    sys.path.insert(0, _REPO_ROOT)
sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..', 'shared_strategies', 'open', 'futures'))
sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..', 'shared_tools'))

from atr import ensure_atr_indicator, latest_atr
from closed_bar import (
    FRAME_DECISION_TIME_ATTR,
    FRAME_INTERVAL_ATTR,
    FRAME_RECEIVED_ORDER_DEFECTS_ATTR,
    FRAME_TIMESTAMP_KIND_ATTR,
    RULE_HYPERLIQUID_NATIVE,
    ClosedBarHold,
    declare_frame_cadence,
    filter_records_to_boundary,
    hold_metadata,
    htf_closed_fetcher,
    hyperliquid_rows_and_timings,
    rows_sha256,
    sealed_frame_timings,
    select_closed,
    timings_timestamp_kind,
    unsupported_open_strategy_reason,
)
from hl_user_fills import apply_user_fills_lookup
import hl_request_channel
from market_payload import (
    TRADE_FLOW_STRATEGIES,
    MarketPayloadError as MarketPayloadBaseError,
    market_decision_cutoff_ms,
    market_frame_rows,
    market_frame_rows_with_timing,
    market_funding_records,
    market_l2_book,
    market_funding_scalar,
    market_mid,
    market_observation,
    market_premium,
    market_macro_events,
    market_macro_quotes,
    market_trade_flow,
    market_volume_profile,
    validate_market_payload,
)
from htf_filter import (
    get_default_htf,
    htf_not_evaluated_block,
    htf_skipped_block,
    htf_unavailable_block,
    run_htf_filter,
)
from regime import apply_regime_override, latest_regime, parse_regime_windows_spec_json, prepare_check_regime
from lead_lag_inputs import LEAD_LAG_STRATEGY, coin_of, prepare_sealed_inputs, support_bars, unavailable


def _make_dataframe(candles):
    import pandas as pd
    df = pd.DataFrame(candles, columns=["timestamp", "open", "high", "low", "close", "volume"])
    received = pd.to_numeric(df["timestamp"], errors="coerce").tolist()
    defects = sorted({int(received[i]) for i in range(1, len(received))
                      if received[i] == received[i] and received[i - 1] == received[i - 1]
                      and received[i] <= received[i - 1]})
    df["datetime"] = pd.to_datetime(df["timestamp"], unit="ms", utc=True)
    df = df.set_index("datetime")
    df.sort_index(inplace=True)
    if defects:
        df.attrs[FRAME_RECEIVED_ORDER_DEFECTS_ATTR] = defects
    return df


def _frame_with_cadence(rows, timeframe, timings=None):
    return declare_frame_cadence(_make_dataframe(rows), timeframe, timings_timestamp_kind(rows, timings))


def _position_ctx_from_args(args):
    ctx = {}
    side = (args.position_side or "").lower()
    if side:
        ctx["side"] = side
    for attr, key in (
        ("position_avg_cost", "avg_cost"),
        ("position_qty", "current_quantity"),
        ("position_initial_qty", "initial_quantity"),
        ("position_entry_atr", "entry_atr"),
        ("position_risk_anchor_price", "risk_anchor_price"),
    ):
        value = getattr(args, attr, None)
        if value is not None:
            ctx[key] = value
    regime = (getattr(args, "position_regime", "") or "").strip()
    if regime:
        ctx["regime"] = regime
    return ctx


TP_MODEL_RESTING_LIMIT = "resting_limit"

FULL_PRECISION_INDICATOR_PREFIXES = ("eom_", "mfi_", "ama_", "dt_", "erp_", "stc_", "rcr_", "trix_", "cpr_", "mir_",
                                     "cce_", "smi_", "efp_", "tsi_", "klinger_", "vsb_", "sai_", "invfvg_")

TEXT_INDICATOR_COLUMNS = ("eom_reason", "ama_reason", "dt_reason", "erp_reason", "stc_reason", "rcr_reason",
                          "trix_reason", "cpr_reason", "mir_reason", "cce_reason", "smi_reason", "efp_reason",
                          "tsi_reason", "klinger_reason", "cvd_reason", "meb_reason", "bll_reason", "vpr_reason",
                          "ppr_reason", "obi_reason", "vsb_reason", "sai_reason", "invfvg_reason")

BATCH_PROTOCOL_VERSION = 1

BATCH_PROTOCOL_VERSIONS = frozenset({1, 2})

BATCH_PROTOCOL_VERSION_MARKET = 2


class SharedSignalStateError(Exception):
    pass


class MarketPayloadError(MarketPayloadBaseError, SharedSignalStateError):
    pass


class InsufficientCandlesError(SharedSignalStateError):

    def __init__(self, count):
        self.count = int(count)
        super().__init__(f"Insufficient data: {self.count} candles")


FUTURES_STRATEGIES_PATH = os.path.join(
    os.path.dirname(os.path.abspath(__file__)),
    "..", "shared_strategies", "open", "futures", "strategies.py")


def _futures_strategies_module():
    try:
        import strategies as mod
        if os.path.realpath(getattr(mod, "__file__", "") or "") == os.path.realpath(FUTURES_STRATEGIES_PATH):
            return mod
    except ImportError:
        pass
    import importlib.util
    spec = importlib.util.spec_from_file_location(
        "_check_hyperliquid_futures_strategies", FUTURES_STRATEGIES_PATH)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _signal_check_deps():
    from types import SimpleNamespace

    _strategies = _futures_strategies_module()
    apply_strategy = _strategies.apply_strategy
    get_strategy = _strategies.get_strategy
    list_strategies = _strategies.list_strategies
    validate_params = _strategies.validate_params
    from close_registry_loader import (
        evaluate as close_evaluate,
        get_strategy as get_close_strategy,
        list_strategies as list_close_strategies,
    )
    from strategy_composition import (
        evaluate_open_close,
        finalize_decision,
        normalize_signal,
        parse_close_strategies,
        parse_invert_open_signal,
        parse_open_side,
        apply_open_side,
        admit_configured_strategies,
        parse_allow_no_edge_value,
        parse_raw_gate_mode,
        preflight_reference_params,
    )

    return SimpleNamespace(
        apply_strategy=apply_strategy,
        get_strategy=get_strategy,
        list_strategies=list_strategies,
        validate_params=validate_params,
        close_evaluate=close_evaluate,
        get_close_strategy=get_close_strategy,
        list_close_strategies=list_close_strategies,
        evaluate_open_close=evaluate_open_close,
        finalize_decision=finalize_decision,
        parse_invert_open_signal=parse_invert_open_signal,
        parse_open_side=parse_open_side,
        apply_open_side=apply_open_side,
        normalize_signal=normalize_signal,
        parse_close_strategies=parse_close_strategies,
        admit_configured_strategies=admit_configured_strategies,
        parse_allow_no_edge_value=parse_allow_no_edge_value,
        parse_raw_gate_mode=parse_raw_gate_mode,
        preflight_reference_params=preflight_reference_params,
    )


def _offline_sz_decimals(symbol):
    from platforms.hyperliquid.adapter import sz_decimals_from_meta_cache

    return sz_decimals_from_meta_cache(symbol)


def _venue_min_order_notional_usd():
    try:
        from platforms.hyperliquid.adapter import MIN_ORDER_NOTIONAL_USD

        return float(MIN_ORDER_NOTIONAL_USD)
    except Exception:
        return 10.0


def _venue_min_order_notional_margin():
    try:
        from platforms.hyperliquid.adapter import MIN_ORDER_NOTIONAL_SAFETY_MARGIN

        return max(float(MIN_ORDER_NOTIONAL_SAFETY_MARGIN), 0.0)
    except Exception:
        return 0.03


def resolve_venue_lot_decimals(shared, symbol):
    try:
        adapter = shared.get("adapter")
        if adapter is not None:
            value = adapter.lot_size_decimals(symbol)
        else:
            value = _offline_sz_decimals(symbol)
    except Exception as exc:
        print(f"[WARN] venue lot size unresolved for {symbol}: {exc}", file=sys.stderr)
        return None
    if value is None or isinstance(value, bool):
        return None
    try:
        return int(value)
    except (TypeError, ValueError):
        return None


def apply_venue_close_gate(decision, position_ctx, price, lot_decimals, min_notional_usd, position_side="",
                           min_notional_margin=0.0):
    if not decision or lot_decimals is None:
        return decision
    try:
        close_fraction = float(decision.get("close_fraction", 0.0) or 0.0)
    except (TypeError, ValueError):
        return decision
    if close_fraction <= 0 or close_fraction >= 1:
        return decision
    try:
        current_qty = float((position_ctx or {}).get("current_quantity", 0.0) or 0.0)
    except (TypeError, ValueError):
        return decision
    if current_qty <= 0:
        return decision
    from platforms.hyperliquid.adapter import floor_lot_size

    requested_qty = current_qty * close_fraction
    floored_qty = floor_lot_size(requested_qty, lot_decimals)
    try:
        px = float(price or 0.0)
    except (TypeError, ValueError):
        px = 0.0
    notional = floored_qty * px if px > 0 else None
    gate_threshold = float(min_notional_usd) * (1.0 + max(float(min_notional_margin or 0.0), 0.0))
    below_lot = floored_qty <= 0
    below_value = notional is not None and notional < gate_threshold
    if not below_lot and not below_value:
        return decision
    from strategy_composition import compose_signal

    gated = dict(decision)
    gated["close_fraction"] = 0.0
    gated["signal"] = compose_signal(decision.get("open_action", "none"), 0.0, position_side)
    gated["close_gate"] = "below_venue_minimum"
    gated["close_gate_detail"] = {
        "requested_qty": requested_qty,
        "floored_qty": floored_qty,
        "lot_decimals": int(lot_decimals),
        "notional_usd": notional,
        "min_notional_usd": float(min_notional_usd),
        "gate_threshold_usd": gate_threshold,
    }
    return gated


def slot_admission(slot, deps):
    return (
        deps.parse_raw_gate_mode(slot.get("mode_args")),
        deps.parse_allow_no_edge_value(slot),
    )


def _validate_slot_strategy_names(deps, strategy_name, open_strategy, close_strategies, admission,
                                  params=None, close_params_by_name=None, timeframe=None, research_route=False):
    gate_mode, acknowledgement = admission
    references = deps.admit_configured_strategies(
        strategy_name,
        open_strategy,
        close_strategies,
        gate_mode,
        acknowledgement,
        deps.get_strategy,
        deps.get_close_strategy,
        deps.list_strategies,
        deps.list_close_strategies,
        research_route=research_route,
    )
    deps.preflight_reference_params(
        references, params, close_params_by_name, deps.get_strategy, deps.validate_params, timeframe=timeframe)


def preflight_signal_slot(slot, deps, timeframe=None, research_route=False):
    _validate_slot_strategy_names(
        deps,
        slot["strategy"],
        slot.get("open_strategy") or None,
        slot.get("close_strategies") or None,
        slot_admission(slot, deps),
        slot.get("params") or None,
        slot.get("close_params_by_name") or None,
        timeframe,
        research_route=research_route,
    )


def build_shared_signal_state(symbol, timeframe, *, adapter=None, df=None,
                              ohlcv_limit=200, atr_method="simple", mark_price=0.0,
                              regime_enabled=False, regime_windows_spec=None,
                              regime_payload_json=None, mode="paper",
                              regime_period=14, regime_adx_threshold=20.0,
                              market=None, closed_bar=False, decision_regime_timeframe="",
                              timed_rows=False):
    timed = bool(closed_bar or timed_rows)
    closed = {
        "requested": bool(closed_bar),
        "timed": timed,
        "cutoff_ms": 0,
        "rows": None,
        "timings": None,
        "hold": "",
    }
    if market is not None:
        validate_market_payload(market, MarketPayloadError)
        if timed:
            all_rows, timing = market_frame_rows_with_timing(
                market, symbol, timeframe, MarketPayloadError, limit=ohlcv_limit + 1)
            rows = all_rows[-ohlcv_limit:]
            closed["cutoff_ms"] = market_decision_cutoff_ms(market, MarketPayloadError)
            try:
                closed["timings"] = sealed_frame_timings(all_rows, timing, timeframe)
                closed["rows"] = all_rows
            except ClosedBarHold as e:
                closed["hold"] = e.reason
        else:
            rows = market_frame_rows(market, symbol, timeframe, MarketPayloadError, limit=ohlcv_limit)
        if len(rows) < 30:
            raise InsufficientCandlesError(len(rows))
        df = _frame_with_cadence(rows, timeframe)
        df.attrs[FRAME_DECISION_TIME_ATTR] = {}
        adapter = None
    elif df is not None:
        if timed:
            closed["hold"] = "a prebuilt candle frame carries no bar timing"
        if FRAME_INTERVAL_ATTR not in df.attrs:
            df = declare_frame_cadence(df.copy(), timeframe, df.attrs.get(FRAME_TIMESTAMP_KIND_ATTR))

    if df is None:
        if adapter is None:
            raise SharedSignalStateError("no adapter and no prebuilt DataFrame")
        print(f"Fetching {symbol} {timeframe} from Hyperliquid ({mode})...", file=sys.stderr)
        if timed:
            closed["cutoff_ms"] = int(time.time() * 1000)
            raw_candles = adapter.get_ohlcv_candles(symbol, interval=timeframe, limit=ohlcv_limit + 1)
            try:
                all_rows, timings = hyperliquid_rows_and_timings(raw_candles or [])
            except ClosedBarHold as e:
                raise SharedSignalStateError(f"Hyperliquid candles are malformed: {e.reason}")
            closed["rows"], closed["timings"] = all_rows, timings
            candles = all_rows[-ohlcv_limit:]
        else:
            candles = adapter.get_ohlcv(symbol, interval=timeframe, limit=ohlcv_limit)
        if not candles or len(candles) < 30:
            raise InsufficientCandlesError(len(candles) if candles else 0)
        df = _frame_with_cadence(candles, timeframe)
        df.attrs[FRAME_DECISION_TIME_ATTR] = {}

    price_override = 0.0
    if mark_price and mark_price > 0:
        price_override = float(mark_price)
    elif market is not None:
        payload_mid = market_mid(market, symbol, MarketPayloadError)
        if payload_mid:
            price_override = float(payload_mid)
    elif adapter is not None:
        try:
            mid = adapter.get_spot_price(symbol)
            if mid > 0:
                price_override = float(mid)
        except Exception:
            pass

    return {
        "adapter": adapter,
        "market": market,
        "symbol": symbol,
        "timeframe": timeframe,
        "mode": mode,
        "df": df,
        "atr_method": atr_method,
        "atr": latest_atr(df, method=atr_method),
        "price_override": price_override,
        "regime_enabled": regime_enabled,
        "regime_windows_spec": regime_windows_spec,
        "regime_payload_json": regime_payload_json,
        "regime_period": regime_period,
        "regime_adx_threshold": regime_adx_threshold,
        "htf_cache": {},
        "funding_scalar": None,
        "funding_records": None,
        "ohlcv_limit": int(ohlcv_limit),
        "closed": closed,
        "decision_regime_timeframe": (decision_regime_timeframe or "").strip() or timeframe,
        "decision_cache": {},
    }


def _shared_funding_scalar(shared, symbol):
    if shared.get("funding_scalar") is not None:
        return shared["funding_scalar"]
    market = shared.get("market")
    if market is not None:
        params = market_funding_scalar(market, symbol, MarketPayloadError)
        shared["funding_scalar"] = params
        return params
    adapter = shared.get("adapter")
    params = {}
    if adapter is not None:
        try:
            current_rate = adapter.get_funding_rate(symbol)
            history = adapter.get_funding_history(symbol, days=7)
            avg_rate = (sum(r["rate"] for r in history) / len(history)) if history else 0.0
            params = {
                "current_funding_rate": current_rate,
                "avg_funding_rate_7d": avg_rate,
            }
            print(f"Funding rate {symbol}: current={current_rate:.6f} avg7d={avg_rate:.6f}", file=sys.stderr)
        except Exception as e:
            print(f"Warning: failed to fetch funding rate: {e}", file=sys.stderr)
    shared["funding_scalar"] = params
    return params


def _shared_funding_records(shared, symbol):
    if shared.get("funding_records") is not None:
        return shared["funding_records"]
    market = shared.get("market")
    if market is not None:
        start_ms = int(shared["df"]["timestamp"].iloc[0])
        records = market_funding_records(market, symbol, start_ms, MarketPayloadError)
        shared["funding_records"] = records
        return records
    adapter = shared.get("adapter")
    records = None
    if adapter is not None:
        try:
            start_ms = int(shared["df"]["timestamp"].iloc[0])
            records = adapter.get_funding_history_range(symbol, start_ms)
            print(f"Funding history {symbol}: {len(records)} records since bar0",
                  file=sys.stderr)
        except Exception as e:
            print(f"Warning: failed to fetch funding history: {e}", file=sys.stderr)
    shared["funding_records"] = records if records is not None else []
    return shared["funding_records"]


OPEN_INTEREST_STRATEGY = "open_interest_breakout"


def _shared_open_interest(shared, symbol):
    market = shared.get("market")
    if market is None:
        return {"available": False, "kind": "open_interest", "coin": symbol,
                "reason": "open_interest_breakout reads open interest only from the sealed market "
                          "feed payload; this check has none and never fetches it"}
    return market_observation(market, symbol, "open_interest", MarketPayloadError)


def _shared_trade_flow(shared, symbol):
    market = shared.get("market")
    if market is None:
        return {"available": False, "kind": "trade_flow", "coin": symbol,
                "reason": "trade-flow strategies read trade flow only from the sealed market "
                          "feed payload; this check has none and never fetches it"}
    return market_trade_flow(market, symbol, MarketPayloadError)


SWEEP_ABSORPTION_STRATEGY = "sweep_absorption_ifvg"
SWEEP_ABSORPTION_HTF = "1h"
SWEEP_ABSORPTION_HTF_MS = 3_600_000


def _shared_htf_candles(shared, symbol, boundary_ms=None):
    def unavailable_htf(reason):
        return {"available": False, "kind": "htf_candles", "interval_ms": SWEEP_ABSORPTION_HTF_MS, "reason": reason}

    market = shared.get("market")
    if market is None:
        return unavailable_htf("sweep_absorption_ifvg reads one-hour candles only from the sealed market feed "
                               "payload; this check has none and never fetches them")
    cutoff = int(boundary_ms or shared["closed"].get("cutoff_ms") or market_decision_cutoff_ms(market, MarketPayloadError))
    cache = shared["decision_cache"]
    key = ("sai_htf", symbol, cutoff)
    if key not in cache:
        try:
            rows, timing = market_frame_rows_with_timing(market, symbol, SWEEP_ABSORPTION_HTF, MarketPayloadError)
            timings = sealed_frame_timings(rows, timing, SWEEP_ABSORPTION_HTF)
            sel = select_closed(rows, timings, timeframe=SWEEP_ABSORPTION_HTF, cutoff_ms=cutoff,
                                rule=RULE_HYPERLIQUID_NATIVE, min_rows=1)
            cache[key] = {"available": True, "kind": "htf_candles", "interval_ms": SWEEP_ABSORPTION_HTF_MS,
                          "timestamp_kind": "open", "boundary_ms": int(sel.boundary_ms),
                          "input_sha256": sel.input_sha256,
                          "rows": [[int(t.open_ms)] + [float(x) for x in row[1:6]]
                                   for row, t in zip(sel.rows, sel.timings)]}
        except (MarketPayloadError, ClosedBarHold) as e:
            cache[key] = unavailable_htf(f"higher timeframe {SWEEP_ABSORPTION_HTF}: {e}")
    return cache[key]


VOLUME_PROFILE_STRATEGY = "volume_profile_reclaim"


def _shared_volume_profile(shared, symbol):
    market = shared.get("market")
    if market is None:
        return {"available": False, "kind": "volume_profile", "coin": symbol,
                "reason": "volume_profile_reclaim reads executed-trade volume profiles only from the sealed market "
                          "feed payload; this check has none and never fetches trades or reads profile files"}
    return market_volume_profile(market, symbol, MarketPayloadError)


PREMIUM_STRATEGY = "perpetual_premium_reversion"


def _shared_premium(shared, symbol):
    market = shared.get("market")
    if market is None:
        return {"available": False, "kind": "perp_premium", "coin": symbol,
                "reason": "perpetual_premium_reversion reads quote and oracle samples only from the sealed market "
                          "feed payload; this check has none and never fetches them"}
    return market_premium(market, symbol, MarketPayloadError)


BOOK_STRATEGY = "order_book_imbalance"


def _shared_l2_book(shared, symbol):
    market = shared.get("market")
    if market is None:
        return {"available": False, "kind": "l2_book", "coin": symbol,
                "reason": "order_book_imbalance reads l2Book depth observations only from the sealed market feed "
                          "payload; this check has none and never fetches a book"}
    return market_l2_book(market, symbol, MarketPayloadError)


MACRO_EVENT_STRATEGY = "macro_event_breakout"


def _shared_macro_inputs(shared, symbol, params):
    params = params or {}
    calendar_sha = str(params.get("calendar_sha256") or "")
    quote_sha = str(params.get("quote_sha256") or "")
    market = shared.get("market")
    if market is None:
        reason = ("macro_event_breakout reads calendar and quote records only from the sealed market feed "
                  "payload; this check has none and never reads artifact files")
        return {"event_records": {"kind": "macro_calendar", "available": False, "reason": reason},
                "spread_records": {"kind": "macro_quotes", "available": False, "reason": reason}}
    return {"event_records": market_macro_events(market, calendar_sha, MarketPayloadError),
            "spread_records": market_macro_quotes(market, symbol, quote_sha, MarketPayloadError)}


def _sealed_protection_inputs(shared, symbol, name, params):
    if name == SWEEP_ABSORPTION_STRATEGY:
        return {"trade_flow_observations": _shared_trade_flow(shared, symbol),
                "htf_candles": _shared_htf_candles(shared, symbol)}
    if name in TRADE_FLOW_STRATEGIES:
        return {"trade_flow_observations": _shared_trade_flow(shared, symbol)}
    if name == VOLUME_PROFILE_STRATEGY:
        return {"volume_profile_observations": _shared_volume_profile(shared, symbol)}
    if name == PREMIUM_STRATEGY:
        return {"premium_observations": _shared_premium(shared, symbol)}
    if name == MACRO_EVENT_STRATEGY:
        return _shared_macro_inputs(shared, symbol, params)
    return {}


def _shared_lead_lag_inputs(shared, symbol, get_strategy, params=None):
    market = shared.get("market")
    if market is None:
        return None, unavailable(
            "leader_unavailable", "bitcoin_lead_lag reads BTC leader rows only from the sealed market feed payload; "
                                  "this check has none and never fetches them", follower=coin_of(symbol))
    merged = {**get_strategy(LEAD_LAG_STRATEGY)["default_params"], **(params or {})}
    need = support_bars(merged["lag_bars"], merged["horizon_bars"], merged["training_bars"])
    rows, timings, context = prepare_sealed_inputs(market, symbol, shared["timeframe"], need)
    if rows is None:
        return None, context
    frame = _frame_with_cadence(rows, shared["timeframe"], timings)
    frame.attrs[FRAME_DECISION_TIME_ATTR] = {"cutoff_ms": int(context["cutoff_ms"]),
                                             "boundary_ms": int(context["boundary_ms"])}
    return frame, context


def _shared_htf_frame(shared, sym, tf, limit):
    cache = shared["htf_cache"]
    key = (sym, tf, limit)
    if key not in cache:
        market = shared.get("market")
        if market is not None:
            rows = market_frame_rows(market, sym, tf, MarketPayloadError, limit=limit)
            cache[key] = _make_dataframe(rows)
        else:
            adapter = shared.get("adapter")
            candles = adapter.get_ohlcv(sym, interval=tf, limit=limit) if adapter is not None else None
            cache[key] = _make_dataframe(candles) if candles else None
    frame = cache[key]
    return frame.copy() if frame is not None else None


def _closed_frame_selection(shared, sym, tf, limit, cutoff_ms, min_rows):
    market = shared.get("market")
    if market is not None:
        try:
            rows, timing = market_frame_rows_with_timing(market, sym, tf, MarketPayloadError, limit=limit + 1)
        except MarketPayloadError as e:
            raise ClosedBarHold(str(e))
        timings = sealed_frame_timings(rows, timing, tf)
    else:
        adapter = shared.get("adapter")
        if adapter is None:
            raise ClosedBarHold(f"no candle source for {sym} {tf}")
        try:
            raw_candles = adapter.get_ohlcv_candles(sym, interval=tf, limit=limit + 1)
        except Exception as e:
            raise ClosedBarHold(f"fetching {sym} {tf} candles failed: {e}")
        rows, timings = hyperliquid_rows_and_timings(raw_candles or [])
    return select_closed(rows, timings, timeframe=tf, cutoff_ms=cutoff_ms,
                         rule=RULE_HYPERLIQUID_NATIVE, keep=limit, min_rows=min_rows)


def _shared_closed_decision(shared):
    cache = shared["decision_cache"]
    if "primary" in cache:
        return cache["primary"]
    closed = shared["closed"]
    out = {"selection": None, "hold": ""}
    if closed["hold"]:
        out["hold"] = closed["hold"]
    elif closed["rows"] is None or closed["timings"] is None:
        out["hold"] = "no timed candle frame was acquired for this evaluation"
    else:
        try:
            out["selection"] = select_closed(
                closed["rows"], closed["timings"],
                timeframe=shared["timeframe"],
                cutoff_ms=closed["cutoff_ms"],
                rule=RULE_HYPERLIQUID_NATIVE,
                keep=shared["ohlcv_limit"],
            )
        except ClosedBarHold as e:
            out["hold"] = e.reason
    cache["primary"] = out
    return out


def _shared_decision_regime(shared, selection):
    cache = shared["decision_cache"]
    if "regime" in cache:
        return cache["regime"]
    out = {"payload": None, "strategy": None, "hold": ""}
    if not shared["regime_enabled"]:
        cache["regime"] = out
        return out
    tf = shared["decision_regime_timeframe"]
    try:
        if tf == shared["timeframe"]:
            regime_df = _make_dataframe(selection.rows)
        else:
            regime_sel = _closed_frame_selection(
                shared, shared["symbol"], tf, shared["ohlcv_limit"], selection.boundary_ms, 1)
            regime_df = _make_dataframe(regime_sel.rows)
        payload, _live, strategy_payload = prepare_check_regime(
            regime_df,
            regime_enabled=True,
            period=shared.get("regime_period", 14),
            adx_threshold=shared.get("regime_adx_threshold", 20.0),
            windows_spec=shared["regime_windows_spec"],
            injected_payload_json=None,
        )
        out["payload"], out["strategy"] = payload, strategy_payload
    except ClosedBarHold as e:
        out["hold"] = f"decision regime {tf}: {e.reason}"
    cache["regime"] = out
    return out


HYPERLIQUID_HTF_EXCLUDED = ("delta_neutral_funding", "funding_skew")


def _shared_decision_htf(shared, sym, tf, limit, boundary_ms):
    cache = shared["decision_cache"]
    key = ("htf", sym, tf, limit, boundary_ms)
    if key not in cache:
        try:
            sel = _closed_frame_selection(shared, sym, tf, limit, boundary_ms, 50)
            cache[key] = {"frame": _make_dataframe(sel.rows), "hold": "", "reason": ""}
        except ClosedBarHold as e:
            cache[key] = {"frame": None, "hold": f"higher timeframe {tf}: {e.reason}", "reason": e.reason}
    return cache[key]


def _shared_decision_funding_records(shared, symbol, start_ms, boundary_ms):
    cache = shared["decision_cache"]
    key = ("funding", symbol, int(start_ms), int(boundary_ms))
    if key in cache:
        return cache[key]
    out = {"records": None, "hold": ""}
    market = shared.get("market")
    try:
        if market is not None:
            try:
                records = market_funding_records(market, symbol, start_ms, MarketPayloadError,
                                                 boundary_ms=boundary_ms)
            except MarketPayloadError as e:
                raise ClosedBarHold(str(e))
        else:
            adapter = shared.get("adapter")
            if adapter is None:
                raise ClosedBarHold("no funding source")
            try:
                records = adapter.get_funding_history_range(symbol, start_ms)
            except Exception as e:
                raise ClosedBarHold(f"funding history fetch failed: {e}")
        out["records"] = filter_records_to_boundary(records, boundary_ms)
    except ClosedBarHold as e:
        out["hold"] = f"funding history: {e.reason}"
    cache[key] = out
    return out


RESTING_RULE_REQUEST_KEYS = frozenset({"v", "k_ticks", "sz_decimals", "entry_time_ms", "stop_trigger_px", "hold_reason",
                                       "scanned_through_ms", "prior_reach_px"})


def _request_int(raw, field, minimum=None, maximum=None, allow_none=False):
    if raw is None and allow_none:
        return None
    if isinstance(raw, bool) or not isinstance(raw, int):
        raise ValueError(f"resting_tp_rule.{field} must be an integer, got {raw!r}")
    if (minimum is not None and raw < minimum) or (maximum is not None and raw > maximum):
        raise ValueError(f"resting_tp_rule.{field} is out of range: {raw!r}")
    return raw


def parse_resting_rule_request(raw):
    if raw is None:
        return None
    if isinstance(raw, str):
        try:
            raw = json.loads(raw)
        except ValueError as e:
            raise ValueError(f"resting_tp_rule is not valid JSON: {e}")
    if not isinstance(raw, dict):
        raise ValueError(f"resting_tp_rule must be a JSON object, got {type(raw).__name__}")
    unknown = sorted(set(raw) - RESTING_RULE_REQUEST_KEYS)
    missing = sorted(RESTING_RULE_REQUEST_KEYS - set(raw))
    if unknown or missing:
        raise ValueError(f"resting_tp_rule keys must be exactly {sorted(RESTING_RULE_REQUEST_KEYS)}; unknown={unknown} missing={missing}")
    from close_registry_loader import resting_rule_helpers
    helpers = resting_rule_helpers()
    if _request_int(raw["v"], "v") != helpers.RESTING_TP_RULE_VERSION:
        raise ValueError(f"resting_tp_rule.v {raw['v']!r} is not {helpers.RESTING_TP_RULE_VERSION}")
    if _request_int(raw["k_ticks"], "k_ticks", minimum=1) != helpers.RESTING_TP_TRADE_THROUGH_TICKS:
        raise ValueError(f"resting_tp_rule.k_ticks {raw['k_ticks']!r} is not the shared constant {helpers.RESTING_TP_TRADE_THROUGH_TICKS}")
    stop = raw["stop_trigger_px"]
    if isinstance(stop, bool) or not isinstance(stop, (int, float)) or not math.isfinite(float(stop)) or float(stop) < 0:
        raise ValueError(f"resting_tp_rule.stop_trigger_px must be a finite number >= 0, got {stop!r}")
    if not isinstance(raw["hold_reason"], str):
        raise ValueError(f"resting_tp_rule.hold_reason must be a string, got {raw['hold_reason']!r}")
    scanned_through = _request_int(raw["scanned_through_ms"], "scanned_through_ms", minimum=0)
    prior = raw["prior_reach_px"]
    if prior is not None and (isinstance(prior, bool) or not isinstance(prior, (int, float))
                              or not math.isfinite(float(prior)) or float(prior) <= 0):
        raise ValueError(f"resting_tp_rule.prior_reach_px must be null or a finite number > 0, got {prior!r}")
    if prior is not None and scanned_through == 0:
        raise ValueError("resting_tp_rule.prior_reach_px needs a scanned_through_ms watermark")
    return {
        "scanned_through_ms": scanned_through,
        "prior_reach_px": prior,
        "v": raw["v"],
        "k_ticks": raw["k_ticks"],
        "sz_decimals": _request_int(raw["sz_decimals"], "sz_decimals", minimum=0, maximum=12, allow_none=True),
        "entry_time_ms": _request_int(raw["entry_time_ms"], "entry_time_ms", minimum=0),
        "stop_trigger_px": stop,
        "hold_reason": raw["hold_reason"].strip(),
    }


def _resting_rule_refusal(mode, close_names):
    if mode == "live":
        return "resting_tp_rule is paper-only: the venue decides live take-profit fills"
    from close_registry_loader import resting_rule_helpers
    helpers = resting_rule_helpers()
    for name in close_names or []:
        if name in helpers.RESTING_TP_UNSUPPORTED_CLOSES:
            return f"resting_tp_rule does not support {name}"
    return ""


def _resting_rule_observation(shared, request, side):
    from close_registry_loader import resting_rule_helpers
    helpers = resting_rule_helpers()
    obs = {
        "hold_reason": request["hold_reason"],
        "cutoff_ms": int(shared["closed"]["cutoff_ms"] or 0),
        "entry_bar_open_ms": 0,
        "coverage": "complete",
        "rows": [],
        "timings": [],
        "bars": [],
    }
    if not obs["hold_reason"] and request["entry_time_ms"] <= 0:
        obs["hold_reason"] = "entry_time_unknown"
    if not obs["hold_reason"] and side not in ("long", "short"):
        obs["hold_reason"] = "position_missing"
    if not obs["hold_reason"]:
        primary = _shared_closed_decision(shared)
        if primary["hold"]:
            obs["hold_reason"] = "closed_history_unavailable: " + primary["hold"]
        else:
            selection = primary["selection"]
            entry_ms = request["entry_time_ms"]
            scanned_through = request["scanned_through_ms"]
            interval = int(selection.interval_ms)
            start = None
            entry_idx = None
            for i, timing in enumerate(selection.timings):
                if timing.open_ms <= entry_ms < timing.open_ms + interval:
                    obs["entry_bar_open_ms"] = int(timing.open_ms)
                    if not scanned_through:
                        entry_idx = i
                        start = i
                        break
                if scanned_through and timing.open_ms > scanned_through:
                    start = i
                    break
                if not scanned_through and timing.open_ms > entry_ms:
                    start = i
                    break
            if start is not None:
                if scanned_through:
                    if int(selection.timings[start].open_ms) > scanned_through + interval:
                        obs["coverage"] = "frame_truncated"
                elif entry_idx is None:
                    obs["coverage"] = "frame_truncated"
                obs["rows"] = selection.rows[start:]
                obs["timings"] = selection.timings[start:]
                obs["bars"] = [
                    helpers.resting_rule_bar(
                        timing.open_ms, row[2], row[3], row[4], side,
                        entry_bar=(start + i) == entry_idx, walk_mode=True,
                    )
                    for i, (row, timing) in enumerate(zip(obs["rows"], obs["timings"]))
                ]
    obs["rule"] = helpers.build_resting_rule(
        sz_decimals=request["sz_decimals"], bars=obs["bars"],
        stop_trigger_px=request["stop_trigger_px"], coverage=obs["coverage"],
        prior_reach_px=request["prior_reach_px"],
        held=bool(obs["hold_reason"]), hold_reason=obs["hold_reason"],
    )
    obs["next_scanned_through_ms"] = request["scanned_through_ms"]
    obs["next_reach_px"] = request["prior_reach_px"]
    obs["stop_reached_bar_open_ms"] = 0
    if not obs["hold_reason"]:
        scan = helpers.resting_rule_scan(helpers.resting_rule_input({helpers.RESTING_TP_RULE_KEY: obs["rule"]}), side)
        if scan["last_scanned_open_ms"]:
            obs["next_scanned_through_ms"] = int(scan["last_scanned_open_ms"])
        if scan["best"] is not None:
            obs["next_reach_px"] = float(scan["best"])
        obs["stop_reached_bar_open_ms"] = int(scan["stop_bar"] or 0)
    return obs


def _resting_rule_echo(request, obs, decision):
    evidence = (decision or {}).get("close_resting_fill") or {}
    timings = obs["timings"]
    return {
        "v": request["v"],
        "enabled": True,
        "held": bool(obs["hold_reason"]),
        "hold_reason": obs["hold_reason"],
        "k_ticks": request["k_ticks"],
        "sz_decimals": request["sz_decimals"],
        "cutoff_ms": obs["cutoff_ms"],
        "entry_time_ms": request["entry_time_ms"],
        "entry_bar_open_ms": obs["entry_bar_open_ms"],
        "stop_trigger_px": request["stop_trigger_px"],
        "coverage": obs["coverage"],
        "observed_bars": len(obs["bars"]),
        "first_observed_open_ms": int(timings[0].open_ms) if timings else 0,
        "last_observed_open_ms": int(timings[-1].open_ms) if timings else 0,
        "observed_rows_sha256": rows_sha256(obs["rows"], timings) if timings else "",
        "scanned_through_ms": request["scanned_through_ms"],
        "prior_reach_px": request["prior_reach_px"],
        "next_scanned_through_ms": obs["next_scanned_through_ms"],
        "next_reach_px": obs["next_reach_px"],
        "reach_bar_open_ms": int(evidence.get("reach_bar_open_ms") or 0),
        "stop_reached_bar_open_ms": obs["stop_reached_bar_open_ms"],
        "verdict": str(evidence.get("verdict") or ""),
    }


STOP_ATR_REQUEST_KEYS = frozenset({"v", "timeframe", "period", "method"})
STOP_ATR_VERSION = 1
STOP_ATR_PERIOD = 14
STOP_ATR_METHODS = ("simple", "wilder")


def parse_stop_atr_request(raw):
    if raw is None:
        return None, ""
    if isinstance(raw, str):
        try:
            raw = json.loads(raw)
        except ValueError as e:
            return None, f"request_invalid: stop_atr is not valid JSON: {e}"
    if not isinstance(raw, dict):
        return None, f"request_invalid: stop_atr must be a JSON object, got {type(raw).__name__}"
    unknown = sorted(set(raw) - STOP_ATR_REQUEST_KEYS)
    missing = sorted(STOP_ATR_REQUEST_KEYS - set(raw))
    if unknown or missing:
        return None, f"request_invalid: stop_atr keys must be exactly {sorted(STOP_ATR_REQUEST_KEYS)}; unknown={unknown} missing={missing}"
    v = raw["v"]
    if isinstance(v, bool) or not isinstance(v, int) or v != STOP_ATR_VERSION:
        return None, f"request_invalid: stop_atr.v {v!r} is not {STOP_ATR_VERSION}"
    period = raw["period"]
    if isinstance(period, bool) or not isinstance(period, int) or period != STOP_ATR_PERIOD:
        return None, f"request_invalid: stop_atr.period {period!r} is not {STOP_ATR_PERIOD}"
    method = raw["method"]
    if not isinstance(method, str) or method not in STOP_ATR_METHODS:
        return None, f"request_invalid: stop_atr.method {method!r} is not one of {list(STOP_ATR_METHODS)}"
    timeframe = raw["timeframe"]
    if not isinstance(timeframe, str) or not timeframe.strip():
        return None, f"request_invalid: stop_atr.timeframe {timeframe!r} is not a timeframe"
    return {"v": v, "timeframe": timeframe.strip(), "period": period, "method": method}, ""


def _stop_atr_echo(request, raw, hold_reason="", cutoff_ms=0, selection=None, atr=0.0):
    req = request or {}
    raw = raw if isinstance(raw, dict) else {}
    out = {
        "v": req.get("v", raw.get("v") if isinstance(raw.get("v"), int) and not isinstance(raw.get("v"), bool) else 0),
        "timeframe": req.get("timeframe", raw.get("timeframe") if isinstance(raw.get("timeframe"), str) else ""),
        "period": req.get("period", raw.get("period") if isinstance(raw.get("period"), int) and not isinstance(raw.get("period"), bool) else 0),
        "method": req.get("method", raw.get("method") if isinstance(raw.get("method"), str) else ""),
        "held": bool(hold_reason),
        "hold_reason": hold_reason,
        "cutoff_ms": int(cutoff_ms or 0),
        "bar_open_ms": 0,
        "bar_close_ms": 0,
        "interval_ms": 0,
        "atr": 0.0,
        "rows": 0,
        "input_sha256": "",
    }
    if selection is not None and not hold_reason:
        out["bar_open_ms"] = int(selection.bar_open_ms)
        out["bar_close_ms"] = int(selection.boundary_ms)
        out["interval_ms"] = int(selection.interval_ms)
        out["atr"] = float(atr)
        out["rows"] = len(selection.rows)
        out["input_sha256"] = selection.input_sha256
    return out


def _stop_atr_observation(shared, raw):
    request, invalid = parse_stop_atr_request(raw)
    cutoff_ms = 0
    try:
        cutoff_ms = int((shared.get("closed") or {}).get("cutoff_ms") or 0)
    except (TypeError, ValueError):
        cutoff_ms = 0
    if invalid:
        return _stop_atr_echo(None, raw, hold_reason=invalid, cutoff_ms=cutoff_ms)
    try:
        if request["timeframe"] != shared["timeframe"]:
            return _stop_atr_echo(request, raw, cutoff_ms=cutoff_ms,
                                  hold_reason=f"timeframe_mismatch: requested {request['timeframe']} but the check runs {shared['timeframe']}")
        if not (shared.get("closed") or {}).get("timed"):
            return _stop_atr_echo(request, raw, cutoff_ms=cutoff_ms,
                                  hold_reason="no_timed_frame: the shared state carries no bar timing")
        cache = shared["decision_cache"]
        key = ("stop_atr", request["timeframe"], request["period"], request["method"])
        if key not in cache:
            primary = _shared_closed_decision(shared)
            if primary["hold"]:
                cache[key] = {"hold": "closed_history_unavailable: " + primary["hold"], "selection": None, "atr": 0.0}
            else:
                selection = primary["selection"]
                if len(selection.rows) < request["period"] + 1:
                    cache[key] = {"hold": f"insufficient_closed_history: {len(selection.rows)} closed bars (need {request['period'] + 1})",
                                  "selection": None, "atr": 0.0}
                else:
                    value = latest_atr(_make_dataframe(selection.rows), request["period"], request["method"])
                    if not (isinstance(value, float) and math.isfinite(value) and value > 0):
                        cache[key] = {"hold": f"atr_unusable: {value!r}", "selection": None, "atr": 0.0}
                    else:
                        cache[key] = {"hold": "", "selection": selection, "atr": value}
        found = cache[key]
        return _stop_atr_echo(request, raw, hold_reason=found["hold"], cutoff_ms=cutoff_ms,
                              selection=found["selection"], atr=found["atr"])
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        return _stop_atr_echo(request, raw, cutoff_ms=cutoff_ms, hold_reason=f"observation_failed: {e}")


def evaluate_signal_slot(shared, slot, deps=None, admission=None):
    if deps is None:
        deps = _signal_check_deps()
    if admission is None:
        admission = slot_admission(slot, deps)

    strategy_name = slot["strategy"]
    mode = slot.get("mode") or shared.get("mode") or "paper"
    open_strategy = slot.get("open_strategy") or None
    close_strategies = slot.get("close_strategies") or None
    close_params_by_name = slot.get("close_params_by_name") or None
    close_owner = slot.get("close_owner") or None
    strategy_params_override = slot.get("params") or None
    position_side = slot.get("position_side") or ""
    position_ctx = slot.get("position_ctx") or None
    if position_ctx:
        position_ctx = {**position_ctx, "tp_model": TP_MODEL_RESTING_LIMIT}
    htf_filter_enabled = bool(slot.get("htf_filter"))
    regime_atr_window = slot.get("regime_atr_window") or ""
    invert_present = "invert_open_signal" in slot
    invert_open_signal = deps.parse_invert_open_signal(slot.get("invert_open_signal")) if invert_present else False
    open_side_present = "open_side" in slot
    open_side = deps.parse_open_side(slot.get("open_side")) if open_side_present else None
    if open_side_present and invert_present:
        raise ValueError("open_side cannot be combined with invert_open_signal")
    if open_side_present and slot.get("closed_bar_decisions") is True:
        raise ValueError("open_side cannot be combined with closed_bar_decisions")

    _validate_slot_strategy_names(deps, strategy_name, open_strategy, close_strategies, admission,
                                  strategy_params_override, close_params_by_name, shared.get("timeframe"),
                                  research_route=shared.get("market") is not None)
    resting_request = parse_resting_rule_request(slot.get("resting_tp_rule"))
    if resting_request is not None:
        refusal = _resting_rule_refusal(mode, deps.parse_close_strategies(close_strategies))
        if refusal:
            raise ValueError(refusal)
        if not shared["closed"].get("timed"):
            raise ValueError("resting_tp_rule slot reached a shared state built without bar timing")

    symbol = shared["symbol"]
    timeframe = shared["timeframe"]
    atr_method = shared["atr_method"]
    df = shared["df"].copy()

    open_close_enabled = bool(open_strategy or close_strategies or close_owner or invert_present or open_side_present)
    funding_aware_name = open_strategy or strategy_name
    closed_bar = slot.get("closed_bar_decisions") is True
    if closed_bar:
        for name in (strategy_name, funding_aware_name):
            why = unsupported_open_strategy_reason(name)
            if why:
                raise ValueError(f"closed_bar_decisions does not support {name}: {why}")
        if not shared["closed"]["requested"]:
            raise ValueError("closed_bar_decisions slot reached a shared state built without bar timing")

    stdout_regime, live_regime, strategy_regime = prepare_check_regime(
        df,
        regime_enabled=shared["regime_enabled"],
        period=shared.get("regime_period", 14),
        adx_threshold=shared.get("regime_adx_threshold", 20.0),
        windows_spec=shared["regime_windows_spec"],
        atr_window=regime_atr_window,
        injected_payload_json=shared["regime_payload_json"],
    )
    live_regime, strategy_regime, override_echo = apply_regime_override(
        stdout_regime, live_regime, strategy_regime, slot.get("regime_override"), atr_window=regime_atr_window)

    closed_meta = None
    decision_regime_payload = None
    decision_df = df
    protection_params = None
    htf_closed = None
    htf_applies = htf_filter_enabled and funding_aware_name not in HYPERLIQUID_HTF_EXCLUDED
    htf_block = None
    if htf_filter_enabled and not htf_applies:
        htf_block = htf_skipped_block(timeframe, funding_aware_name)
    if closed_bar:
        primary = _shared_closed_decision(shared)
        hold = primary["hold"]
        selection = primary["selection"]
        decision_params = {}
        if not hold:
            boundary = selection.boundary_ms
            if funding_aware_name == "funding_skew":
                funding = _shared_decision_funding_records(
                    shared, symbol, int(selection.rows[0][0]), boundary)
                hold = funding["hold"]
                if not hold and funding["records"]:
                    decision_params["funding_records"] = funding["records"]
            if funding_aware_name == MACRO_EVENT_STRATEGY:
                decision_params.update(_shared_macro_inputs(shared, symbol, strategy_params_override))
            if funding_aware_name == VOLUME_PROFILE_STRATEGY:
                decision_params["volume_profile_observations"] = _shared_volume_profile(shared, symbol)
            if funding_aware_name == PREMIUM_STRATEGY:
                decision_params["premium_observations"] = _shared_premium(shared, symbol)
            if funding_aware_name in TRADE_FLOW_STRATEGIES:
                decision_params["trade_flow_observations"] = _shared_trade_flow(shared, symbol)
            if funding_aware_name == SWEEP_ABSORPTION_STRATEGY:
                decision_params["htf_candles"] = _shared_htf_candles(shared, symbol, boundary)
        if not hold:
            regime_view = _shared_decision_regime(shared, selection)
            hold = regime_view["hold"]
            decision_regime_payload = regime_view["payload"]
            decision_strategy_regime = regime_view["strategy"]
            if shared["regime_enabled"]:
                _decision_live, decision_strategy_regime, decision_echo = apply_regime_override(
                    decision_regime_payload, "", decision_strategy_regime, slot.get("regime_override"))
                if override_echo is not None and decision_echo is not None:
                    override_echo["decision_applied"] = decision_echo["applied"]
            decision_params["regime"] = decision_strategy_regime if shared["regime_enabled"] else strategy_regime
        if not hold and htf_applies:
            htf_tf = get_default_htf(timeframe)
            htf_closed = _shared_decision_htf(shared, symbol, htf_tf, 60, selection.boundary_ms)
            hold = htf_closed["hold"]
            if hold:
                htf_block = htf_unavailable_block(symbol, htf_tf, htf_closed["reason"])
        protection_params = {"regime": strategy_regime}
        if strategy_params_override:
            protection_params = {**strategy_params_override, **protection_params}
        protection_params.update(_sealed_protection_inputs(shared, symbol, funding_aware_name, strategy_params_override))
        if hold:
            closed_meta = hold_metadata(hold, shared["closed"]["cutoff_ms"])
            decision_regime_payload = None
            decision_df = None
            strategy_params = {}
            print(f"Closed-bar decision held for {symbol} {timeframe}: {hold}", file=sys.stderr)
            if htf_applies and htf_block is None:
                htf_block = htf_not_evaluated_block(
                    timeframe, f"the closed-bar decision held before the higher-timeframe filter ran: {hold}")
        else:
            closed_meta = selection.metadata()
            decision_df = _frame_with_cadence(selection.rows, timeframe, selection.timings)
            decision_df.attrs[FRAME_DECISION_TIME_ATTR] = {
                "cutoff_ms": int(selection.cutoff_ms), "boundary_ms": int(selection.boundary_ms)}
            strategy_params = decision_params
            if funding_aware_name == LEAD_LAG_STRATEGY:
                lead_df, strategy_params["leader_context"] = _shared_lead_lag_inputs(
                    shared, symbol, deps.get_strategy, strategy_params_override)
                if lead_df is not None:
                    decision_df = lead_df
    else:
        strategy_params = {}
        if strategy_name == "delta_neutral_funding":
            strategy_params.update(_shared_funding_scalar(shared, symbol))
        if funding_aware_name == "funding_skew":
            records = _shared_funding_records(shared, symbol)
            if records:
                strategy_params["funding_records"] = records
        if funding_aware_name == OPEN_INTEREST_STRATEGY:
            strategy_params["open_interest_observations"] = _shared_open_interest(shared, symbol)
        if funding_aware_name in TRADE_FLOW_STRATEGIES:
            strategy_params["trade_flow_observations"] = _shared_trade_flow(shared, symbol)
        if funding_aware_name == SWEEP_ABSORPTION_STRATEGY:
            strategy_params["htf_candles"] = _shared_htf_candles(shared, symbol)
        if funding_aware_name == VOLUME_PROFILE_STRATEGY:
            strategy_params["volume_profile_observations"] = _shared_volume_profile(shared, symbol)
        if funding_aware_name == PREMIUM_STRATEGY:
            strategy_params["premium_observations"] = _shared_premium(shared, symbol)
        if funding_aware_name == BOOK_STRATEGY:
            strategy_params["l2_book_observations"] = _shared_l2_book(shared, symbol)
        if funding_aware_name == MACRO_EVENT_STRATEGY:
            strategy_params.update(_shared_macro_inputs(shared, symbol, strategy_params_override))
        if funding_aware_name == LEAD_LAG_STRATEGY:
            lead_df, strategy_params["leader_context"] = _shared_lead_lag_inputs(
                shared, symbol, deps.get_strategy, strategy_params_override)
            if lead_df is not None:
                decision_df = lead_df
        strategy_params["regime"] = strategy_regime
    if strategy_params_override:
        merged = {**strategy_params_override, **strategy_params}
        strategy_params = merged
    decision = None
    resting_obs = None
    if resting_request is not None:
        resting_obs = _resting_rule_observation(
            shared, resting_request, str((position_ctx or {}).get("side") or position_side or "").strip().lower())
        if resting_obs["hold_reason"]:
            print(f"Resting take-profit rule held for {symbol} {timeframe}: {resting_obs['hold_reason']}", file=sys.stderr)
    if open_close_enabled:
        market_ctx = {"mark_price": float(df["close"].iloc[-1])}
        atr_now = shared["atr"]
        if atr_now > 0:
            market_ctx["atr"] = atr_now
        if live_regime:
            market_ctx["regime"] = live_regime
        if resting_obs is not None:
            market_ctx["resting_tp_rule"] = resting_obs["rule"]
        evaluation = deps.evaluate_open_close(
            deps.apply_strategy,
            deps.get_strategy,
            decision_df,
            strategy_name,
            open_strategy,
            deps.parse_close_strategies(close_strategies),
            position_side,
            strategy_params or None,
            position_ctx,
            close_evaluate=deps.close_evaluate,
            market_ctx=market_ctx,
            close_params_by_name=close_params_by_name,
            close_owner=close_owner,
            invert_open_signal=invert_open_signal,
            **({"protection_df": df, "protection_params": protection_params} if closed_bar else {}),
        )
        result_df = evaluation.open_result_df
        signal = evaluation.open_signal
    elif decision_df is not None:
        result_df = deps.apply_strategy(strategy_name, decision_df, strategy_params or None)
        signal = deps.normalize_signal(result_df.iloc[-1].get("signal", 0))
    else:
        deps.get_strategy(strategy_name)
        result_df = None
        signal = 0

    last = None
    if result_df is not None and not result_df.empty:
        ensure_atr_indicator(result_df, method=atr_method)
        last = result_df.iloc[-1]
    if closed_bar:
        price = float(df["close"].iloc[-1])
    else:
        price = float(last["close"])

    if open_side_present:
        signal = deps.apply_open_side(signal, open_side)

    htf_indicators = {}
    if decision_df is not None and htf_applies and htf_block is None:
        if closed_bar:
            _fetch_htf = htf_closed_fetcher(htf_closed["frame"])
        else:
            def _fetch_htf(sym, tf, limit):
                return _shared_htf_frame(shared, sym, tf, limit)

        signal, htf_block, htf_indicators = run_htf_filter(signal, symbol, timeframe, _fetch_htf)
    if htf_filter_enabled and htf_block is None:
        htf_block = htf_not_evaluated_block(timeframe, "the check produced no decision frame for the higher-timeframe filter")

    if shared["price_override"] > 0:
        price = shared["price_override"]

    close_gate_input = None
    if open_close_enabled:
        decision = deps.finalize_decision(evaluation, position_side, signal, invert_open_signal)
        if mode == "live" and 0 < float(decision.get("close_fraction", 0.0) or 0.0) < 1:
            lot_decimals = resolve_venue_lot_decimals(shared, symbol)
            close_gate_input = {"lot_decimals": lot_decimals}
            gated = apply_venue_close_gate(
                decision, position_ctx, price,
                lot_decimals,
                _venue_min_order_notional_usd(),
                position_side,
                min_notional_margin=_venue_min_order_notional_margin(),
            )
            if gated is not decision:
                detail = gated["close_gate_detail"]
                print(
                    f"Venue close gate: {symbol} close_fraction {decision['close_fraction']:.6g} -> 0 "
                    f"(requested {detail['requested_qty']:.10g}, floored {detail['floored_qty']:.10g} "
                    f"at {detail['lot_decimals']} decimals, notional {detail['notional_usd']}, "
                    f"min {detail['min_notional_usd']}, gate {detail['gate_threshold_usd']:.4g})",
                    file=sys.stderr,
                )
                decision = gated
        signal = decision["signal"]

    indicators = {}
    indicator_labels = {}
    skip_cols = {
        "open", "high", "low", "close", "volume",
        "timestamp", "signal", "position", "datetime",
    }
    if last is not None:
        for col in result_df.columns:
            if col in skip_cols:
                continue
            val = last.get(col)
            if col in TEXT_INDICATOR_COLUMNS:
                if isinstance(val, str):
                    indicator_labels[col] = val
                continue
            if val is not None:
                try:
                    fval = float(val)
                    if math.isfinite(fval):
                        indicators[col] = (fval if col.startswith(FULL_PRECISION_INDICATOR_PREFIXES)
                                           else round(fval, 6))
                except (ValueError, TypeError):
                    pass

    indicators.update(htf_indicators)

    output = {
        "strategy": strategy_name,
        "symbol": symbol,
        "timeframe": timeframe,
        "signal": signal,
        "price": price,
        "indicators": indicators,
        "regime": stdout_regime,
        "mode": mode,
        "platform": "hyperliquid",
        "timestamp": datetime.now(timezone.utc).isoformat(),
    }
    if indicator_labels:
        output["indicator_labels"] = indicator_labels
    if decision:
        output.update(decision)
    if close_gate_input is not None:
        output["close_gate_input"] = close_gate_input
    if open_side_present:
        output["open_side_applied"] = open_side
    if htf_block is not None:
        output["htf_filter"] = htf_block
    if resting_request is not None:
        output["resting_tp_rule"] = _resting_rule_echo(resting_request, resting_obs, decision)
    if closed_meta is not None:
        output["closed_bar_decision"] = closed_meta
        if decision_regime_payload is not None:
            output["decision_regime"] = decision_regime_payload
    if override_echo is not None:
        output["regime_override"] = override_echo
    if "stop_atr" in slot:
        output["stop_atr"] = _stop_atr_observation(shared, slot.get("stop_atr"))
    return output


def run_signal_check(strategy_name, symbol, timeframe, mode, htf_filter_enabled=False,
                     strategy_params_override=None, open_strategy=None,
                     close_strategies=None,
                     position_side="", position_ctx=None,
                     regime_enabled=False, regime_windows_spec=None, ohlcv_limit=200, regime_atr_window="",
                     regime_payload_json=None,
                     close_params_by_name=None,
                     atr_method="simple",
                     mark_price=0.0,
                     market=None,
                     close_owner=None,
                     invert_open_signal=None,
                     open_side=None,
                     mode_args=None,
                     closed_bar=False,
                     decision_regime_timeframe="",
                     resting_tp_rule=None,
                     regime_override=None,
                     stop_atr=None):
    try:
        deps = _signal_check_deps()
        from strategy_composition import parse_allow_no_edge_tokens
        admission = (deps.parse_raw_gate_mode(mode_args), parse_allow_no_edge_tokens(mode_args))
        _validate_slot_strategy_names(deps, strategy_name, open_strategy, close_strategies, admission,
                                      strategy_params_override, close_params_by_name, timeframe,
                                      research_route=market is not None)

        adapter = None
        if market is None:
            from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter

            adapter = HyperliquidExchangeAdapter()

        shared = build_shared_signal_state(
            symbol, timeframe,
            adapter=adapter,
            ohlcv_limit=ohlcv_limit,
            atr_method=atr_method,
            mark_price=mark_price,
            regime_enabled=regime_enabled,
            regime_windows_spec=regime_windows_spec,
            regime_payload_json=regime_payload_json,
            mode=mode,
            market=market,
            closed_bar=closed_bar,
            decision_regime_timeframe=decision_regime_timeframe,
            timed_rows=resting_tp_rule is not None or stop_atr is not None,
        )
        slot = {
            "id": strategy_name,
            "strategy": strategy_name,
            "mode": mode,
            "htf_filter": htf_filter_enabled,
            "params": strategy_params_override,
            "open_strategy": open_strategy,
            "close_strategies": close_strategies,
            "close_params_by_name": close_params_by_name,
            "close_owner": close_owner,
            "position_side": position_side,
            "position_ctx": position_ctx,
            "regime_atr_window": regime_atr_window,
        }
        if invert_open_signal is not None:
            slot["invert_open_signal"] = invert_open_signal
        if open_side is not None:
            slot["open_side"] = open_side
        if closed_bar:
            slot["closed_bar_decisions"] = True
        if resting_tp_rule is not None:
            slot["resting_tp_rule"] = resting_tp_rule
        if regime_override is not None:
            slot["regime_override"] = regime_override
        if stop_atr is not None:
            slot["stop_atr"] = stop_atr
        output = evaluate_signal_slot(shared, slot, deps=deps, admission=admission)
        print(json.dumps(output, cls=SafeEncoder))

    except InsufficientCandlesError as e:
        print(json.dumps({
            "strategy": strategy_name,
            "symbol": symbol,
            "timeframe": timeframe,
            "signal": 0,
            "price": 0,
            "indicators": {},
            "mode": mode,
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": str(e),
        }, cls=SafeEncoder))
        sys.exit(1)
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        print(json.dumps({
            "strategy": strategy_name,
            "symbol": symbol,
            "timeframe": timeframe,
            "signal": 0,
            "price": 0,
            "indicators": {},
            "regime": None,
            "mode": mode,
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": str(e),
        }, cls=SafeEncoder))
        sys.exit(1)


def parse_batch_slots(raw_stdin):
    slots, _market = parse_batch_request(raw_stdin)
    return slots


def parse_market_stdin(raw_stdin):
    payload = json.loads(raw_stdin)
    if not isinstance(payload, dict):
        raise ValueError("market stdin payload must be a JSON object")
    version = int(payload.get("v", BATCH_PROTOCOL_VERSION_MARKET))
    if version != BATCH_PROTOCOL_VERSION_MARKET:
        raise ValueError(f"--market-stdin requires envelope version {BATCH_PROTOCOL_VERSION_MARKET}, got {version}")
    market = payload.get("market")
    validate_market_payload(market, MarketPayloadError)
    return market


def parse_batch_request(raw_stdin):
    payload = json.loads(raw_stdin)
    if not isinstance(payload, dict):
        raise ValueError("batch payload must be a JSON object")
    version = int(payload.get("v", BATCH_PROTOCOL_VERSION))
    if version not in BATCH_PROTOCOL_VERSIONS:
        raise ValueError(f"unsupported batch protocol version {version}")
    market = payload.get("market")
    if version >= BATCH_PROTOCOL_VERSION_MARKET:
        if not isinstance(market, dict):
            raise ValueError(
                f"batch protocol version {version} requires a 'market' object")
    elif market is not None:
        raise ValueError(
            f"batch protocol version {version} must not carry a 'market' object")
    slots = payload.get("slots")
    if not isinstance(slots, list) or not slots:
        raise ValueError("batch payload must carry a non-empty 'slots' array")
    seen = set()
    out = []
    for idx, slot in enumerate(slots):
        if not isinstance(slot, dict):
            raise ValueError(f"slot {idx} must be a JSON object")
        slot_id = str(slot.get("id") or "").strip()
        if not slot_id:
            raise ValueError(f"slot {idx} is missing 'id'")
        if slot_id in seen:
            raise ValueError(f"duplicate slot id {slot_id!r}")
        seen.add(slot_id)
        if "mode_args" in slot:
            mode_args = slot["mode_args"]
            if not isinstance(mode_args, list) or not all(isinstance(t, str) for t in mode_args):
                raise ValueError(f"slot {slot_id!r} mode_args must be a list of strings, got {mode_args!r}")
        if "allow_no_edge" in slot and not isinstance(slot["allow_no_edge"], bool):
            raise ValueError(f"slot {slot_id!r} allow_no_edge must be a JSON boolean, got {slot['allow_no_edge']!r}")
        if "closed_bar_decisions" in slot and not isinstance(slot["closed_bar_decisions"], bool):
            raise ValueError(f"slot {slot_id!r} closed_bar_decisions must be a JSON boolean, got {slot['closed_bar_decisions']!r}")
        if "resting_tp_rule" in slot and not isinstance(slot["resting_tp_rule"], dict):
            raise ValueError(f"slot {slot_id!r} resting_tp_rule must be a JSON object, got {slot['resting_tp_rule']!r}")
        refs = slot.get("strategy_refs")
        if refs:
            from strategy_composition import parse_strategy_refs_arg
            parsed = parse_strategy_refs_arg(refs if isinstance(refs, str) else json.dumps(refs), validate_open_side=False)
            if parsed:
                slot = dict(slot)
                slot["open_strategy"] = parsed["open_name"]
                slot["close_strategies"] = parsed["close_csv"]
                slot["params"] = parsed["open_params"]
                slot["close_params_by_name"] = parsed["close_params_by_name"]
                slot["close_owner"] = parsed["close_owner"]
                if "invert_open_signal" in parsed:
                    slot["invert_open_signal"] = parsed["invert_open_signal"]
                if "open_side" in parsed:
                    slot["open_side"] = parsed["open_side"]
                if "regime_override" in parsed:
                    slot["regime_override"] = parsed["regime_override"]
        if not str(slot.get("strategy") or "").strip():
            raise ValueError(f"slot {slot_id!r} is missing 'strategy'")
        out.append(slot)
    return out, market


def _batch_slot_error(slot, symbol, timeframe, message):
    return {
        "id": slot.get("id", ""),
        "strategy": slot.get("strategy", ""),
        "symbol": symbol,
        "timeframe": timeframe,
        "signal": 0,
        "price": 0,
        "indicators": {},
        "regime": None,
        "mode": slot.get("mode") or "paper",
        "platform": "hyperliquid",
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "error": message,
    }


def run_batch_signal_check(symbol, timeframe, slots, *, ohlcv_limit=200, atr_method="simple",
                           mark_price=0.0, regime_enabled=False, regime_windows_spec=None,
                           regime_payload_json=None, adapter=None, df=None, market=None,
                           decision_regime_timeframe=""):
    envelope = {
        "platform": "hyperliquid",
        "symbol": symbol,
        "timeframe": timeframe,
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "error": "",
        "error_scope": "",
        "results": [],
    }
    try:
        deps = _signal_check_deps()
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        envelope["error"] = str(e)
        envelope["error_scope"] = "shared_state"
        return envelope, 1

    preflight_errors = {}
    for idx, slot in enumerate(slots):
        try:
            preflight_signal_slot(slot, deps, timeframe, research_route=market is not None)
        except Exception as e:
            traceback.print_exc(file=sys.stderr)
            preflight_errors[idx] = str(e)

    if slots and len(preflight_errors) == len(slots):
        for idx, slot in enumerate(slots):
            envelope["results"].append(_batch_slot_error(slot, symbol, timeframe, preflight_errors[idx]))
        return envelope, 1

    try:
        if market is not None:
            adapter = None
            df = None
        elif adapter is None and df is None:
            from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
            adapter = HyperliquidExchangeAdapter()
        shared = build_shared_signal_state(
            symbol, timeframe,
            adapter=adapter,
            df=df,
            ohlcv_limit=ohlcv_limit,
            atr_method=atr_method,
            mark_price=mark_price,
            regime_enabled=regime_enabled,
            regime_windows_spec=regime_windows_spec,
            regime_payload_json=regime_payload_json,
            market=market,
            closed_bar=any(slot.get("closed_bar_decisions") is True for slot in slots),
            decision_regime_timeframe=decision_regime_timeframe,
            timed_rows=any("resting_tp_rule" in slot or "stop_atr" in slot for slot in slots),
        )
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        envelope["error"] = str(e)
        envelope["error_scope"] = "shared_state"
        return envelope, 1

    failed = False
    for idx, slot in enumerate(slots):
        if idx in preflight_errors:
            failed = True
            envelope["results"].append(
                _batch_slot_error(slot, symbol, timeframe, preflight_errors[idx]))
            continue
        try:
            output = evaluate_signal_slot(shared, slot, deps=deps)
            output["id"] = slot.get("id", "")
            envelope["results"].append(output)
        except Exception as e:
            traceback.print_exc(file=sys.stderr)
            failed = True
            envelope["results"].append(
                _batch_slot_error(slot, symbol, timeframe, str(e)))
    return envelope, (1 if failed else 0)


def _classify_sl_response(sdk_response: dict):
    try:
        statuses = sdk_response.get("response", {}).get("data", {}).get("statuses", [])
        if not statuses:
            return ("missing", None)
        status = statuses[0] if isinstance(statuses[0], dict) else {}
        if "resting" in status and isinstance(status["resting"], dict):
            oid = status["resting"].get("oid")
            return ("resting", int(oid) if oid is not None else 0)
        if "filled" in status and isinstance(status["filled"], dict):
            oid = status["filled"].get("oid")
            return ("filled", int(oid) if oid is not None else 0)
        if "error" in status:
            return ("error", str(status["error"]))
    except Exception as e:
        return ("error", f"_classify_sl_response: {e}")
    return ("missing", None)


def _venue_order_refusal(sdk_response):
    if not isinstance(sdk_response, dict):
        return ""
    if sdk_response.get("status") == "err":
        return str(sdk_response.get("response") or "the venue refused the order")
    response = sdk_response.get("response")
    data = response.get("data") if isinstance(response, dict) else None
    statuses = data.get("statuses") if isinstance(data, dict) else None
    first = statuses[0] if isinstance(statuses, list) and statuses else None
    if isinstance(first, dict) and "error" in first:
        return str(first["error"])
    return ""


def _prove_stop_fill(adapter, evidence, oid, size, since_ms):
    for attempt in range(3):
        if attempt:
            time.sleep(0.5)
        try:
            lookup = adapter.lookup_fill_fee_by_oid(oid, since_ms)
            qty, notional, fee, count, _ = _aggregate_recovery_fills((lookup or {}).get("fills"), oid=oid)
        except Exception as fe:
            print(f"[WARN] the fills of stop order {oid} are unreadable: {fe}", file=sys.stderr)
            return
        if count == 0:
            return
        evidence.update({"fill_qty": qty, "fill_avg_px": notional / qty, "fill_fee": fee, "fill_proven": True})
        if qty >= size * (1 - 1e-6):
            return


def _preflight_entry(adapter, leverage=False, cancels=0, order=True, stop=False):
    base_url = getattr(adapter, "_base_url", "")
    info, exchange = f"{base_url}/info", f"{base_url}/exchange"
    plan = []
    if leverage:
        plan.append({"url": exchange, "kind": "exchange", "type": "updateLeverage"})
    plan.extend({"url": exchange, "kind": "exchange", "type": "cancel", "n": 1} for _ in range(cancels))
    if order:
        plan.append({"url": info, "kind": "info", "type": "allMids"})
    plan.append({"url": exchange, "kind": "exchange", "type": "order", "n": 1})
    if stop:
        plan.append({"url": exchange, "kind": "exchange", "type": "order", "n": 1, "reduce_only": True, "trigger": True})
    hl_request_channel.preflight(plan)


def _initial_stop_evidence(adapter, sl_resp, size, trigger_px, stop_cloid, since_ms):
    evidence = {"outcome": "unknown", "requested_size": size, "requested_trigger_px": trigger_px}
    if stop_cloid:
        evidence["client_order_id"] = stop_cloid
    kind, payload = _classify_sl_response(sl_resp) if isinstance(sl_resp, dict) else ("missing", None)
    refusal = _venue_order_refusal(sl_resp)
    if refusal:
        evidence.update({"outcome": "rejected", "detail": refusal})
        return evidence
    if kind in ("resting", "filled") and payload and payload > 0:
        evidence.update({"outcome": kind, "order_id": payload})
        if kind == "filled":
            _prove_stop_fill(adapter, evidence, payload, size, since_ms)
        return evidence
    if not stop_cloid:
        return evidence
    try:
        found = _order_status_evidence(adapter.query_order_by_cloid(stop_cloid))
    except Exception as qe:
        print(f"[WARN] the client id lookup of the stop failed: {qe}", file=sys.stderr)
        return evidence
    if not found["found"]:
        return evidence
    status = found["status"]
    evidence.update({"order_id": found["oid"], "status": status})
    if status == "open" and found["executed_sz"] == 0:
        evidence["outcome"] = "resting"
    elif status == "filled":
        evidence["outcome"] = "filled"
        _prove_stop_fill(adapter, evidence, found["oid"], size, since_ms)
    elif found["terminal"] and found["executed_sz"] == 0 and re.search(r"(?i)cancel|reject", status):
        evidence.update({"outcome": "rejected", "detail": f"the venue shows order {found['oid']} as {status}"})
    return evidence


def _resolve_placement_by_book_diff(adapter, symbol, pre_oids, label="SL"):
    if pre_oids is None:
        return ("unknown", None)
    try:
        now_oids = adapter.open_order_oids(symbol)
    except Exception as oe:
        print(f"[WARN] outcome-unknown {label} placement: open_order_oids({symbol}) re-read failed: {oe}", file=sys.stderr)
        return ("unknown", None)
    if now_oids is None:
        return ("unknown", None)
    fresh = [int(o) for o in now_oids if int(o) not in pre_oids]
    if len(fresh) == 1:
        print(f"[WARN] unreadable {label} placement response resolved to resting oid={fresh[0]}", file=sys.stderr)
        return ("resting", fresh[0])
    if not fresh:
        return ("none", None)
    return ("unknown", None)


def _resolve_sl_placement_by_book_diff(adapter, symbol, pre_oids):
    return _resolve_placement_by_book_diff(adapter, symbol, pre_oids, label="SL")


def _snapshot_open_oids(adapter, symbol):
    try:
        oids = adapter.open_order_oids(symbol)
    except Exception as oe:
        print(f"[WARN] pre-placement open_order_oids({symbol}) failed: {oe}; an unreadable placement will not be resolvable", file=sys.stderr)
        return None
    if oids is None:
        return None
    return set(int(o) for o in oids)


def _classify_cancel_response(sdk_response):
    try:
        if not isinstance(sdk_response, dict):
            return ("error", f"unexpected cancel response: {sdk_response}")
        if sdk_response.get("status") != "ok":
            return ("error", str(sdk_response))
        data = sdk_response.get("response", {}).get("data", {})
        statuses = data.get("statuses") if isinstance(data, dict) else None
        if not isinstance(statuses, list) or not statuses:
            return ("error", f"cancel returned no per-order status: {sdk_response}")
        for st in statuses:
            if isinstance(st, dict) and "error" in st:
                return ("error", str(st["error"]))
        return ("ok", "")
    except Exception as e:
        return ("error", f"_classify_cancel_response: {e}")


def _extract_execute_fill(sdk_response):
    if not isinstance(sdk_response, dict):
        return None, f"exchange returned no usable order response: {sdk_response!r}", "unknown"
    if sdk_response.get("status") != "ok":
        return None, f"exchange rejected order: {sdk_response}", "rejected"

    response = sdk_response.get("response")
    data = response.get("data") if isinstance(response, dict) else None
    statuses = data.get("statuses") if isinstance(data, dict) else None
    if not isinstance(statuses, list) or not statuses:
        return None, "exchange returned no order status", "unknown"

    status = statuses[0]
    if not isinstance(status, dict):
        return None, "exchange returned a malformed order status", "unknown"
    if "error" in status:
        return None, f"exchange rejected order: {status['error']}", "rejected"
    if "filled" not in status or not isinstance(status["filled"], dict):
        return None, "exchange returned no filled status", "unknown"

    filled = status["filled"]
    raw_avg_px = filled.get("avgPx")
    raw_total_sz = filled.get("totalSz")
    try:
        avg_px = float(raw_avg_px)
        total_sz = float(raw_total_sz)
    except (TypeError, ValueError):
        return None, f"exchange returned malformed fill values (avgPx={raw_avg_px!r}, totalSz={raw_total_sz!r})", "unknown"
    if not math.isfinite(avg_px) or not math.isfinite(total_sz):
        return None, f"exchange returned malformed fill values (avgPx={raw_avg_px!r}, totalSz={raw_total_sz!r})", "unknown"
    if total_sz == 0:
        return None, f"exchange returned no confirmed fill (sz={total_sz:.8f} px={avg_px:.8f})", "rejected"
    if avg_px <= 0 or total_sz < 0:
        return None, f"exchange returned no confirmed fill (sz={total_sz:.8f} px={avg_px:.8f})", "unknown"

    fill = {"avg_px": avg_px, "total_sz": total_sz}
    oid = filled.get("oid")
    if oid is not None:
        try:
            fill["oid"] = int(oid)
        except (TypeError, ValueError):
            print(f"[WARN] ignoring malformed fill oid={oid!r}", file=sys.stderr)
    fee = filled.get("fee")
    if fee is not None:
        try:
            parsed_fee = float(fee)
            if math.isfinite(parsed_fee):
                fill["fee"] = parsed_fee
        except (TypeError, ValueError):
            print(f"[WARN] ignoring malformed fill fee={fee!r}", file=sys.stderr)
    return fill, "", "filled"


def _add_execute_cancel_metadata(payload, cancel_err, cancel_succeeded, cancel_succeeded_oids, cancel_failed_oids):
    if cancel_err:
        payload["cancel_stop_loss_error"] = cancel_err
    if cancel_succeeded:
        payload["cancel_stop_loss_succeeded"] = True
    if cancel_succeeded_oids:
        payload["cancel_stop_loss_succeeded_oids"] = cancel_succeeded_oids
    if cancel_failed_oids:
        payload["cancel_stop_loss_failed_oids"] = cancel_failed_oids


def _oid_is_open(open_oids: set[int] | None, oid: int) -> bool:
    return oid > 0 and open_oids is not None and int(oid) in open_oids


def _stop_trigger_looser(side: str, candidate: float, requested: float) -> bool:
    eps = abs(requested) * 1e-9
    if side == "long":
        return candidate < requested - eps
    return candidate > requested + eps


def _preserved_stop_trigger_px(adapter, symbol: str, side: str, requested: float, preserve_moved_stop: bool):
    rounded = adapter.round_perps_trigger_px(symbol, requested)
    valid = isinstance(rounded, (int, float)) and math.isfinite(rounded) and rounded > 0
    if valid and not (preserve_moved_stop and _stop_trigger_looser(side, rounded, requested)):
        return rounded
    if not preserve_moved_stop:
        return None
    tick = adapter.perps_trigger_px_tick(symbol, requested)
    if not isinstance(tick, (int, float)) or not math.isfinite(tick) or tick <= 0:
        return None
    stepped = requested + tick if side == "long" else requested - tick
    if stepped <= 0:
        return None
    nudged = adapter.round_perps_trigger_px(symbol, stepped)
    if not isinstance(nudged, (int, float)) or not math.isfinite(nudged) or nudged <= 0:
        return None
    if _stop_trigger_looser(side, nudged, requested):
        return None
    return nudged


def _oid_filled_externally(adapter, oid: int, since_ms: int, fill_hints=None) -> dict:
    if oid <= 0:
        return {"filled": False}
    if fill_hints is not None:
        hint = fill_hints.get(int(oid))
        if hint is not None and hint.get("filled"):
            return {
                "filled": True,
                "fee": float(hint.get("fee", 0) or 0),
                "closed_pnl": float(hint.get("closed_pnl", 0) or 0),
                "count": int(hint.get("count", 0) or 0),
            }
    try:
        lookup = adapter.lookup_fill_fee_by_oid(int(oid), since_ms)
    except Exception as e:
        print(f"[WARN] userFills lookup({oid}) failed: {e}", file=sys.stderr)
        return {"filled": False, "error": str(e)}
    if not lookup:
        return {"filled": False}
    return {
        "filled": True,
        "fee": float(lookup.get("fee", 0) or 0),
        "closed_pnl": float(lookup.get("closed_pnl", 0) or 0),
        "count": int(lookup.get("count", 0) or 0),
    }


def _normalize_tp_tiers(tp_tiers=None, tp1_atr_mult=0.0, tp1_fraction=0.0, tp2_atr_mult=0.0):
    raw_tiers = tp_tiers
    if raw_tiers is None:
        raw_tiers = []
        if tp1_atr_mult > 0 and tp1_fraction > 0:
            raw_tiers.append({"atr_multiple": tp1_atr_mult, "close_fraction": tp1_fraction})
        if tp2_atr_mult > 0:
            raw_tiers.append({"atr_multiple": tp2_atr_mult, "close_fraction": 1.0})

    tiers = []
    for tier in raw_tiers or []:
        if isinstance(tier, dict):
            multiple = tier.get("atr_multiple", tier.get("multiple", tier.get("Multiple")))
            fraction = tier.get("close_fraction", tier.get("fraction", tier.get("Fraction")))
        else:
            try:
                multiple, fraction = tier
            except (TypeError, ValueError):
                continue
        try:
            multiple = float(multiple)
            fraction = min(max(float(fraction), 0.0), 1.0)
        except (TypeError, ValueError):
            continue
        if multiple > 0 and fraction > 0:
            tiers.append((multiple, fraction))
    tiers.sort(key=lambda item: item[0])

    prev_fraction = 0.0
    for _multiple, fraction in tiers:
        if fraction <= prev_fraction:
            return []
        prev_fraction = fraction
    if len(tiers) < 2:
        return []

    tiers[-1] = (tiers[-1][0], 1.0)
    return tiers


def compute_tp_tier_sizes(size, tiers, floor_size_fn):
    if not tiers or size <= 0:
        return [0.0] * len(tiers)
    floored_total = floor_size_fn(size)
    sizes = []
    placed = 0.0
    prev_fraction = 0.0
    for idx, (_atr_mult, cumulative_fraction) in enumerate(tiers):
        is_final = idx == len(tiers) - 1
        if is_final:
            tier_size = max(floored_total - placed, 0.0)
        else:
            raw = size * max(cumulative_fraction - prev_fraction, 0.0)
            tier_size = floor_size_fn(raw)
            placed += tier_size
        prev_fraction = cumulative_fraction
        sizes.append(tier_size)
    return sizes


def run_sync_protection(
    symbol,
    side,
    size,
    avg_cost,
    entry_atr,
    mode,
    stop_loss_atr_mult=0.0,
    tp1_atr_mult=0.0,
    tp1_fraction=0.0,
    tp2_atr_mult=0.0,
    stop_loss_oid=0,
    tp1_oid=0,
    tp2_oid=0,
    tp_tiers=None,
    tp_oids=None,
    tp_armed_tiers=None,
    force_sl_replace=False,
    force_tp_replace=None,
    cancel_tp_oids=None,
    reconcile_fill_hints_json="",
    stop_loss_trigger_px=None,
    preserve_moved_stop=False,
):
    if mode != "live":
        print(json.dumps({"error": "--sync-protection requires --mode=live"}, cls=SafeEncoder))
        sys.exit(1)
    if stop_loss_atr_mult > 0 and (preserve_moved_stop or stop_loss_trigger_px is not None):
        px = stop_loss_trigger_px
        if not isinstance(px, (int, float)) or not math.isfinite(px) or px <= 0:
            print(json.dumps({
                "error": f"--stop-loss-trigger-px must be a positive finite price (got {px!r}, preserve_moved_stop={bool(preserve_moved_stop)}); no stop was cancelled or placed",
            }, cls=SafeEncoder))
            sys.exit(1)
    side = side.lower()
    if side not in ("long", "short"):
        print(json.dumps({"error": f"invalid side {side!r}"}, cls=SafeEncoder))
        sys.exit(1)
    if avg_cost <= 0 or entry_atr <= 0:
        print(json.dumps({"error": "avg-cost and entry-atr must be > 0"}, cls=SafeEncoder))
        sys.exit(1)
    if size <= 0 and not cancel_tp_oids:
        print(json.dumps({"error": "size must be > 0"}, cls=SafeEncoder))
        sys.exit(1)

    out = {
        "platform": "hyperliquid",
        "timestamp": datetime.now(timezone.utc).isoformat(),
    }
    hl_request_channel.declare_operation("stop")
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()

        fill_hints = None
        if reconcile_fill_hints_json:
            try:
                parsed = json.loads(reconcile_fill_hints_json)
                if isinstance(parsed, list):
                    fill_hints = {}
                    for item in parsed:
                        if isinstance(item, dict) and "oid" in item:
                            fill_hints[int(item["oid"])] = item
            except json.JSONDecodeError as je:
                print(f"[WARN] reconcile_fill_hints_json: {je}", file=sys.stderr)

        open_oids = None
        try:
            open_oids = adapter.open_order_oids(symbol)
        except Exception as oe:
            out["open_order_check_error"] = str(oe)
            print(f"[WARN] open_order_oids({symbol}) failed: {oe}; will place only missing zero-OID protection", file=sys.stderr)

        close_is_buy = side == "short"

        fill_check_since_ms = int(time.time() * 1000) - 7 * 24 * 3600 * 1000

        def _resolve_missing_oid(prev_oid: int):
            if prev_oid <= 0:
                return ("place", None)
            if open_oids is None:
                return ("unknown", None)
            fill = _oid_filled_externally(adapter, prev_oid, fill_check_since_ms, fill_hints)
            if fill.get("filled"):
                return ("filled", fill)
            return ("place", None)

        surplus_cancel_failed = []
        surplus_cancel_filled = []
        surplus_cancel_not_open = []
        for surplus_oid in cancel_tp_oids or []:
            oid = int(surplus_oid)
            if oid <= 0:
                continue
            if open_oids is None:
                surplus_cancel_failed.append(oid)
                continue
            if _oid_is_open(open_oids, oid):
                try:
                    kind, payload = _classify_cancel_response(adapter.cancel_order_by_oid(symbol, oid))
                    if kind != "ok":
                        surplus_cancel_failed.append(oid)
                        print(
                            f"[WARN] cancel surplus TP OID={oid} rejected: {payload}",
                            file=sys.stderr,
                        )
                except Exception as ce:
                    surplus_cancel_failed.append(oid)
                    print(
                        f"[WARN] cancel surplus TP OID={oid} failed: {ce}",
                        file=sys.stderr,
                    )
                continue
            fill = _oid_filled_externally(adapter, oid, fill_check_since_ms, fill_hints)
            if fill.get("filled"):
                surplus_cancel_filled.append(oid)
                print(
                    f"[WARN] surplus TP OID={oid} already filled on-chain; not canceling — reconciler will book the close",
                    file=sys.stderr,
                )
                continue
            surplus_cancel_not_open.append(oid)
        if surplus_cancel_failed:
            out["tp_cancel_failed_oids"] = surplus_cancel_failed
        if surplus_cancel_filled:
            out["tp_cancel_filled_oids"] = surplus_cancel_filled
        if surplus_cancel_not_open:
            out["tp_cancel_not_open_oids"] = surplus_cancel_not_open

        if stop_loss_atr_mult > 0:
            if stop_loss_trigger_px is not None:
                sl_px = _preserved_stop_trigger_px(
                    adapter, symbol, side, float(stop_loss_trigger_px), bool(preserve_moved_stop))
            else:
                if side == "long":
                    sl_px = avg_cost - stop_loss_atr_mult * entry_atr
                else:
                    sl_px = avg_cost + stop_loss_atr_mult * entry_atr
                sl_px = adapter.round_perps_trigger_px(symbol, sl_px)

            def _sl_placed(px):
                out["stop_loss_trigger_px"] = px

            def _resolve_unknown_sl(reason, pre_oids):
                out["stop_loss_error"] = reason
                kind, oid = _resolve_sl_placement_by_book_diff(adapter, symbol, pre_oids)
                if kind == "resting":
                    del out["stop_loss_error"]
                    out["stop_loss_oid"] = oid
                    _sl_placed(sl_px)
                elif kind == "unknown":
                    del out["stop_loss_error"]
                    out["stop_loss_outcome_unknown"] = True

            def _place_sl():
                pre_oids = set(int(o) for o in open_oids) if open_oids is not None else None
                mark = hl_request_channel.order_mark()
                try:
                    resp = adapter.place_stop_loss(symbol, size, sl_px, close_is_buy)
                    kind, payload = _classify_sl_response(resp)
                    if kind == "resting":
                        out["stop_loss_oid"] = payload
                        _sl_placed(sl_px)
                    elif kind == "filled":
                        out["stop_loss_filled_immediately"] = True
                        _sl_placed(sl_px)
                        placed_sz = _placed_stop_size(adapter, symbol, size)
                        if placed_sz > 0:
                            out["stop_loss_size"] = placed_sz
                    elif kind == "error":
                        out["stop_loss_error"] = f"place_stop_loss SDK error: {payload}"
                    else:
                        _resolve_unknown_sl(f"place_stop_loss returned no usable status: {resp}", pre_oids)
                except Exception as se:
                    if hl_request_channel.not_sent(se, mark):
                        out["stop_loss_error"] = str(se)
                    else:
                        _resolve_unknown_sl(str(se), pre_oids)

            if sl_px is None:
                out["stop_loss_error"] = (
                    f"the supplied stop trigger {stop_loss_trigger_px!r} cannot be rounded to a venue price "
                    f"without loosening it; no stop was cancelled or placed"
                )
                if _oid_is_open(open_oids, stop_loss_oid):
                    if force_sl_replace and size > 0:
                        out["cancel_stop_loss_succeeded"] = False
                        out["cancel_stop_loss_error"] = (
                            f"the forced replace was refused before the cancel: {out['stop_loss_error']}"
                        )
                    else:
                        out["stop_loss_oid"] = int(stop_loss_oid)
            elif _oid_is_open(open_oids, stop_loss_oid) and not force_sl_replace:
                out["stop_loss_oid"] = int(stop_loss_oid)
            elif _oid_is_open(open_oids, stop_loss_oid) and force_sl_replace:
                if size <= 0:
                    out["stop_loss_oid"] = int(stop_loss_oid)
                else:
                    cancel_ok = False
                    try:
                        kind, payload = _classify_cancel_response(
                            adapter.cancel_order_by_oid(symbol, int(stop_loss_oid)))
                        if kind == "ok":
                            cancel_ok = True
                        else:
                            out["stop_loss_error"] = f"force replace cancel rejected: {payload}"
                    except Exception as ce:
                        out["stop_loss_error"] = f"force replace cancel: {ce}"
                    if not cancel_ok:
                        out["cancel_stop_loss_error"] = out["stop_loss_error"]
                    out["cancel_stop_loss_succeeded"] = cancel_ok
                    if cancel_ok:
                        _place_sl()
            else:
                action, fill = _resolve_missing_oid(stop_loss_oid)
                if action == "filled":
                    out["stop_loss_filled_externally"] = True
                    out["stop_loss_fill"] = fill
                    print(f"[WARN] stop-loss OID={stop_loss_oid} already filled on-chain; not re-placing — reconciler will book the close", file=sys.stderr)
                elif action == "place" and size > 0:
                    _place_sl()

        tiers = _normalize_tp_tiers(tp_tiers, tp1_atr_mult, tp1_fraction, tp2_atr_mult)
        if out.get("stop_loss_filled_immediately"):
            print(
                f"[WARN] TP protection skipped for {symbol}: SL filled at submit — "
                f"the position is flat on-chain and no TP orders are placed",
                file=sys.stderr,
            )
        elif tiers:
            existing_tp_oids = list(tp_oids or [])
            if not existing_tp_oids and (tp1_oid > 0 or tp2_oid > 0):
                existing_tp_oids = [tp1_oid, tp2_oid]
            if len(existing_tp_oids) < len(tiers):
                existing_tp_oids.extend([0] * (len(tiers) - len(existing_tp_oids)))

            size = adapter.floor_size(symbol, size)
            if size <= 0:
                out["tp_size_skipped"] = [True] * len(tiers)
                print(
                    f"[INFO] TP protection skipped for {symbol}: virtual qty "
                    f"rounds to zero at lot precision — peer TPs cover the on-chain position",
                    file=sys.stderr,
                )
            else:
                tp_oids_out = list(existing_tp_oids[:len(tiers)])
                tp_pxs = []
                tp_errors = [""] * len(tiers)
                tp_filled_externally = [False] * len(tiers)
                tp_fills = [None] * len(tiers)
                tp_filled_immediately = [False] * len(tiers)
                tp_size_skipped = [False] * len(tiers)
                tp_outcome_unknown = [False] * len(tiers)
                armed = [bool(x) for x in (tp_armed_tiers or [])]
                if len(armed) < len(tiers):
                    armed.extend([False] * (len(tiers) - len(armed)))
                else:
                    armed = armed[: len(tiers)]
                force_tp = [bool(x) for x in (force_tp_replace or [])]
                if len(force_tp) < len(tiers):
                    force_tp.extend([False] * (len(tiers) - len(force_tp)))
                else:
                    force_tp = force_tp[: len(tiers)]
                tier_sizes = compute_tp_tier_sizes(
                    size, tiers, lambda sz: adapter.floor_size(symbol, sz)
                )

                def _place_tp(idx, tier_size, rounded_px):
                    pre_oids = _snapshot_open_oids(adapter, symbol)
                    mark = hl_request_channel.order_mark()

                    def _resolve_unknown_tp(reason):
                        kind, oid = _resolve_placement_by_book_diff(
                            adapter, symbol, pre_oids, label=f"TP{idx + 1}"
                        )
                        if kind == "resting":
                            tp_oids_out[idx] = oid
                            return
                        tp_errors[idx] = reason
                        if kind == "unknown":
                            tp_outcome_unknown[idx] = True

                    try:
                        resp = adapter.place_take_profit_limit(
                            symbol, tier_size, rounded_px, close_is_buy
                        )
                        kind, payload = _classify_sl_response(resp)
                        if kind == "resting":
                            tp_oids_out[idx] = payload
                        elif kind == "filled":
                            tp_filled_immediately[idx] = True
                        elif kind == "error":
                            tp_errors[idx] = (
                                f"place_take_profit_limit SDK error: {payload}"
                            )
                        else:
                            _resolve_unknown_tp(
                                f"place_take_profit_limit returned no usable status: {resp}"
                            )
                    except Exception as te:
                        if hl_request_channel.not_sent(te, mark):
                            tp_errors[idx] = str(te)
                        else:
                            _resolve_unknown_tp(str(te))

                for idx, ((atr_mult, _cumulative_fraction), tier_size) in enumerate(
                    zip(tiers, tier_sizes)
                ):
                    raw_px = avg_cost + atr_mult * entry_atr if side == "long" else avg_cost - atr_mult * entry_atr
                    rounded_px = adapter.round_perps_trigger_px(symbol, raw_px)
                    tp_pxs.append(rounded_px)
                    prev_oid = int(existing_tp_oids[idx]) if idx < len(existing_tp_oids) else 0
                    tier_armed = armed[idx] if idx < len(armed) else False

                    if tier_size <= 0:
                        tp_size_skipped[idx] = True
                        continue
                    if _oid_is_open(open_oids, prev_oid) and not (idx < len(force_tp) and force_tp[idx]):
                        tp_oids_out[idx] = prev_oid
                        continue
                    if _oid_is_open(open_oids, prev_oid) and idx < len(force_tp) and force_tp[idx]:
                        try:
                            kind, payload = _classify_cancel_response(
                                adapter.cancel_order_by_oid(symbol, int(prev_oid)))
                            if kind != "ok":
                                tp_errors[idx] = f"force replace cancel rejected: {payload}"
                                continue
                        except Exception as ce:
                            tp_errors[idx] = f"force replace cancel: {ce}"
                            continue
                        _place_tp(idx, tier_size, rounded_px)
                        continue

                    if prev_oid <= 0 and tier_armed:
                        tp_oids_out[idx] = 0
                        continue

                    action, fill = _resolve_missing_oid(prev_oid)
                    if action == "filled":
                        tp_oids_out[idx] = 0
                        tp_filled_externally[idx] = True
                        tp_fills[idx] = fill
                        print(f"[WARN] TP{idx + 1} OID={prev_oid} already filled on-chain; not re-placing — reconciler will book the close", file=sys.stderr)
                    elif action == "place":
                        _place_tp(idx, tier_size, rounded_px)

                out["tp_oids"] = tp_oids_out
                out["tp_pxs"] = tp_pxs
                if any(tp_errors):
                    out["tp_errors"] = tp_errors
                if any(tp_filled_externally):
                    out["tp_filled_externally"] = tp_filled_externally
                    out["tp_fills"] = tp_fills
                if any(tp_filled_immediately):
                    out["tp_filled_immediately"] = tp_filled_immediately
                if any(tp_size_skipped):
                    out["tp_size_skipped"] = tp_size_skipped
                if any(tp_outcome_unknown):
                    out["tp_outcome_unknown"] = tp_outcome_unknown

                if len(tp_oids_out) > 0 and tp_oids_out[0] > 0:
                    out["tp1_oid"] = tp_oids_out[0]
                if len(tp_oids_out) > 1 and tp_oids_out[1] > 0:
                    out["tp2_oid"] = tp_oids_out[1]
                if len(tp_pxs) > 0:
                    out["tp1_px"] = tp_pxs[0]
                if len(tp_pxs) > 1:
                    out["tp2_px"] = tp_pxs[1]
                if len(tp_errors) > 0 and tp_errors[0]:
                    out["tp1_error"] = tp_errors[0]
                if len(tp_errors) > 1 and tp_errors[1]:
                    out["tp2_error"] = tp_errors[1]
                if len(tp_filled_externally) > 0 and tp_filled_externally[0]:
                    out["tp1_filled_externally"] = True
                    out["tp1_fill"] = tp_fills[0]
                if len(tp_filled_externally) > 1 and tp_filled_externally[1]:
                    out["tp2_filled_externally"] = True
                    out["tp2_fill"] = tp_fills[1]

        print(json.dumps(out, cls=SafeEncoder))
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        out["error"] = str(e)
        print(json.dumps(out, cls=SafeEncoder))
        sys.exit(1)


EXECUTE_CLOSE_MODES = ("reduce_only", "cross")


def execute_close_mode_error(close_mode, close_full_position, size, stop_loss_pct, prev_pos_qty, margin_mode):
    if not close_mode:
        return ""
    if close_mode not in EXECUTE_CLOSE_MODES:
        return f"invalid --close-mode {close_mode!r}, expected one of {', '.join(EXECUTE_CLOSE_MODES)}"
    if close_full_position:
        return "--close-mode cannot be combined with --close-full-position"
    try:
        size_ok = float(size) > 0 and math.isfinite(float(size))
    except (TypeError, ValueError):
        size_ok = False
    if not size_ok:
        return "--close-mode requires --size > 0"
    if float(stop_loss_pct or 0) > 0:
        return "--close-mode cannot place a stop-loss (--stop-loss-pct must be 0)"
    if float(prev_pos_qty or 0) > 0:
        return "--close-mode cannot be combined with --prev-pos-qty (flip orders are not closes)"
    if margin_mode:
        return "--close-mode cannot be combined with --margin-mode (margin is set on opens only)"
    return ""


def execute_entry_tag_error(cloid, stop_cloid, expires_after_ms, close_mode, close_full_position, prev_pos_qty):
    if not cloid:
        if stop_cloid or expires_after_ms:
            return "--stop-cloid and --expires-after-ms require --cloid"
        return ""
    if close_mode or close_full_position:
        return "--cloid tags a guarded entry and cannot be combined with a close"
    if float(prev_pos_qty or 0) > 0:
        return "--cloid tags a guarded entry and cannot be combined with --prev-pos-qty (flip orders are not entries)"
    for label, value in (("--cloid", cloid), ("--stop-cloid", stop_cloid)):
        if not value:
            continue
        text = str(value)
        if not text.startswith("0x") or len(text) != 34:
            return f"{label} must be a 16-byte hex client order id, got {text!r}"
        try:
            int(text[2:], 16)
        except ValueError:
            return f"{label} must be a 16-byte hex client order id, got {text!r}"
    try:
        expiry = int(expires_after_ms or 0)
    except (TypeError, ValueError):
        return f"--expires-after-ms must be an integer, got {expires_after_ms!r}"
    if expiry <= 0:
        return "--cloid requires --expires-after-ms so an unreachable order can be proven never accepted"
    return ""


def run_execute(symbol, side, size, mode, stop_loss_pct=0.0, cancel_oid=0, prev_pos_qty=0.0, margin_mode="", leverage=0, close_full_position=False, account_leverage=0, account_margin_mode="", close_mode="",
                cloid="", stop_cloid="", expires_after_ms=0, stop_expires_after_ms=0):
    if mode != "live":
        print(json.dumps({"error": "--execute requires --mode=live", "order_outcome": "not_sent"}, cls=SafeEncoder))
        sys.exit(1)
    entry_tag_err = execute_entry_tag_error(cloid, stop_cloid, expires_after_ms, close_mode, close_full_position, prev_pos_qty)
    if entry_tag_err:
        print(json.dumps({
            "execution": None,
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": entry_tag_err,
            "order_outcome": "not_sent",
        }, cls=SafeEncoder))
        sys.exit(1)
    close_mode_err = execute_close_mode_error(close_mode, close_full_position, size, stop_loss_pct, prev_pos_qty, margin_mode)
    if close_mode_err:
        print(json.dumps({
            "execution": None,
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": close_mode_err,
            "order_outcome": "not_sent",
        }, cls=SafeEncoder))
        sys.exit(1)

    cancel_err = ""
    cancel_oids = cancel_oid if isinstance(cancel_oid, list) else [cancel_oid]
    cancel_oids = [int(oid) for oid in cancel_oids if int(oid or 0) > 0]
    cancel_attempted = len(cancel_oids) > 0
    cancel_succeeded = False
    cancel_succeeded_oids = []
    cancel_failed_oids = []
    hl_request_channel.declare_operation("close" if close_mode or close_full_position or float(prev_pos_qty or 0) > 0 else "entry")
    sent_before = hl_request_channel.order_mark()

    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()

        is_buy = side.lower() == "buy"
        preflighted = False

        if margin_mode:
            if margin_mode not in ("isolated", "cross"):
                print(json.dumps({
                    "execution": None,
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"invalid margin_mode {margin_mode!r}, expected 'isolated' or 'cross'",
                    "order_outcome": "not_sent",
                }, cls=SafeEncoder))
                sys.exit(1)
            if leverage < 1:
                print(json.dumps({
                    "execution": None,
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"--margin-mode requires --leverage >= 1, got {leverage}",
                    "order_outcome": "not_sent",
                }, cls=SafeEncoder))
                sys.exit(1)
            current = None
            if account_leverage and account_margin_mode in ("isolated", "cross"):
                current = {"margin_mode": account_margin_mode, "leverage": int(account_leverage)}
            else:
                try:
                    current = adapter.get_position_leverage(symbol)
                except Exception as ce:
                    print(f"[WARN] get_position_leverage({symbol}) failed: {ce}; will call update_leverage", file=sys.stderr)
            if current is not None and current.get("margin_mode") == margin_mode and current.get("leverage") == int(leverage):
                print(f"update_leverage({symbol}, {leverage}x, mode={margin_mode}) SKIPPED (HL state already matches)", file=sys.stderr)
            else:
                _preflight_entry(adapter, leverage=True, cancels=len(cancel_oids), stop=stop_loss_pct > 0)
                preflighted = True
                try:
                    adapter.update_leverage(int(leverage), symbol, is_cross=(margin_mode == "cross"))
                    print(f"update_leverage({symbol}, {leverage}x, mode={margin_mode}) OK", file=sys.stderr)
                except Exception as ue:
                    traceback.print_exc(file=sys.stderr)
                    print(json.dumps({
                        "execution": None,
                        "platform": "hyperliquid",
                        "timestamp": datetime.now(timezone.utc).isoformat(),
                        "error": f"update_leverage failed (margin_mode={margin_mode}, leverage={leverage}): {ue}",
                        "order_outcome": "not_sent",
                    }, cls=SafeEncoder))
                    sys.exit(1)

        if close_mode and adapter.floor_size(symbol, size) <= 0:
            print(json.dumps({
                "execution": None,
                "platform": "hyperliquid",
                "timestamp": datetime.now(timezone.utc).isoformat(),
                "error": f"sized close {size} for {symbol} floors to zero lots; no order sent and no protection cancelled",
                "order_outcome": "not_sent",
            }, cls=SafeEncoder))
            sys.exit(1)

        sized_close_px = 0.0
        if close_mode:
            try:
                sized_close_px = adapter.sized_close_price(symbol, is_buy)
            except Exception as pe:
                print(json.dumps({
                    "execution": None,
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"sized close {symbol} has no usable mid price ({pe}); no order sent and no protection cancelled",
                    "order_outcome": "not_sent",
                }, cls=SafeEncoder))
                sys.exit(1)

        if not preflighted:
            _preflight_entry(adapter, cancels=len(cancel_oids), order=not close_mode, stop=stop_loss_pct > 0)

        if cancel_attempted:
            cancel_errors = []
            try:
                for oid in cancel_oids:
                    try:
                        kind, payload = _classify_cancel_response(
                            adapter.cancel_trigger_order(symbol, oid))
                        if kind == "ok":
                            cancel_succeeded = True
                            cancel_succeeded_oids.append(oid)
                        else:
                            cancel_errors.append(f"{oid}: {payload}")
                            cancel_failed_oids.append(oid)
                            print(f"[WARN] cancel_trigger_order({symbol}, {oid}) rejected: {payload}", file=sys.stderr)
                    except Exception as ce:
                        cancel_errors.append(f"{oid}: {ce}")
                        cancel_failed_oids.append(oid)
                        print(f"[WARN] cancel_trigger_order({symbol}, {oid}) failed: {ce}", file=sys.stderr)
            finally:
                if cancel_errors:
                    cancel_err = "; ".join(cancel_errors)

        fills_since_ms = int(time.time() * 1000) - 10_000

        if cloid:
            try:
                adapter.set_order_expiry(int(expires_after_ms))
            except Exception as xe:
                traceback.print_exc(file=sys.stderr)
                print(json.dumps({
                    "execution": None,
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"could not set the entry order deadline ({xe}); no order sent",
                    "order_outcome": "not_sent",
                    "client_order_id": cloid,
                }, cls=SafeEncoder))
                sys.exit(1)

        if close_full_position:
            result = adapter.market_close(symbol, sz=None)
        elif close_mode:
            result = adapter.market_close_sized(symbol, is_buy, size, sized_close_px, reduce_only=(close_mode == "reduce_only"))
        elif cloid:
            result = adapter.market_open(symbol, is_buy, size, cloid=cloid)
        else:
            result = adapter.market_open(symbol, is_buy, size)

        if cloid:
            try:
                adapter.set_order_expiry(int(stop_expires_after_ms) if stop_cloid and stop_expires_after_ms else None)
            except Exception as xe:
                print(f"[WARN] could not reset the order deadline after the entry: {xe}", file=sys.stderr)

        fill, fill_error, order_outcome = _extract_execute_fill(result)
        if fill_error:
            err_payload = {
                "execution": None,
                "platform": "hyperliquid",
                "timestamp": datetime.now(timezone.utc).isoformat(),
                "error": fill_error,
                "order_outcome": order_outcome,
            }
            if cloid:
                err_payload["client_order_id"] = cloid
            _add_execute_cancel_metadata(
                err_payload,
                cancel_err,
                cancel_succeeded,
                cancel_succeeded_oids,
                cancel_failed_oids,
            )
            print(json.dumps(err_payload, cls=SafeEncoder))
            sys.exit(1)

        if fill.get("oid"):
            try:
                lookup = adapter.lookup_fill_fee_by_oid(fill["oid"], fills_since_ms)
                if not lookup:
                    print(f"[WARN] userFills lookup returned no fills for oid={fill['oid']}", file=sys.stderr)
                elif not apply_user_fills_lookup(fill, lookup):
                    print(f"[WARN] userFills lookup returned malformed fill data for oid={fill['oid']}", file=sys.stderr)
            except Exception as fe:
                print(f"[WARN] userFills lookup failed for oid={fill['oid']}: {fe}", file=sys.stderr)

        sl_err = ""
        sl_filled_immediately = False
        sl_evidence = None
        net_new_sz = max(fill.get("total_sz", 0) - max(prev_pos_qty, 0.0), 0.0)
        if stop_loss_pct > 0 and fill.get("avg_px", 0) > 0 and net_new_sz > 0:
            entry_px = fill["avg_px"]
            sl_size = net_new_sz
            if is_buy:
                trigger_px = entry_px * (1.0 - stop_loss_pct / 100.0)
                sl_is_buy = False
            else:
                trigger_px = entry_px * (1.0 + stop_loss_pct / 100.0)
                sl_is_buy = True
            trigger_px = adapter.round_perps_trigger_px(symbol, trigger_px)
            sl_resp = None
            sl_unsent = False
            stop_mark = hl_request_channel.order_mark()
            try:
                if stop_cloid:
                    sl_resp = adapter.place_stop_loss(symbol, sl_size, trigger_px, sl_is_buy, cloid=stop_cloid)
                else:
                    sl_resp = adapter.place_stop_loss(symbol, sl_size, trigger_px, sl_is_buy)
                kind, payload = _classify_sl_response(sl_resp)
                if kind == "resting":
                    fill["stop_loss_oid"] = payload
                    fill["stop_loss_trigger_px"] = trigger_px
                elif kind == "filled":
                    sl_filled_immediately = True
                    fill["stop_loss_trigger_px"] = trigger_px
                    print(f"[WARN] stop-loss filled immediately at submit (price already through {trigger_px})", file=sys.stderr)
                elif kind == "error":
                    sl_err = f"place_stop_loss SDK error: {payload}"
                    print(f"[WARN] {sl_err}", file=sys.stderr)
                else:
                    sl_err = f"place_stop_loss returned no usable status: {sl_resp}"
                    print(f"[WARN] {sl_err}", file=sys.stderr)
            except Exception as se:
                sl_err = str(se)
                sl_unsent = hl_request_channel.not_sent(se, stop_mark)
                print(f"[WARN] place_stop_loss({symbol}, {sl_size}, {trigger_px}) failed: {se}", file=sys.stderr)
            if sl_unsent:
                sl_evidence = {"outcome": "not_sent", "requested_size": sl_size, "requested_trigger_px": trigger_px, "detail": sl_err}
                if stop_cloid:
                    sl_evidence["client_order_id"] = stop_cloid
            else:
                sl_evidence = _initial_stop_evidence(adapter, sl_resp, sl_size, trigger_px, stop_cloid, fills_since_ms)
            if sl_err and sl_evidence["outcome"] == "unknown":
                sl_evidence["detail"] = sl_err
            elif sl_evidence["outcome"] == "resting" and not fill.get("stop_loss_oid"):
                fill["stop_loss_oid"] = sl_evidence["order_id"]
                fill["stop_loss_trigger_px"] = trigger_px
                sl_err = ""
            elif sl_evidence["outcome"] == "filled" and not sl_filled_immediately:
                sl_filled_immediately = True
                fill["stop_loss_trigger_px"] = trigger_px
                sl_err = ""

        out = {
            "execution": {
                "action": "buy" if is_buy else "sell",
                "symbol": symbol,
                "size": size,
                "fill": fill,
            },
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "order_outcome": "filled",
        }
        _add_execute_cancel_metadata(
            out,
            cancel_err,
            cancel_succeeded,
            cancel_succeeded_oids,
            cancel_failed_oids,
        )
        if sl_err:
            out["stop_loss_error"] = sl_err
        if sl_filled_immediately:
            out["stop_loss_filled_immediately"] = True
        if sl_evidence:
            out["stop_loss"] = sl_evidence
        if cloid:
            out["client_order_id"] = cloid
            if stop_cloid:
                out["stop_client_order_id"] = stop_cloid
        print(json.dumps(out, cls=SafeEncoder))

    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        err_payload = {
            "execution": None,
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": str(e),
            "order_outcome": "not_sent" if hl_request_channel.not_sent(e, sent_before) else "unknown",
        }
        if cloid:
            err_payload["client_order_id"] = cloid
        if cloid:
            try:
                adapter.set_order_expiry(None)
            except Exception:
                pass
        _add_execute_cancel_metadata(
            err_payload,
            cancel_err,
            cancel_succeeded,
            cancel_succeeded_oids,
            cancel_failed_oids,
        )
        print(json.dumps(err_payload, cls=SafeEncoder))
        sys.exit(1)


ENTRY_RECOVERY_LIVE_STATUSES = ("open", "triggered")


def _recovery_float(value, label):
    try:
        out = float(value)
    except (TypeError, ValueError):
        raise ValueError(f"{label} is not a number: {value!r}")
    if not math.isfinite(out):
        raise ValueError(f"{label} is not finite: {value!r}")
    return out


def _order_status_parts(resp):
    if not isinstance(resp, dict):
        raise ValueError(f"orderStatus returned no object: {resp!r}")
    top = resp.get("status")
    if top == "unknownOid":
        return None
    if top != "order":
        raise ValueError(f"orderStatus returned an unexpected status {top!r}")
    wrapper = resp.get("order")
    if not isinstance(wrapper, dict) or not isinstance(wrapper.get("order"), dict):
        raise ValueError("orderStatus returned no order body")
    status = str(wrapper.get("status") or "")
    if not status:
        raise ValueError("orderStatus returned no order state")
    return wrapper, wrapper["order"], status


def _order_status_evidence(resp):
    parts = _order_status_parts(resp)
    if parts is None:
        return {"found": False}
    wrapper, order, status = parts
    oid = int(order.get("oid"))
    orig_sz = _recovery_float(order.get("origSz", order.get("sz")), "origSz")
    remaining_sz = _recovery_float(order.get("sz"), "sz")
    trigger_px = 0.0
    if order.get("triggerPx") not in (None, ""):
        trigger_px = _recovery_float(order.get("triggerPx"), "triggerPx")
    terminal = status not in ENTRY_RECOVERY_LIVE_STATUSES
    if status == "filled":
        executed = orig_sz
    else:
        executed = max(orig_sz - remaining_sz, 0.0)
    side = {"B": "buy", "A": "sell"}.get(order.get("side"))
    return {
        "found": True,
        **({"side": side} if side else {}),
        "status": status,
        "order_id": str(oid),
        "oid": oid,
        "orig_sz": orig_sz,
        "remaining_sz": remaining_sz,
        "executed_sz": executed,
        "terminal": terminal,
        "trigger_px": trigger_px,
    }


def _aggregate_recovery_fills(fills, oid=None, cloid=None):
    qty = 0.0
    notional = 0.0
    fee = 0.0
    count = 0
    tids = []
    for f in fills or []:
        if not isinstance(f, dict):
            continue
        if oid is not None:
            try:
                if int(f.get("oid")) != int(oid):
                    continue
            except (TypeError, ValueError):
                continue
        elif cloid is not None:
            if str(f.get("cloid") or "").lower() != str(cloid).lower():
                continue
        sz = _recovery_float(f.get("sz"), "fill sz")
        px = _recovery_float(f.get("px"), "fill px")
        if sz <= 0 or px <= 0:
            raise ValueError(f"fill carries a non-positive size or price (sz={sz}, px={px})")
        qty += sz
        notional += sz * px
        if f.get("fee") not in (None, ""):
            fee += _recovery_float(f.get("fee"), "fill fee")
        count += 1
        if f.get("tid") is not None:
            tids.append(str(f.get("tid")))
    return qty, notional, fee, count, sorted(tids)


HL_FILLS_MIN_PAGE = 500
HL_FILLS_RECENT_LIMIT = 10000
HL_RECOVERY_MAX_OID_LOOKUPS = 40


def hyperliquid_account_key(address):
    addr = str(address or "").strip().lower()
    if not addr:
        return ""
    network = "testnet" if os.environ.get("HYPERLIQUID_TESTNET", "") == "1" else "mainnet"
    return f"hyperliquid:{network}:{addr}"


def _recovery_fill_key(f):
    if f.get("tid") is not None:
        return ("tid", str(f.get("tid")))
    return ("row", str(f.get("hash")), str(f.get("oid")), str(f.get("time")), str(f.get("sz")), str(f.get("px")))


def _recovery_fill_time(f):
    try:
        return int(f.get("time"))
    except (TypeError, ValueError):
        return None


def scan_recovery_fills(adapter, since_ms, until_ms=0):
    start = int(since_ms)
    until = int(until_ms or 0)
    fills = []
    seen = {}
    pages = 0
    max_pages = HL_FILLS_RECENT_LIMIT // HL_FILLS_MIN_PAGE + 1
    scan = {"fills": fills, "window": [], "later": [], "complete": False, "reason": "", "from_ms": int(since_ms), "through_ms": 0, "pages": 0, "conflicts": []}
    while True:
        if pages >= max_pages:
            scan["reason"] = f"the fill history needs more than {max_pages} pages"
            return scan
        requested_at = int(time.time() * 1000)
        page = adapter.user_fills_since(start)
        pages += 1
        scan["pages"] = pages
        if not isinstance(page, list):
            raise ValueError(f"userFillsByTime returned no list: {page!r}")
        added = 0
        times = []
        for f in page:
            if not isinstance(f, dict):
                raise ValueError(f"userFillsByTime returned a non-object fill: {f!r}")
            t = _recovery_fill_time(f)
            if t is None and until > 0:
                scan["reason"] = "a fill page carries a fill with no time, so the attempt window cannot be bounded"
                return scan
            times.append(t)
            key = _recovery_fill_key(f)
            if key in seen:
                if seen[key] != f:
                    scan["conflicts"].append(key)
                continue
            seen[key] = f
            fills.append(f)
            added += 1
        if len(fills) >= HL_FILLS_RECENT_LIMIT:
            scan["reason"] = f"{len(fills)} fills since the attempt window reach the {HL_FILLS_RECENT_LIMIT} fills the venue retains"
            return scan
        if added == 0 and len(page) >= HL_FILLS_MIN_PAGE:
            scan["reason"] = "a full fill page did not advance in time"
            return scan
        if len(page) < HL_FILLS_MIN_PAGE or added == 0:
            scan["complete"] = True
            scan["through_ms"] = min(until, requested_at) if until > 0 else requested_at
            if until > 0:
                scan["window"] = [f for f in fills if _recovery_fill_time(f) <= until]
                scan["later"] = [f for f in fills if _recovery_fill_time(f) > until]
            else:
                scan["window"] = list(fills)
            return scan
        if None in times:
            scan["reason"] = "a full fill page carries a fill with no time, so the next page cannot be read"
            return scan
        if times != sorted(times):
            scan["reason"] = "a full fill page is not in time order, so the next page cannot be read"
            return scan
        if times[-1] <= start:
            scan["reason"] = "a full fill page did not advance in time"
            return scan
        start = times[-1]


def _order_cloid(resp):
    if not isinstance(resp, dict):
        raise ValueError(f"orderStatus returned no object: {resp!r}")
    if resp.get("status") != "order":
        return None, False
    wrapper = resp.get("order")
    if not isinstance(wrapper, dict) or not isinstance(wrapper.get("order"), dict):
        raise ValueError("orderStatus returned no order body")
    cloid = wrapper["order"].get("cloid")
    return (str(cloid).lower() if cloid else ""), True


def attribute_recovery_fills(adapter, fills):
    out = []
    by_oid = {}
    lookups = 0
    for f in fills:
        cloid = f.get("cloid")
        if cloid:
            out.append(str(cloid).lower())
            continue
        try:
            oid = int(f.get("oid"))
        except (TypeError, ValueError):
            return out, False, "a fill carries neither a client order id nor an order id"
        if oid not in by_oid:
            if lookups >= HL_RECOVERY_MAX_OID_LOOKUPS:
                return out, False, f"more than {HL_RECOVERY_MAX_OID_LOOKUPS} fill orders need a client id lookup"
            lookups += 1
            try:
                found_cloid, found = _order_cloid(adapter.query_order_by_oid(oid))
            except Exception as e:
                return out, False, f"order {oid} lookup failed: {e}"
            if not found:
                return out, False, f"order {oid} of a fill in the window is no longer retained, so its client id is unknown"
            by_oid[oid] = found_cloid
        out.append(by_oid[oid])
    return out, True, ""


def _recovery_coverage(scan, attributed_ok, attribution_reason, matched_count, matched_qty):
    complete = bool(scan["complete"]) and attributed_ok
    reason = scan["reason"] or attribution_reason
    return {
        "complete": complete,
        "reason": "" if complete else (reason or "the fill history is incomplete"),
        "from_ms": scan["from_ms"],
        "through_ms": scan["through_ms"] if complete else 0,
        "pages": scan["pages"],
        "rows": len(scan["fills"]),
        "matched_count": matched_count,
        "matched_qty": matched_qty,
        "source": "userFillsByTime",
    }


class _RecoveryFillScan:
    def __init__(self, adapter, since_ms, until_ms=0):
        self.adapter = adapter
        self.scan = scan_recovery_fills(adapter, since_ms, until_ms)
        self._attribution = None

    def attribution(self):
        if self._attribution is None:
            if self.scan["complete"]:
                self._attribution = attribute_recovery_fills(self.adapter, self.scan["window"])
            else:
                self._attribution = ([], False, "")
        return self._attribution


def entry_recovery_evidence(adapter, cloid, since_ms, scan=None, until_ms=0):
    order = _order_status_evidence(adapter.query_order_by_cloid(cloid))
    if scan is None:
        scan = _RecoveryFillScan(adapter, since_ms, until_ms)
    fills = scan.scan["fills"]
    if order.get("found"):
        qty, notional, fee, count, tids = _aggregate_recovery_fills(fills, oid=order["oid"])
        coverage = _recovery_coverage(scan.scan, True, "", count, qty)
    else:
        labels, attributed_ok, attribution_reason = scan.attribution()
        want = str(cloid).lower()
        window = scan.scan["window"] if scan.scan["complete"] else fills
        mine = [f for f, label in zip(window, labels) if label == want]
        rest = window[len(labels):] + scan.scan["later"]
        mine += [f for f in rest if str(f.get("cloid") or "").lower() == want]
        qty, notional, fee, count, tids = _aggregate_recovery_fills(mine)
        coverage = _recovery_coverage(scan.scan, attributed_ok, attribution_reason, count, qty)
    order["fill_qty"] = qty
    order["fill_notional"] = notional
    order["fill_fee"] = fee
    order["fill_count"] = count
    order["fill_avg_px"] = (notional / qty) if qty > 0 else 0.0
    order["fill_tids"] = tids
    executed = order.get("executed_sz", 0.0)
    tolerance = max(1e-9, abs(executed) * 1e-6)
    order["fills_complete"] = bool(order.get("found")) and abs(qty - executed) <= tolerance
    order["coverage"] = coverage
    return order


def run_recover_entry(symbol, cloid, stop_cloid, since_ms, mode, until_ms=0):
    out = {
        "platform": "hyperliquid",
        "symbol": symbol,
        "client_order_id": cloid,
        "checked_at_ms": int(time.time() * 1000),
        "timestamp": datetime.now(timezone.utc).isoformat(),
    }
    if mode != "live":
        out["error"] = "--recover-entry requires --mode=live"
        print(json.dumps(out, cls=SafeEncoder))
        sys.exit(1)
    hl_request_channel.declare_operation("entry_recovery")
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        out["account"] = hyperliquid_account_key(adapter.account_address)
        scan = _RecoveryFillScan(adapter, since_ms, until_ms)
        out["order"] = entry_recovery_evidence(adapter, cloid, since_ms, scan=scan)
        if stop_cloid:
            out["stop_client_order_id"] = stop_cloid
            out["stop"] = entry_recovery_evidence(adapter, stop_cloid, since_ms, scan=scan)
        out["checked_at_ms"] = int(time.time() * 1000)
        print(json.dumps(out, cls=SafeEncoder))
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        out["error"] = f"entry recovery query failed: {e}"
        print(json.dumps(out, cls=SafeEncoder))
        sys.exit(1)


def run_list_open_order_oids(symbol=None):
    hl_request_channel.declare_operation("open_orders")
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        listed = []
        decimals = {}
        for order in adapter.frontend_open_orders(symbol or None):
            try:
                oid = int(order.get("oid") or 0)
            except (TypeError, ValueError):
                oid = 0
            if not oid:
                continue
            try:
                sz = float(order.get("sz") or 0)
            except (TypeError, ValueError):
                sz = 0.0
            try:
                trigger_px = float(order.get("triggerPx") or 0)
            except (TypeError, ValueError):
                trigger_px = 0.0
            coin = str(order.get("coin") or symbol or "")
            if coin and coin not in decimals:
                lot = adapter.lot_size_decimals(coin)
                if isinstance(lot, int):
                    decimals[coin] = lot
            listed.append({
                "oid": oid,
                "coin": coin,
                "side": str(order.get("side") or ""),
                "sz": sz,
                "reduce_only": bool(order.get("reduceOnly")),
                "is_trigger": bool(order.get("isTrigger")),
                "order_type": str(order.get("orderType") or order.get("origType") or ""),
                "trigger_px": trigger_px,
            })
        payload = {
            "platform": "hyperliquid",
            "open_orders": listed,
            "sz_decimals_by_coin": decimals,
        }
        if symbol and symbol in decimals:
            payload["sz_decimals"] = decimals[symbol]
        print(json.dumps(payload, cls=SafeEncoder))
    except Exception as e:
        print(json.dumps({
            "platform": "hyperliquid",
            "open_order_check_error": str(e),
        }, cls=SafeEncoder))


def _run_cancel_only_stop_loss(adapter, symbol, cancel_oid):
    out = {
        "platform": "hyperliquid",
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "cancel_only": True,
    }
    if cancel_oid <= 0:
        out["error"] = "--size=0 is the cancel-only mode and needs --cancel-stop-loss-oid"
        print(json.dumps(out, cls=SafeEncoder))
        sys.exit(1)
    try:
        open_oids = adapter.open_order_oids(symbol)
    except Exception as oe:
        out["open_order_check_error"] = str(oe)
        out["error"] = f"open orders unreadable, stop-loss OID={cancel_oid} not verified: {oe}"
        print(f"[WARN] open_order_oids({symbol}) failed: {oe}; stop-loss OID={cancel_oid} not verified", file=sys.stderr)
        print(json.dumps(out, cls=SafeEncoder))
        sys.exit(1)
    if _oid_is_open(open_oids, cancel_oid):
        cancel_err = ""
        try:
            kind, payload = _classify_cancel_response(adapter.cancel_trigger_order(symbol, cancel_oid))
            if kind != "ok":
                cancel_err = payload
        except Exception as ce:
            cancel_err = str(ce)
        if cancel_err:
            out["cancel_stop_loss_error"] = cancel_err
            out["error"] = f"cancel of stop-loss OID={cancel_oid} failed: {cancel_err}"
            print(f"[WARN] cancel_trigger_order({symbol}, {cancel_oid}) failed: {cancel_err}", file=sys.stderr)
            print(json.dumps(out, cls=SafeEncoder))
            sys.exit(1)
        out["cancel_stop_loss_succeeded"] = True
        print(json.dumps(out, cls=SafeEncoder))
        return
    since_ms = int(time.time() * 1000) - 7 * 24 * 3600 * 1000
    fill = _oid_filled_externally(adapter, cancel_oid, since_ms, None)
    if fill.get("filled"):
        out["stop_loss_filled_externally"] = True
        print(f"[WARN] stop-loss OID={cancel_oid} already filled on-chain; reconciler will book the close", file=sys.stderr)
    else:
        out["stop_loss_not_open"] = True
    print(json.dumps(out, cls=SafeEncoder))


def _resolve_modify_on_book(adapter, symbol, pre_oids, is_buy, size, trigger_px, cancel_oid=0):
    try:
        orders = adapter.frontend_open_orders(symbol)
    except Exception as oe:
        print(f"[WARN] frontend_open_orders({symbol}) failed after modify: {oe}", file=sys.stderr)
        return "unknown", None
    want_side = "B" if is_buy else "A"
    for order in orders or []:
        if not isinstance(order, dict):
            continue
        try:
            oid = int(order.get("oid") or 0)
            sz = float(order.get("sz") or 0)
            trigger = float(order.get("triggerPx") or 0)
        except (TypeError, ValueError):
            continue
        if oid <= 0 or not order.get("reduceOnly") or not order.get("isTrigger"):
            continue
        kind = str(order.get("orderType") or order.get("origType") or "").lower()
        if "stop" not in kind or "take" in kind or str(order.get("side") or "") != want_side:
            continue
        if abs(sz - size) > 1e-6 and size > 0 and abs(sz - size) / size > 1e-4:
            continue
        # Both sides are rounded to 5 significant figures, so a resting stop at
        # any other tick differs by far more than this; a looser match can adopt
        # the unchanged old stop (or a peer's stop) as the moved one.
        if trigger_px <= 0 or abs(trigger - trigger_px) > trigger_px * 1e-6:
            continue
        if pre_oids is not None and oid in pre_oids:
            if oid == cancel_oid:
                # The same OID at the new trigger means the modify landed in place.
                return "resting", oid
            # Any other pre-existing order proves nothing about the modify.
            continue
        return "resting", oid
    return "unknown", None


def _placed_stop_size(adapter, symbol, size):
    try:
        return float(adapter.floor_size(symbol, size))
    except Exception:
        return 0.0


def run_update_stop_loss(symbol, side, size, trigger_px, mode, cancel_oid=0):
    if mode != "live":
        print(json.dumps({"error": "--update-stop-loss requires --mode=live"}, cls=SafeEncoder))
        sys.exit(1)

    cancel_err = ""
    cancel_attempted = cancel_oid > 0
    cancel_succeeded = False
    sl_err = ""
    sl_filled_immediately = False
    sl_filled_externally = False
    resting_oid = 0
    open_order_check_error = ""
    hl_request_channel.declare_operation("stop")

    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()

        side = side.lower()
        if side not in ("long", "short"):
            print(json.dumps({
                "platform": "hyperliquid",
                "timestamp": datetime.now(timezone.utc).isoformat(),
                "error": f"invalid side {side!r}, expected 'long' or 'short'",
            }, cls=SafeEncoder))
            sys.exit(1)

        if size <= 0:
            _run_cancel_only_stop_loss(adapter, symbol, cancel_oid)
            return

        open_oids = None
        if cancel_attempted:
            try:
                open_oids = adapter.open_order_oids(symbol)
            except Exception as oe:
                open_order_check_error = str(oe)
                print(f"[WARN] open_order_oids({symbol}) failed: {oe}; deferring trailing SL replacement", file=sys.stderr)

        fill_check_since_ms = int(time.time() * 1000) - 7 * 24 * 3600 * 1000
        should_place = True
        old_is_open = False
        if cancel_attempted:
            if open_oids is None:
                should_place = False
            elif _oid_is_open(open_oids, cancel_oid):
                # Change the resting stop in place so a second full-size stop is never
                # added beside it.
                old_is_open = True
            else:
                fill = _oid_filled_externally(adapter, cancel_oid, fill_check_since_ms, None)
                if fill.get("filled"):
                    sl_filled_externally = True
                    should_place = False
                    print(f"[WARN] stop-loss OID={cancel_oid} already filled on-chain; not re-placing — reconciler will book the close", file=sys.stderr)

        sl_is_buy = side == "short"
        place_unknown = False
        pre_oids = None
        trigger_px = adapter.round_perps_trigger_px(symbol, trigger_px)
        modified_in_place = False
        if old_is_open and should_place:
            try:
                pre_oids = {int(order.get("oid") or 0) for order in adapter.frontend_open_orders(symbol)}
                pre_oids.discard(0)
            except Exception as oe:
                open_order_check_error = str(oe)
                sl_err = f"open orders unreadable before modify: {oe}"
                print(f"[WARN] {sl_err}", file=sys.stderr)
                should_place = False
            else:
                mark = hl_request_channel.order_mark()
                try:
                    sl_resp = adapter.modify_stop_loss(symbol, cancel_oid, size, trigger_px, sl_is_buy)
                    if isinstance(sl_resp, dict) and str(sl_resp.get("status")) == "err":
                        sl_err = f"modify_stop_loss SDK error: {sl_resp.get('response')}"
                        print(f"[WARN] {sl_err}", file=sys.stderr)
                    else:
                        kind, payload = _classify_sl_response(sl_resp)
                        if kind == "resting":
                            resting_oid = payload or cancel_oid
                            modified_in_place = True
                        elif kind == "filled":
                            sl_filled_immediately = True
                            modified_in_place = True
                            print(f"[WARN] stop-loss filled immediately at submit (price already through {trigger_px})", file=sys.stderr)
                        elif kind == "error":
                            sl_err = f"modify_stop_loss SDK error: {payload}"
                            print(f"[WARN] {sl_err}", file=sys.stderr)
                        else:
                            resolved, oid = _resolve_modify_on_book(adapter, symbol, pre_oids, sl_is_buy, size, trigger_px, cancel_oid)
                            if resolved == "resting":
                                resting_oid = oid
                                modified_in_place = True
                                sl_err = ""
                            else:
                                sl_err = f"modify_stop_loss returned no usable status: {sl_resp}"
                                place_unknown = True
                                print(f"[WARN] {sl_err}", file=sys.stderr)
                except ValueError as ve:
                    sl_err = str(ve)
                    print(f"[WARN] modify_stop_loss rejected before send: {ve}", file=sys.stderr)
                except Exception as se:
                    sl_err = str(se)
                    print(f"[WARN] modify_stop_loss({symbol}, {cancel_oid}) failed: {se}", file=sys.stderr)
                    unsent = hl_request_channel.not_sent(se, mark)
                    resolved, oid = ("none", 0) if unsent else _resolve_modify_on_book(adapter, symbol, pre_oids, sl_is_buy, size, trigger_px, cancel_oid)
                    if unsent:
                        place_unknown = False
                    elif resolved == "resting":
                        resting_oid = oid
                        modified_in_place = True
                        sl_err = ""
                        place_unknown = False
                    else:
                        place_unknown = True
                should_place = False
        if should_place:
            pre_oids = set(int(o) for o in open_oids) if open_oids is not None else _snapshot_open_oids(adapter, symbol)
            mark = hl_request_channel.order_mark()
            try:
                sl_resp = adapter.place_stop_loss(symbol, size, trigger_px, sl_is_buy)
                if isinstance(sl_resp, dict) and str(sl_resp.get("status")) == "err":
                    sl_err = f"place_stop_loss SDK error: {sl_resp.get('response')}"
                    print(f"[WARN] {sl_err}", file=sys.stderr)
                    kind, payload = ("error", sl_err)
                else:
                    kind, payload = _classify_sl_response(sl_resp)
                if kind == "resting":
                    resting_oid = payload
                elif kind == "filled":
                    sl_filled_immediately = True
                    print(f"[WARN] stop-loss filled immediately at submit (price already through {trigger_px})", file=sys.stderr)
                elif kind == "error":
                    if not sl_err:
                        sl_err = f"place_stop_loss SDK error: {payload}"
                        print(f"[WARN] {sl_err}", file=sys.stderr)
                else:
                    sl_err = f"place_stop_loss returned no usable status: {sl_resp}"
                    print(f"[WARN] {sl_err}", file=sys.stderr)
                    resolved, oid = _resolve_sl_placement_by_book_diff(adapter, symbol, pre_oids)
                    if resolved == "resting":
                        resting_oid = oid
                    elif resolved == "unknown":
                        place_unknown = True
            except Exception as se:
                sl_err = str(se)
                print(f"[WARN] place_stop_loss({symbol}, {size}, {trigger_px}) failed: {se}", file=sys.stderr)
                resolved, oid = ("none", None) if hl_request_channel.not_sent(se, mark) else _resolve_sl_placement_by_book_diff(adapter, symbol, pre_oids)
                if resolved == "resting":
                    resting_oid = oid
                elif resolved == "unknown":
                    place_unknown = True

        out = {
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "stop_loss_trigger_px": trigger_px,
        }
        if resting_oid:
            out["stop_loss_oid"] = resting_oid
        if cancel_err:
            out["cancel_stop_loss_error"] = cancel_err
        if cancel_succeeded:
            out["cancel_stop_loss_succeeded"] = True
        if open_order_check_error:
            out["open_order_check_error"] = open_order_check_error
        if sl_err:
            out["stop_loss_error"] = sl_err
        if sl_filled_immediately:
            out["stop_loss_filled_immediately"] = True
            placed_sz = _placed_stop_size(adapter, symbol, size)
            if placed_sz > 0:
                out["stop_loss_size"] = placed_sz
        if sl_filled_externally:
            out["stop_loss_filled_externally"] = True
        if place_unknown:
            out["stop_loss_outcome_unknown"] = True
        if old_is_open and not cancel_succeeded:
            out["stop_loss_old_still_open"] = True
        if place_unknown and pre_oids is not None:
            out["pre_place_open_oids"] = sorted(int(o) for o in pre_oids)
        print(json.dumps(out, cls=SafeEncoder))

    except SystemExit:
        raise
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        err_payload = {
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": str(e),
        }
        if cancel_err:
            err_payload["cancel_stop_loss_error"] = cancel_err
        if cancel_succeeded:
            err_payload["cancel_stop_loss_succeeded"] = True
        print(json.dumps(err_payload, cls=SafeEncoder))
        sys.exit(1)


def run_fetch_atr(symbol: str, timeframe: str, period: int, atr_method: str = "simple"):
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        candles = adapter.get_ohlcv(symbol, interval=timeframe, limit=200)
        if not candles or len(candles) < period + 1:
            print(json.dumps({
                "error": f"insufficient candles: got {len(candles) if candles else 0}, need {period + 1}",
                "candles": len(candles) if candles else 0,
            }, cls=SafeEncoder))
            return
        df = _make_dataframe(candles)
        atr = latest_atr(df, period=period, method=atr_method)
        if not (atr > 0):
            print(json.dumps({
                "error": "latest ATR is not positive",
                "candles": len(candles),
            }, cls=SafeEncoder))
            return
        print(json.dumps({"atr": atr, "candles": len(candles)}, cls=SafeEncoder))
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        print(json.dumps({"error": f"{type(e).__name__}: {e}"}, cls=SafeEncoder))


def _mark_unsent(payload, exc, mark):
    if hl_request_channel.not_sent(exc, mark):
        payload.update({"status": "error", "order_outcome": "not_sent"})
    return payload


def run_limit_open(symbol, side, size, limit_px, mode, tif="Alo",
                   margin_mode="", leverage=0, account_leverage=0,
                   account_margin_mode=""):
    if mode != "live":
        print(json.dumps({"error": "--limit-open requires --mode=live"}, cls=SafeEncoder))
        sys.exit(1)
    hl_request_channel.declare_operation("entry")
    sent_before = hl_request_channel.order_mark()

    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()

        side = side.lower()
        if side not in ("buy", "sell"):
            print(json.dumps({
                "platform": "hyperliquid",
                "timestamp": datetime.now(timezone.utc).isoformat(),
                "error": f"invalid side {side!r}, expected 'buy' or 'sell'",
            }, cls=SafeEncoder))
            sys.exit(1)
        is_buy = side == "buy"
        preflighted = False

        if margin_mode:
            if margin_mode not in ("isolated", "cross"):
                print(json.dumps({
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"invalid margin_mode {margin_mode!r}, expected 'isolated' or 'cross'",
                }, cls=SafeEncoder))
                sys.exit(1)
            if leverage < 1:
                print(json.dumps({
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"--margin-mode requires --leverage >= 1, got {leverage}",
                }, cls=SafeEncoder))
                sys.exit(1)
            current = None
            if account_leverage and account_margin_mode in ("isolated", "cross"):
                current = {"margin_mode": account_margin_mode, "leverage": int(account_leverage)}
            else:
                try:
                    current = adapter.get_position_leverage(symbol)
                except Exception as ce:
                    print(f"[WARN] get_position_leverage({symbol}) failed: {ce}; will call update_leverage", file=sys.stderr)
            if current is not None and current.get("margin_mode") == margin_mode and current.get("leverage") == int(leverage):
                print(f"update_leverage({symbol}, {leverage}x, mode={margin_mode}) SKIPPED (HL state already matches)", file=sys.stderr)
            else:
                _preflight_entry(adapter, leverage=True, order=False)
                preflighted = True
                try:
                    adapter.update_leverage(int(leverage), symbol, is_cross=(margin_mode == "cross"))
                    print(f"update_leverage({symbol}, {leverage}x, mode={margin_mode}) OK", file=sys.stderr)
                except Exception as ue:
                    traceback.print_exc(file=sys.stderr)
                    print(json.dumps(_mark_unsent({
                        "platform": "hyperliquid",
                        "timestamp": datetime.now(timezone.utc).isoformat(),
                        "error": f"update_leverage failed (margin_mode={margin_mode}, leverage={leverage}): {ue}",
                    }, ue, sent_before), cls=SafeEncoder))
                    sys.exit(1)

        if not preflighted:
            _preflight_entry(adapter, order=False)
        try:
            resp = adapter.limit_open(symbol, is_buy, size, limit_px, tif=tif)
        except Exception as oe:
            traceback.print_exc(file=sys.stderr)
            print(json.dumps(_mark_unsent({
                "platform": "hyperliquid",
                "timestamp": datetime.now(timezone.utc).isoformat(),
                "error": f"limit_open failed: {oe}",
            }, oe, sent_before), cls=SafeEncoder))
            sys.exit(1)

        kind, payload = _classify_sl_response(resp)
        out = {
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "limit_price": limit_px,
            "tif": tif,
        }
        if kind == "resting":
            out["order_oid"] = int(payload)
            out["status"] = "resting"
        elif kind == "filled":
            out["order_oid"] = int(payload)
            out["status"] = "filled"
            print(f"[WARN] limit order filled immediately at submit (price already marketable)", file=sys.stderr)
        elif kind == "error":
            out["status"] = "error"
            out["error"] = f"limit order rejected: {payload}"
        else:
            out["status"] = "error"
            out["error"] = f"limit order returned no usable status: {resp}"
        print(json.dumps(out, cls=SafeEncoder))
        if out["status"] == "error":
            sys.exit(1)

    except SystemExit:
        raise
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        print(json.dumps(_mark_unsent({
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": str(e),
        }, e, sent_before), cls=SafeEncoder))
        sys.exit(1)


def run_limit_status(symbol, oids, mode, since_ms=0):
    if mode != "live":
        print(json.dumps({"error": "--limit-status requires --mode=live"}, cls=SafeEncoder))
        sys.exit(1)
    hl_request_channel.declare_operation("limit_status")
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()

        if since_ms <= 0:
            since_ms = int(time.time() * 1000) - 7 * 24 * 60 * 60 * 1000

        results, open_orders_error = limit_status_orders(adapter, symbol, [int(oid) for oid in oids], since_ms)

        out = {
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "orders": results,
        }
        if open_orders_error:
            out["open_orders_error"] = open_orders_error
        print(json.dumps(out, cls=SafeEncoder))
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        print(json.dumps({
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": str(e),
        }, cls=SafeEncoder))
        sys.exit(1)


def run_cancel_order(symbol, oid, mode):
    if mode != "live":
        print(json.dumps({"error": "--cancel-order requires --mode=live"}, cls=SafeEncoder))
        sys.exit(1)
    hl_request_channel.declare_operation("cancel")
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        out = {
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "oid": int(oid),
        }
        try:
            adapter.cancel_order_by_oid(symbol, int(oid))
            out["cancelled"] = True
        except Exception as ce:
            out["cancelled"] = False
            out["cancel_error"] = str(ce)
            print(f"[WARN] cancel_order_by_oid({symbol}, {oid}) failed: {ce}", file=sys.stderr)
        print(json.dumps(out, cls=SafeEncoder))
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        print(json.dumps({
            "platform": "hyperliquid",
            "timestamp": datetime.now(timezone.utc).isoformat(),
            "error": str(e),
        }, cls=SafeEncoder))
        sys.exit(1)


QUOTE_LIVE_STATUSES = ("open", "resting")
QUOTE_CANCELLED_STATUSES = ("canceled", "cancelled", "marginCanceled", "vaultWithdrawalCanceled", "openInterestCapCanceled",
                            "selfTradeCanceled", "reduceOnlyCanceled", "siblingFilledCanceled", "delistedCanceled",
                            "liquidatedCanceled", "scheduledCancel", "tickRejected", "minTradeNtlRejected")
QUOTE_REJECTED_STATUSES = ("rejected", "perpMarginRejected", "reduceOnlyRejected", "badAloPxRejected", "iocCancelRejected",
                           "badTriggerPxRejected", "marketOrderNoLiquidityRejected", "positionIncreaseAtOpenInterestCapRejected",
                           "positionFlipAtOpenInterestCapRejected", "tooAggressiveAtOpenInterestCapRejected",
                           "openInterestIncreaseRejected", "insufficientSpotBalanceRejected", "oracleRejected", "perpMaxPositionRejected")


def venue_order_state(status):
    if status in QUOTE_LIVE_STATUSES:
        return "live"
    if status == "triggered":
        return "triggered"
    if status == "filled":
        return "filled"
    if status in QUOTE_CANCELLED_STATUSES:
        return "cancelled"
    if status in QUOTE_REJECTED_STATUSES:
        return "rejected"
    return "unknown"


LIMIT_TERMINAL_STATES = ("filled", "cancelled", "rejected")


def lot_quantity_equal(a, b, lot_decimals):
    if lot_decimals is None or isinstance(lot_decimals, bool) or not isinstance(lot_decimals, int) or lot_decimals < 0:
        raise ValueError(f"lot metadata is unknown ({lot_decimals!r}), so quantities cannot be compared in venue lots")
    half_lot = Decimal(1).scaleb(-lot_decimals) / 2
    return abs(Decimal(a) - Decimal(b)) < half_lot


def _limit_exact_size(order, key, label):
    raw = order.get(key)
    if raw is None or isinstance(raw, bool) or (isinstance(raw, str) and not raw.strip()):
        raise ValueError(f"orderStatus carries no {label}")
    out = _quote_exact_decimal(raw, label)
    if out < 0:
        raise ValueError(f"{label} is negative: {raw!r}")
    return out


def _limit_positive_ms(raw):
    if raw is None or isinstance(raw, bool):
        return 0
    try:
        out = int(raw)
    except (TypeError, ValueError):
        return 0
    return out if out > 0 else 0


def limit_order_status_evidence(adapter, symbol, oid):
    ev = {"order_status": "", "order_state": "unknown", "orig_size": None, "executed_size": None,
          "placed_ms": 0, "status_ms": 0, "status_error": ""}
    try:
        parts = _order_status_parts(adapter.query_order_by_oid(oid))
    except Exception as e:
        ev["status_error"] = f"order status unreadable: {e}"
        return ev
    if parts is None:
        ev["status_error"] = "the venue does not know this order id"
        return ev
    wrapper, order, status = parts
    ev["order_status"] = status
    try:
        raw_oid = order.get("oid")
        if raw_oid is None or isinstance(raw_oid, bool) or int(raw_oid) != int(oid) or str(int(raw_oid)) != str(raw_oid).strip():
            raise ValueError(f"orderStatus answered for order {raw_oid!r}, not the requested {oid}")
        coin = order.get("coin")
        if coin != symbol:
            raise ValueError(f"orderStatus names coin {coin!r}, not the requested {symbol!r}")
        state = venue_order_state(status)
        if state == "triggered":
            state = "live"
        if state == "unknown":
            raise ValueError(f"unfamiliar order state {status!r}")
        orig = _limit_exact_size(order, "origSz", "original size")
        if orig <= 0:
            raise ValueError(f"original size is not positive: {order.get('origSz')!r}")
        remaining = None
        if state != "filled" or order.get("sz") not in (None, ""):
            remaining = _limit_exact_size(order, "sz", "remaining size")
            if remaining > orig:
                raise ValueError(f"remaining size {remaining} exceeds the original size {orig}")
        if state == "filled":
            if remaining is not None and remaining != 0:
                raise ValueError(f"a filled order reports a remaining size of {remaining}")
            executed = orig
        else:
            executed = orig - remaining
    except (TypeError, ValueError) as e:
        ev["status_error"] = f"order status is not usable evidence: {e}"
        return ev
    ev.update({
        "order_state": state,
        "orig_size": orig,
        "executed_size": executed,
        "placed_ms": _limit_positive_ms(order.get("timestamp")),
        "status_ms": _limit_positive_ms(wrapper.get("statusTimestamp")),
    })
    return ev


def _limit_fill_oid(f):
    raw = f.get("oid")
    if raw is None or isinstance(raw, bool):
        raise ValueError(f"a fill carries no order id: {f!r}")
    try:
        return int(raw)
    except (TypeError, ValueError):
        raise ValueError(f"a fill carries an invalid order id: {f!r}")


def _limit_fill_totals(fills, symbol, oid, through_ms):
    qty = Decimal(0)
    notional = Decimal(0)
    fee = Decimal(0)
    count = 0
    for f in fills:
        if _limit_fill_oid(f) != oid:
            continue
        if f.get("coin") != symbol:
            raise ValueError(f"a fill of order {oid} names coin {f.get('coin')!r}, not {symbol!r}")
        sz = _limit_exact_size(f, "sz", "fill size")
        px = _limit_exact_size(f, "px", "fill price")
        if sz <= 0 or px <= 0:
            raise ValueError(f"a fill of order {oid} carries a non-positive size or price (sz={sz}, px={px})")
        raw_fee = f.get("fee")
        if raw_fee is None or isinstance(raw_fee, bool) or (isinstance(raw_fee, str) and not raw_fee.strip()):
            raise ValueError(f"a fill of order {oid} carries no fee")
        t = _recovery_fill_time(f)
        if t is None or (through_ms > 0 and t > through_ms):
            raise ValueError(f"a fill of order {oid} carries a time outside the scanned window: {f.get('time')!r}")
        qty += sz
        notional += sz * px
        fee += _quote_exact_decimal(raw_fee, "fill fee")
        count += 1
    return qty, notional, fee, count


def _limit_retention_lost(scan, ev):
    if len(scan.get("fills") or []) < HL_FILLS_RECENT_LIMIT:
        return False
    if ev.get("order_state") not in LIMIT_TERMINAL_STATES or not ev.get("executed_size"):
        return False
    horizon = ev.get("status_ms") or 0
    if horizon <= 0:
        return False
    times = [_recovery_fill_time(f) for f in scan["fills"]]
    if not times or None in times:
        return False
    return min(times) > horizon


def _limit_resting(ev, open_oids, oid):
    state = ev["order_state"]
    if open_oids is None:
        return True if state == "live" else None, ""
    listed = oid in open_oids
    if state == "live":
        if not listed:
            return True, "the order status reports the order live but the open-order list omits it"
        return True, ""
    if state in LIMIT_TERMINAL_STATES:
        if listed:
            return None, f"the order status reports {ev['order_status']!r} but the open-order list still carries it"
        return False, ""
    return (True if listed else None), ""


def limit_status_orders(adapter, symbol, oids, since_ms):
    lot = None
    lot_error = ""
    try:
        lot = adapter.lot_size_decimals(symbol)
    except Exception as e:
        lot_error = f"lot metadata unreadable: {e}"
    if lot is None and not lot_error:
        lot_error = f"lot metadata for {symbol} is unknown"
    evidence = {oid: limit_order_status_evidence(adapter, symbol, oid) for oid in oids}
    observed_ms = int(time.time() * 1000)
    open_oids = None
    open_orders_error = ""
    try:
        open_oids = adapter.open_order_oids(symbol)
    except Exception as oe:
        open_orders_error = str(oe)
        print(f"[WARN] open_order_oids({symbol}) failed: {oe}", file=sys.stderr)

    results = []
    need_scan = []
    for oid in oids:
        ev = evidence[oid]
        entry = {
            "oid": oid,
            "coin": symbol,
            "order_status": ev["order_status"],
            "order_state": ev["order_state"],
            "orig_size": None if ev["orig_size"] is None else float(ev["orig_size"]),
            "executed_size": None if ev["executed_size"] is None else float(ev["executed_size"]),
            "placed_ms": ev["placed_ms"],
            "status_ms": ev["status_ms"],
            "status_error": ev["status_error"],
            "sz_decimals": lot,
            "filled_size": 0.0,
            "avg_px": 0.0,
            "fee": 0.0,
            "count": 0,
            "fills_proven": False,
            "fills_error": "",
            "fills_reason": "",
        }
        resting = None
        if not ev["status_error"]:
            resting, conflict = _limit_resting(ev, open_oids, oid)
            if conflict:
                entry["status_error"] = conflict
        entry["resting"] = resting
        if entry["status_error"]:
            entry["fills_error"] = f"the order status is unproven ({entry['status_error']}), so its fills cannot be proven"
            entry["fills_reason"] = "retryable"
        elif ev["order_state"] == "live" and ev["executed_size"] == 0:
            entry["fills_proven"] = True
        elif lot_error:
            entry["fills_error"] = lot_error
            entry["fills_reason"] = "retryable"
        elif ev["placed_ms"] <= 0:
            entry["fills_error"] = "the order status carries no placement time, so the fill window cannot be bounded"
            entry["fills_reason"] = "retryable"
        else:
            need_scan.append(entry)
        results.append(entry)

    if need_scan:
        start = min([int(since_ms)] + [evidence[e["oid"]]["placed_ms"] for e in need_scan])
        scan = None
        scan_error = ""
        try:
            scan = scan_recovery_fills(adapter, start)
        except Exception as e:
            scan_error = f"fill history unreadable: {e}"
        for entry in need_scan:
            _prove_limit_fills(entry, evidence[entry["oid"]], scan, scan_error, symbol, lot, observed_ms)
    return results, open_orders_error


def _prove_limit_fills(entry, ev, scan, scan_error, symbol, lot, observed_ms):
    oid = entry["oid"]
    if scan_error:
        entry["fills_error"] = scan_error
        entry["fills_reason"] = "retryable"
        return
    if not scan["complete"]:
        if _limit_retention_lost(scan, ev):
            entry["fills_error"] = (f"the venue retains only its most recent {HL_FILLS_RECENT_LIMIT} fills and the retained history "
                                    f"starts after this order ended, so its executed size can never be matched to fills")
            entry["fills_reason"] = "permanent"
            return
        entry["fills_error"] = f"the fill history is incomplete: {scan['reason'] or 'unknown reason'}"
        entry["fills_reason"] = "retryable"
        return
    if scan["through_ms"] < observed_ms:
        entry["fills_error"] = "the fill history does not reach the order status read"
        entry["fills_reason"] = "retryable"
        return
    if scan["conflicts"]:
        entry["fills_error"] = f"the fill history returned {len(scan['conflicts'])} conflicting duplicate fill row(s)"
        entry["fills_reason"] = "retryable"
        return
    try:
        qty, notional, fee, count = _limit_fill_totals(scan["fills"], symbol, oid, scan["through_ms"])
        executed = ev["executed_size"]
        if not lot_quantity_equal(qty, executed, lot):
            if qty < executed:
                raise ValueError(f"the fill history shows {qty} of the {executed} the order executed (fill index lag or a missing fill)")
            raise ValueError(f"the fill history shows {qty}, more than the {executed} the order executed")
    except ValueError as e:
        entry["fills_error"] = str(e)
        entry["fills_reason"] = "retryable"
        return
    entry["fills_proven"] = True
    entry["filled_size"] = float(executed)
    entry["avg_px"] = float(notional / qty) if qty > 0 else 0.0
    entry["fee"] = float(fee)
    entry["count"] = count


def _quote_exact_decimal(value, label):
    _recovery_float(value, label)
    try:
        out = Decimal(str(value).strip())
    except (InvalidOperation, ValueError):
        raise ValueError(f"{label} is not a number: {value!r}")
    if not out.is_finite():
        raise ValueError(f"{label} is not finite: {value!r}")
    return out


def _quote_decimal_text(value):
    text = format(value, "f")
    if "." in text:
        text = text.rstrip("0").rstrip(".")
    if text in ("", "-0"):
        return "0"
    return text


def _quote_print(out, code=0):
    print(json.dumps(out, cls=SafeEncoder))
    if code:
        sys.exit(code)


def quote_status_outcome(resp, now_ms):
    if not isinstance(resp, dict):
        return {"status": "unknown", "venue_time_ms": now_ms, "detail": f"orderStatus returned no object: {resp!r}"}
    top = resp.get("status")
    if top == "unknownOid":
        return {"status": "absent", "venue_time_ms": now_ms, "detail": "the venue does not know this client id"}
    if top != "order":
        return {"status": "unknown", "venue_time_ms": now_ms, "detail": f"orderStatus returned status {top!r}"}
    wrapper = resp.get("order")
    if not isinstance(wrapper, dict) or not isinstance(wrapper.get("order"), dict):
        return {"status": "unknown", "venue_time_ms": now_ms, "detail": "orderStatus returned no order body"}
    order = wrapper["order"]
    status = str(wrapper.get("status") or "")
    try:
        orig = _quote_exact_decimal(order.get("origSz", order.get("sz")), "origSz")
        remaining = _quote_exact_decimal(order.get("sz"), "sz")
    except ValueError as e:
        return {"status": "unknown", "venue_time_ms": now_ms, "detail": str(e)}
    executed = orig if status == "filled" else max(orig - remaining, Decimal(0))
    filled_text = _quote_decimal_text(executed)
    try:
        ts = int(wrapper.get("statusTimestamp") or order.get("timestamp") or now_ms)
    except (TypeError, ValueError):
        ts = now_ms
    try:
        accepted = int(order.get("timestamp") or 0)
    except (TypeError, ValueError):
        accepted = 0
    out = {"venue_order_id": str(order.get("oid", "")), "venue_time_ms": ts, "filled_qty": filled_text}
    state = venue_order_state(status)
    if state == "live":
        out.update({"status": "resting", "accepted_at_ms": accepted})
    elif state == "triggered":
        out.update({"status": "triggered", "accepted_at_ms": accepted})
    elif state == "filled":
        out.update({"status": "filled"})
    elif state in ("cancelled", "rejected"):
        out.update({"status": state, "detail": status})
    else:
        out.update({"status": "unknown", "detail": f"unfamiliar order state {status!r}"})
    return out


def quote_place_outcome(resp, now_ms):
    if isinstance(resp, dict) and resp.get("status") == "err":
        return {"status": "rejected", "venue_time_ms": now_ms, "detail": f"the venue refused the action: {resp.get('response')}"}
    kind, payload = _classify_sl_response(resp)
    if kind == "resting":
        return {"status": "resting", "venue_order_id": str(payload), "venue_time_ms": now_ms, "accepted_at_ms": now_ms}
    if kind == "filled":
        filled = ""
        try:
            st = resp["response"]["data"]["statuses"][0]["filled"]
            filled = str(st.get("totalSz") or "")
        except Exception:
            filled = ""
        out = {"status": "filled", "venue_order_id": str(payload), "venue_time_ms": now_ms}
        if filled:
            out["filled_qty"] = filled
        return out
    if kind == "error":
        return {"status": "rejected", "venue_time_ms": now_ms, "detail": str(payload)}
    return {"status": "unknown", "venue_time_ms": now_ms, "detail": f"the placement returned no usable status: {resp!r}"}


def run_quote_place(symbol, side, size, limit_price, trigger_px, tif, cloid, role, expires_at_ms, reduce_only, mode):
    now_ms = int(time.time() * 1000)
    out = {"platform": "hyperliquid", "symbol": symbol, "client_order_id": cloid, "checked_at_ms": now_ms}
    if mode != "live":
        out["error"] = "--quote-place requires --mode=live"
        out["outcome"] = {"status": "rejected", "venue_time_ms": now_ms, "detail": out["error"]}
        _quote_print(out, 1)
    if now_ms >= int(expires_at_ms):
        out["outcome"] = {"status": "rejected", "venue_time_ms": now_ms, "detail": "the request expired before submission; nothing was sent"}
        _quote_print(out)
        return
    hl_request_channel.declare_operation("stop" if role == "stop" else "close" if reduce_only else "entry")
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        out["account"] = hyperliquid_account_key(adapter.account_address)
        adapter.set_order_expiry(int(expires_at_ms))
        is_buy = side == "buy"
        if role == "stop":
            adapter.check_quote_request(symbol, size, trigger_px)
        elif role in ("bid", "ask", "close"):
            adapter.check_quote_request(symbol, size, limit_price)
        else:
            raise ValueError(f"unknown quote role {role!r}")
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        out["outcome"] = {"status": "rejected", "venue_time_ms": now_ms, "detail": f"refused before submission: {e}"}
        _quote_print(out)
        return
    mark = hl_request_channel.order_mark()
    try:
        if role == "stop":
            resp = adapter.place_stop_loss(symbol, float(size), float(trigger_px), is_buy, cloid=cloid, require_exact=True)
        else:
            resp = adapter.limit_open(symbol, is_buy, float(size), float(limit_price), tif=tif, cloid=cloid,
                                      reduce_only=bool(reduce_only), require_exact=True)
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        if hl_request_channel.not_sent(e, mark):
            out["outcome"] = {"status": "rejected", "venue_time_ms": now_ms, "detail": f"refused before submission: {e}"}
            _quote_print(out)
            return
        out["error"] = f"quote placement outcome is unknown: {e}"
        out["outcome"] = {"status": "unknown", "venue_time_ms": int(time.time() * 1000), "detail": out["error"]}
        _quote_print(out, 1)
    out["outcome"] = quote_place_outcome(resp, int(time.time() * 1000))
    _quote_print(out)


def run_quote_cancel(symbol, cloid, oid, mode):
    now_ms = int(time.time() * 1000)
    out = {"platform": "hyperliquid", "symbol": symbol, "client_order_id": cloid, "checked_at_ms": now_ms}
    if mode != "live":
        out["error"] = "--quote-cancel requires --mode=live"
        _quote_print(out, 1)
    hl_request_channel.declare_operation("cancel")
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        out["account"] = hyperliquid_account_key(adapter.account_address)
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        out["error"] = f"adapter construction failed before the cancel was sent: {e}"
        out["outcome"] = {"status": "unknown", "venue_time_ms": now_ms, "detail": out["error"]}
        _quote_print(out, 1)
    cancel_detail = ""
    try:
        resp = adapter.cancel_by_cloid(symbol, cloid)
        cancel_detail = json.dumps(resp, sort_keys=True, default=str)
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        cancel_detail = f"cancel request failed: {e}"
    try:
        status = quote_status_outcome(adapter.query_order_by_cloid(cloid), int(time.time() * 1000))
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        status = {"status": "unknown", "venue_time_ms": int(time.time() * 1000), "detail": f"the post-cancel status read failed: {e}"}
    status["detail"] = (status.get("detail", "") + " | cancel: " + cancel_detail).strip(" |")
    out["outcome"] = status
    _quote_print(out)


def run_quote_status(symbol, cloid, mode):
    now_ms = int(time.time() * 1000)
    out = {"platform": "hyperliquid", "symbol": symbol, "client_order_id": cloid, "checked_at_ms": now_ms}
    if mode != "live":
        out["error"] = "--quote-status requires --mode=live"
        _quote_print(out, 1)
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        out["account"] = hyperliquid_account_key(adapter.account_address)
        out["outcome"] = quote_status_outcome(adapter.query_order_by_cloid(cloid), int(time.time() * 1000))
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        out["error"] = f"quote status read failed: {e}"
        _quote_print(out, 1)
    _quote_print(out)


def _quote_fill_key(f):
    return (str(f.get("coin")), str(f.get("oid")), str(f.get("time")), str(f.get("tid")))


def _quote_canonical_fill(f, account):
    side = f.get("side")
    if side == "B":
        side = "buy"
    elif side == "A":
        side = "sell"
    cloid = f.get("cloid")
    return {
        "account": account,
        "namespace": "",
        "coin": str(f.get("coin") or ""),
        "side": str(side or ""),
        "px": str(f.get("px") if f.get("px") is not None else ""),
        "size": str(f.get("sz") if f.get("sz") is not None else ""),
        "fee": str(f.get("fee") if f.get("fee") is not None else ""),
        "fee_asset": str(f.get("feeToken") or "USDC"),
        "start_position": "" if f.get("startPosition") in (None, "") else str(f.get("startPosition")),
        "time_ms": int(f.get("time")),
        "trade_id": "" if f.get("tid") is None else str(f.get("tid")),
        "order_id": "" if f.get("oid") is None else str(f.get("oid")),
        "client_order_id": str(cloid).lower() if cloid else "",
        "raw": json.dumps(f, sort_keys=True, separators=(",", ":"), default=str),
    }


def scan_quote_fills(adapter, coin, since_ms, until_ms, account):
    start = int(since_ms)
    until = int(until_ms or 0)
    kept = {}
    order = []
    conflicts = []
    pages = 0
    max_pages = HL_FILLS_RECENT_LIMIT // HL_FILLS_MIN_PAGE + 1
    coverage = {"complete": False, "from_ms": int(since_ms), "through_ms": 0, "reason": "", "pages": 0}
    while True:
        if pages >= max_pages:
            coverage["reason"] = f"the fill history needs more than {max_pages} pages"
            break
        requested_at = int(time.time() * 1000)
        page = adapter.user_fills_since(start)
        pages += 1
        coverage["pages"] = pages
        if not isinstance(page, list):
            raise ValueError(f"userFillsByTime returned no list: {page!r}")
        added = 0
        times = []
        malformed = ""
        for f in page:
            if not isinstance(f, dict):
                malformed = f"a fill page carries a non-object fill: {f!r}"
                break
            t = _recovery_fill_time(f)
            if t is None or f.get("tid") is None or f.get("oid") is None:
                malformed = "a fill page carries a fill with no time, trade id or order id"
                break
            times.append(t)
            key = _quote_fill_key(f)
            body = json.dumps(f, sort_keys=True, separators=(",", ":"), default=str)
            if key in kept:
                if kept[key][1] != body:
                    conflicts.append(f"fill {'|'.join(key)} was returned twice with different bodies")
                continue
            kept[key] = (f, body)
            order.append(key)
            added += 1
        if malformed:
            coverage["reason"] = malformed
            break
        if len(order) >= HL_FILLS_RECENT_LIMIT:
            coverage["reason"] = f"{len(order)} fills reach the {HL_FILLS_RECENT_LIMIT} fills the venue retains"
            break
        if added == 0 and len(page) >= HL_FILLS_MIN_PAGE:
            coverage["reason"] = "a full fill page did not advance in time"
            break
        if len(page) < HL_FILLS_MIN_PAGE:
            coverage["complete"] = True
            coverage["through_ms"] = min(until, requested_at) if until > 0 else requested_at
            break
        if times != sorted(times):
            coverage["reason"] = "a full fill page is not in time order"
            break
        if times[-1] <= start:
            coverage["reason"] = "a full fill page did not advance in time"
            break
        start = times[-1]
    fills = []
    for key in order:
        f = kept[key][0]
        if str(f.get("coin")) != coin:
            continue
        t = _recovery_fill_time(f)
        if until > 0 and t > until:
            continue
        fills.append(_quote_canonical_fill(f, account))
    return {"fills": fills, "coverage": coverage, "conflicts": conflicts}


def run_quote_recover(symbol, since_ms, until_ms, mode):
    now_ms = int(time.time() * 1000)
    out = {"platform": "hyperliquid", "symbol": symbol, "checked_at_ms": now_ms}
    if mode != "live":
        out["error"] = "--quote-recover requires --mode=live"
        _quote_print(out, 1)
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        account = hyperliquid_account_key(adapter.account_address)
        out["account"] = account
        out["recovery"] = scan_quote_fills(adapter, symbol, since_ms, until_ms, account)
        out["checked_at_ms"] = int(time.time() * 1000)
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        out["error"] = f"quote fill recovery failed: {e}"
        _quote_print(out, 1)
    _quote_print(out)


def run_quote_position(symbol, mode):
    now_ms = int(time.time() * 1000)
    out = {"platform": "hyperliquid", "symbol": symbol, "checked_at_ms": now_ms}
    if mode != "live":
        out["error"] = "--quote-position requires --mode=live"
        _quote_print(out, 1)
    try:
        from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
        adapter = HyperliquidExchangeAdapter()
        account = hyperliquid_account_key(adapter.account_address)
        read_at = int(time.time() * 1000)
        pos = adapter.strict_position(symbol)
        out["account"] = account
        out["position"] = {"account": account, "coin": symbol, "size": pos["size"], "liquidation_px": pos["liquidation_px"],
                           "free_margin": pos["free_margin"], "read_at_ms": read_at}
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        out["error"] = f"strict position read failed: {e}"
        _quote_print(out, 1)
    _quote_print(out)


def main():
    if "--batch-check" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--batch-check", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--timeframe", required=True)
        parser.add_argument("--ohlcv-limit", type=int, default=200)
        parser.add_argument("--atr-method", default="simple", choices=["simple", "wilder"])
        parser.add_argument("--mark-price", type=float, default=0.0)
        parser.add_argument("--regime-enabled", action="store_true", default=False)
        parser.add_argument("--regime-windows-spec-json", default="")
        parser.add_argument("--regime-payload-json", default=None)
        parser.add_argument("--market-stdin", action="store_true", default=False,
            help="#1524: the stdin envelope carries a sealed market payload; never fetch candles here.")
        parser.add_argument("--decision-regime-timeframe", default="",
            help="#1712: regime timeframe for closed-bar decision slots; defaults to --timeframe.")
        parser.add_argument("--probe-only", action="store_true",
            help="Startup compatibility probe (#1442): validate argv shape and exit 0 before reading stdin.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        symbol = args.symbol
        timeframe = args.timeframe
        market = None
        try:
            slots, market = parse_batch_request(sys.stdin.read())
            if args.market_stdin and market is None:
                raise ValueError("--market-stdin was set but the envelope carries no 'market' object")
        except Exception as e:
            traceback.print_exc(file=sys.stderr)
            print(json.dumps({
                "platform": "hyperliquid",
                "symbol": symbol,
                "timeframe": timeframe,
                "timestamp": datetime.now(timezone.utc).isoformat(),
                "error": f"invalid batch payload: {e}",
                "error_scope": "shared_state",
                "results": [],
            }, cls=SafeEncoder))
            sys.exit(1)
        regime_windows_spec = parse_regime_windows_spec_json(args.regime_windows_spec_json or None)
        envelope, exit_code = run_batch_signal_check(
            symbol, timeframe, slots,
            ohlcv_limit=args.ohlcv_limit,
            atr_method=args.atr_method,
            mark_price=args.mark_price,
            regime_enabled=args.regime_enabled,
            regime_windows_spec=regime_windows_spec,
            regime_payload_json=args.regime_payload_json,
            market=market,
            decision_regime_timeframe=args.decision_regime_timeframe,
        )
        print(json.dumps(envelope, cls=SafeEncoder))
        if exit_code:
            sys.exit(exit_code)
        return
    if "--fetch-atr" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--fetch-atr", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--timeframe", required=True)
        parser.add_argument("--period", type=int, default=14)
        parser.add_argument("--atr-method", default="simple", choices=["simple", "wilder"])
        parser.add_argument("--probe-only", action="store_true",
            help="Startup compatibility probe: validate argv shape and exit 0.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        run_fetch_atr(args.symbol, args.timeframe, args.period, args.atr_method)
        return
    if "--sync-protection" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--sync-protection", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--side", required=True, choices=["long", "short"])
        parser.add_argument("--size", type=float, required=True)
        parser.add_argument("--avg-cost", type=float, required=True)
        parser.add_argument("--entry-atr", type=float, required=True)
        parser.add_argument("--stop-loss-atr-mult", type=float, default=0.0)
        parser.add_argument("--tp1-atr-mult", type=float, default=0.0)
        parser.add_argument("--tp1-fraction", type=float, default=0.0)
        parser.add_argument("--tp2-atr-mult", type=float, default=0.0)
        parser.add_argument("--tp-tiers-json", default="")
        parser.add_argument("--stop-loss-oid", type=int, default=0)
        parser.add_argument("--tp1-oid", type=int, default=0)
        parser.add_argument("--tp2-oid", type=int, default=0)
        parser.add_argument("--tp-oids-json", default="")
        parser.add_argument("--tp-armed-tiers-json", default="")
        parser.add_argument(
            "--reconcile-fill-hints-json",
            default="",
            help="Optional JSON array from Go reconciler prefetch (#759); skips duplicate userFills per OID.",
        )
        parser.add_argument(
            "--force-sl-replace",
            action="store_true",
            help="#843: cancel resting SL and re-place when dynamic regime changes.",
        )
        parser.add_argument(
            "--force-tp-replace-json",
            default="",
            help="#843: JSON bool[] — cancel+replace resting TP tiers when true.",
        )
        parser.add_argument(
            "--cancel-tp-oids-json",
            default="",
            help="#843: JSON int[] — surplus resting TP OIDs to cancel after tier-count shrink.",
        )
        parser.add_argument("--stop-loss-trigger-px", type=float, default=None)
        parser.add_argument("--preserve-moved-stop", action="store_true")
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
            help="Startup compatibility probe: validate argv shape and exit 0.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        tp_tiers = json.loads(args.tp_tiers_json) if args.tp_tiers_json else None
        tp_oids = json.loads(args.tp_oids_json) if args.tp_oids_json else None
        tp_armed_tiers = (
            json.loads(args.tp_armed_tiers_json) if args.tp_armed_tiers_json else None
        )
        force_tp_replace = (
            json.loads(args.force_tp_replace_json) if args.force_tp_replace_json else None
        )
        cancel_tp_oids = (
            json.loads(args.cancel_tp_oids_json) if args.cancel_tp_oids_json else None
        )
        run_sync_protection(
            args.symbol,
            args.side,
            args.size,
            args.avg_cost,
            args.entry_atr,
            args.mode,
            stop_loss_atr_mult=args.stop_loss_atr_mult,
            tp1_atr_mult=args.tp1_atr_mult,
            tp1_fraction=args.tp1_fraction,
            tp2_atr_mult=args.tp2_atr_mult,
            stop_loss_oid=args.stop_loss_oid,
            tp1_oid=args.tp1_oid,
            tp2_oid=args.tp2_oid,
            tp_tiers=tp_tiers,
            tp_oids=tp_oids,
            tp_armed_tiers=tp_armed_tiers,
            force_sl_replace=bool(args.force_sl_replace),
            force_tp_replace=force_tp_replace,
            cancel_tp_oids=cancel_tp_oids,
            reconcile_fill_hints_json=args.reconcile_fill_hints_json or "",
            stop_loss_trigger_px=args.stop_loss_trigger_px,
            preserve_moved_stop=bool(args.preserve_moved_stop),
        )
    elif "--update-stop-loss" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--update-stop-loss", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--side", required=True, choices=["long", "short"])
        parser.add_argument("--size", type=float, required=True)
        parser.add_argument("--trigger-px", type=float, required=True)
        parser.add_argument("--mode", default="live")
        parser.add_argument("--cancel-stop-loss-oid", type=int, default=0,
                            help="the resting stop OID to modify in place; a fresh stop is placed only when it is already gone")
        parser.add_argument("--probe-only", action="store_true",
                            help="startup compatibility probe: validate the argv shape and the imports and exit 0 without trading")
        args = parser.parse_args()
        if args.probe_only:
            from platforms.hyperliquid.adapter import HyperliquidExchangeAdapter
            print(json.dumps({"contract": "hl_update_stop_loss_v1", "probe": True}))
            sys.exit(0)
        run_update_stop_loss(args.symbol, args.side, args.size, args.trigger_px, args.mode,
                             cancel_oid=args.cancel_stop_loss_oid)
    elif "--list-open-order-oids" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--list-open-order-oids", action="store_true")
        parser.add_argument("--symbol", default="")
        parser.add_argument("--probe-only", action="store_true")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        run_list_open_order_oids(args.symbol or None)
    elif "--recover-entry" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--recover-entry", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--cloid", required=True)
        parser.add_argument("--stop-cloid", default="")
        parser.add_argument("--since-ms", type=int, required=True)
        parser.add_argument("--until-ms", type=int, required=True)
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#1769): validate argv shape and exit 0 without reading the venue.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        run_recover_entry(args.symbol, args.cloid, args.stop_cloid, args.since_ms, args.mode, until_ms=args.until_ms)
    elif "--execute" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--execute", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--side", required=True, choices=["buy", "sell"])
        parser.add_argument("--size", type=float, default=0.0)
        parser.add_argument("--close-full-position", action="store_true", default=False,
                            help="close entire on-chain residual via market_close(sz=None); mutually exclusive with --size (#592)")
        parser.add_argument("--mode", default="live")
        parser.add_argument("--stop-loss-pct", type=float, default=0.0,
                            help="place a reduce-only SL trigger this pct away from fill (#412)")
        parser.add_argument("--cancel-stop-loss-oid", type=int, action="append", default=[],
                            help="cancel this trigger OID before placing the new order (#412)")
        parser.add_argument("--prev-pos-qty", type=float, default=0.0,
                            help="abs qty of existing position being flipped, so SL is sized against the new net position (#421)")
        parser.add_argument("--margin-mode", default="",
                            help="enforce 'isolated' or 'cross' margin via update_leverage before the order; only safe on a fresh open from flat (#486)")
        parser.add_argument("--leverage", type=float, default=0.0,
                            help="leverage to set alongside --margin-mode (HL update_leverage takes both in one call) (#486)")
        parser.add_argument("--account-leverage", type=int, default=0,
                            help="on-chain leverage observed in Go's clearinghouseState snapshot; when paired with --account-margin-mode lets Python skip the duplicate get_position_leverage /info call (#768)")
        parser.add_argument("--account-margin-mode", default="",
                            help="on-chain margin mode observed in Go's clearinghouseState snapshot; see --account-leverage (#768)")
        parser.add_argument("--close-mode", default="", choices=["", "reduce_only", "cross"],
                            help="sized close lane set by Go for a close only: reduce_only sends a reduce-only IOC, cross sends the netted IOC; both floor the size to the lot (#1577)")
        parser.add_argument("--cloid", default="",
                            help="#1769: client order id of a guarded closed-bar entry, saved by Go before submission")
        parser.add_argument("--stop-cloid", default="",
                            help="#1769: client order id of the initial stop placed after a guarded entry")
        parser.add_argument("--expires-after-ms", type=int, default=0,
                            help="#1769: venue deadline for the guarded entry order; a later arrival is rejected")
        parser.add_argument("--stop-expires-after-ms", type=int, default=0,
                            help="#1769: venue deadline for the initial stop of a guarded entry")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (PR #769): validate execute-mode argv shape — including --account-leverage / --account-margin-mode — and exit 0 without trading.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        if not args.close_full_position and args.size <= 0:
            print(json.dumps({"error": "--size must be > 0 unless --close-full-position is set"}))
            sys.exit(1)
        run_execute(args.symbol, args.side, args.size, args.mode,
                    stop_loss_pct=args.stop_loss_pct, cancel_oid=args.cancel_stop_loss_oid,
                    prev_pos_qty=args.prev_pos_qty,
                    margin_mode=args.margin_mode, leverage=args.leverage,
                    close_full_position=args.close_full_position,
                    account_leverage=args.account_leverage,
                    account_margin_mode=args.account_margin_mode,
                    close_mode=args.close_mode,
                    cloid=args.cloid,
                    stop_cloid=args.stop_cloid,
                    expires_after_ms=args.expires_after_ms,
                    stop_expires_after_ms=args.stop_expires_after_ms)
    elif "--quote-place" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--quote-place", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--side", required=True, choices=["buy", "sell"])
        parser.add_argument("--size", required=True)
        parser.add_argument("--limit-price", default="")
        parser.add_argument("--trigger-px", default="")
        parser.add_argument("--tif", default="Alo", choices=["Alo", "Gtc", "Ioc"])
        parser.add_argument("--cloid", required=True)
        parser.add_argument("--role", required=True, choices=["bid", "ask", "stop", "close"])
        parser.add_argument("--expires-at-ms", type=int, required=True)
        parser.add_argument("--reduce-only", action="store_true")
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#1860): validate argv shape and exit 0 without trading.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        if args.role == "stop" and not args.trigger_px:
            _quote_print({"error": "--role=stop needs --trigger-px", "outcome": {"status": "rejected", "detail": "no trigger price"}}, 1)
        if args.role != "stop" and not args.limit_price:
            _quote_print({"error": "a quote order needs --limit-price", "outcome": {"status": "rejected", "detail": "no limit price"}}, 1)
        run_quote_place(args.symbol, args.side, args.size, args.limit_price, args.trigger_px, args.tif, args.cloid,
                        args.role, args.expires_at_ms, args.reduce_only, args.mode)
    elif "--quote-cancel" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--quote-cancel", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--cloid", required=True)
        parser.add_argument("--oid", default="")
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#1860): validate argv shape and exit 0 without trading.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        run_quote_cancel(args.symbol, args.cloid, args.oid, args.mode)
    elif "--quote-status" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--quote-status", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--cloid", required=True)
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#1860): validate argv shape and exit 0 without reading the venue.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        run_quote_status(args.symbol, args.cloid, args.mode)
    elif "--quote-recover" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--quote-recover", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--since-ms", type=int, required=True)
        parser.add_argument("--until-ms", type=int, required=True)
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#1860): validate argv shape and exit 0 without reading the venue.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        run_quote_recover(args.symbol, args.since_ms, args.until_ms, args.mode)
    elif "--quote-position" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--quote-position", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#1860): validate argv shape and exit 0 without reading the venue.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        run_quote_position(args.symbol, args.mode)
    elif "--limit-open" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--limit-open", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--side", required=True, choices=["buy", "sell"])
        parser.add_argument("--size", type=float, required=True)
        parser.add_argument("--limit-price", type=float, required=True)
        parser.add_argument("--tif", default="Alo", choices=["Alo", "Gtc", "Ioc"],
                            help="time-in-force: Alo=post-only maker (default), Gtc=allow immediate marketable fill")
        parser.add_argument("--mode", default="live")
        parser.add_argument("--margin-mode", default="",
                            help="enforce 'isolated'/'cross' via update_leverage before resting the order (#486 parity)")
        parser.add_argument("--leverage", type=float, default=0.0)
        parser.add_argument("--account-leverage", type=int, default=0)
        parser.add_argument("--account-margin-mode", default="")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#883): validate argv shape and exit 0 without trading.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        if args.size <= 0:
            print(json.dumps({"error": "--size must be > 0"}))
            sys.exit(1)
        if args.limit_price <= 0:
            print(json.dumps({"error": "--limit-price must be > 0"}))
            sys.exit(1)
        run_limit_open(args.symbol, args.side, args.size, args.limit_price, args.mode,
                       tif=args.tif, margin_mode=args.margin_mode, leverage=args.leverage,
                       account_leverage=args.account_leverage,
                       account_margin_mode=args.account_margin_mode)
    elif "--limit-status" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--limit-status", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--oids-json", required=True,
                            help="JSON array of resting order OIDs to poll")
        parser.add_argument("--since-ms", type=int, default=0,
                            help="userFills lookback floor in epoch ms; 0 = default 7-day window")
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#883): validate argv shape and exit 0.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        try:
            oids = json.loads(args.oids_json)
        except Exception as e:
            print(json.dumps({"error": f"invalid --oids-json: {e}"}))
            sys.exit(1)
        if not isinstance(oids, list):
            print(json.dumps({"error": "--oids-json must be a JSON array"}))
            sys.exit(1)
        run_limit_status(args.symbol, oids, args.mode, since_ms=args.since_ms)
    elif "--cancel-order" in sys.argv:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("--cancel-order", action="store_true")
        parser.add_argument("--symbol", required=True)
        parser.add_argument("--oid", type=int, required=True)
        parser.add_argument("--mode", default="live")
        parser.add_argument("--probe-only", action="store_true",
                            help="Startup compatibility probe (#883): validate argv shape and exit 0.")
        args = parser.parse_args()
        if args.probe_only:
            sys.exit(0)
        if args.oid <= 0:
            print(json.dumps({"error": "--oid must be > 0"}))
            sys.exit(1)
        run_cancel_order(args.symbol, args.oid, args.mode)
    else:
        import argparse
        parser = argparse.ArgumentParser()
        parser.add_argument("strategy")
        parser.add_argument("symbol")
        parser.add_argument("timeframe")
        parser.add_argument("--mode", default="paper")
        parser.add_argument("--htf-filter", action="store_true", default=False)
        parser.add_argument("--regime-enabled", action="store_true", default=False)
        parser.add_argument("--regime-windows-spec-json", default="")
        parser.add_argument("--ohlcv-limit", type=int, default=200)
        parser.add_argument("--regime-atr-window", default="")
        parser.add_argument("--regime-payload-json", default=None)
        parser.add_argument("--atr-method", default="simple", choices=["simple", "wilder"])
        parser.add_argument("--regime-directional-window", default="")
        parser.add_argument("--params", default=None)
        parser.add_argument("--open-strategy", default=None)
        parser.add_argument("--close-strategies", default=None)
        parser.add_argument("--strategy-refs", default=None,
                            help="#640: JSON {'open':{name,params},'closes':[{name,params}...]}; "
                                 "supersedes --params/--open-strategy/--close-strategies when set")
        parser.add_argument("--position-side", default="")
        parser.add_argument("--position-avg-cost", type=float, default=None)
        parser.add_argument("--position-qty", type=float, default=None)
        parser.add_argument("--position-initial-qty", type=float, default=None)
        parser.add_argument("--position-entry-atr", type=float, default=None)
        parser.add_argument("--position-regime", default="")
        parser.add_argument("--position-risk-anchor-price", type=float, default=None)
        parser.add_argument("--mark-price", type=float, default=0.0,
            help="Optional mid from Go's fetchHyperliquidMids cycle; when >0 skips adapter.get_spot_price's duplicate /info allMids call (#768).")
        parser.add_argument("--market-stdin", action="store_true", default=False,
            help="#1524: read the sealed market payload from stdin; never fetch candles, higher-timeframe frames or funding here.")
        parser.add_argument("--allow-no-edge", nargs="?", const=True, default=None,
            help="#1681: operator acknowledgement for a no_edge open/close-fallback reference outside explicit paper mode.")
        parser.add_argument("--closed-bar-decisions", action="store_true", default=False,
            help="#1712: decide signals and entry ATR on the last closed bar; protection keeps current inputs.")
        parser.add_argument("--decision-regime-timeframe", default="",
            help="#1712: regime timeframe for the closed-bar decision view; defaults to the strategy timeframe.")
        parser.add_argument("--resting-tp-rule-json", default=None,
            help="#1727: paper-only resting take-profit trade-through rule request from Go; live mode refuses it.")
        parser.add_argument("--stop-atr-json", default=None,
            help="#2216: closed-bar ATR observation request for an opted-in live_atr_stop position; never fails the check.")
        parser.add_argument("--probe-only", action="store_true",
            help="Startup compatibility probe (#645): validate argv shape and exit 0.")
        args = parser.parse_args()
        if args.probe_only:
            from strategy_composition import parse_strategy_refs_arg
            try:
                parse_strategy_refs_arg(args.strategy_refs)
            except ValueError as e:
                print(f"invalid --strategy-refs: {e}", file=sys.stderr)
                sys.exit(2)
            sys.exit(0)
        market = None
        if args.market_stdin:
            try:
                market = parse_market_stdin(sys.stdin.read())
            except Exception as e:
                traceback.print_exc(file=sys.stderr)
                print(json.dumps({
                    "strategy": args.strategy,
                    "symbol": args.symbol,
                    "timeframe": args.timeframe,
                    "signal": 0,
                    "price": 0,
                    "indicators": {},
                    "regime": None,
                    "mode": args.mode,
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"invalid market payload: {e}",
                }, cls=SafeEncoder))
                sys.exit(1)
        from strategy_composition import parse_strategy_refs_arg
        try:
            refs = parse_strategy_refs_arg(args.strategy_refs)
        except ValueError as e:
            print(json.dumps({
                "strategy": args.strategy,
                "symbol": args.symbol,
                "timeframe": args.timeframe,
                "signal": 0,
                "price": 0,
                "indicators": {},
                "regime": None,
                "mode": args.mode,
                "platform": "hyperliquid",
                "timestamp": datetime.now(timezone.utc).isoformat(),
                "error": f"invalid --strategy-refs: {e}",
            }, cls=SafeEncoder))
            sys.exit(1)
        open_strategy_name = refs["open_name"] if refs else args.open_strategy
        close_strategies_arg = refs["close_csv"] if refs else args.close_strategies
        params_override = refs["open_params"] if refs else (json.loads(args.params) if args.params else None)
        close_params_by_name = refs["close_params_by_name"] if refs else None
        position_ctx = _position_ctx_from_args(args)
        regime_windows_spec = parse_regime_windows_spec_json(args.regime_windows_spec_json or None)
        resting_rule = None
        if args.resting_tp_rule_json is not None:
            try:
                resting_rule = json.loads(args.resting_tp_rule_json)
                if not isinstance(resting_rule, dict):
                    raise ValueError("--resting-tp-rule-json must be a JSON object")
            except ValueError as e:
                print(json.dumps({
                    "strategy": args.strategy,
                    "symbol": args.symbol,
                    "timeframe": args.timeframe,
                    "signal": 0,
                    "price": 0,
                    "indicators": {},
                    "regime": None,
                    "mode": args.mode,
                    "platform": "hyperliquid",
                    "timestamp": datetime.now(timezone.utc).isoformat(),
                    "error": f"invalid --resting-tp-rule-json: {e}",
                }, cls=SafeEncoder))
                sys.exit(1)
        run_signal_check(
            args.strategy, args.symbol, args.timeframe, args.mode,
            args.htf_filter, params_override, open_strategy_name,
            close_strategies_arg,
            args.position_side, position_ctx,
            regime_enabled=args.regime_enabled,
            regime_windows_spec=regime_windows_spec,
            ohlcv_limit=args.ohlcv_limit,
            regime_atr_window=args.regime_atr_window,
            regime_payload_json=args.regime_payload_json,
            close_params_by_name=close_params_by_name,
            atr_method=args.atr_method,
            mark_price=args.mark_price,
            market=market,
            close_owner=refs["close_owner"] if refs else None,
            invert_open_signal=refs.get("invert_open_signal") if refs and "invert_open_signal" in refs else None,
            open_side=refs.get("open_side") if refs and "open_side" in refs else None,
            mode_args=sys.argv[1:],
            closed_bar=args.closed_bar_decisions,
            decision_regime_timeframe=args.decision_regime_timeframe,
            resting_tp_rule=resting_rule,
            regime_override=refs.get("regime_override") if refs else None,
            stop_atr=args.stop_atr_json,
        )


if __name__ == "__main__":
    main()
