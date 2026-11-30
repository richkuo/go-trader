#!/usr/bin/env python3

from __future__ import annotations

import argparse
import json
import os
import sys
from datetime import datetime, timezone
from typing import Any, Dict, List

import pandas as pd

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
sys.path.insert(0, ROOT)
sys.path.insert(0, os.path.join(ROOT, "shared_tools"))
sys.path.insert(0, os.path.join(ROOT, "backtest"))

from atr import ensure_atr_indicator
from regime import normalize_regime_gate_on_failure
from backtester import Backtester, CloseCapabilityError
from registry_loader import load_registry, registry_for_strategy_type
from run_backtest import (SIMULATOR_HTF_TOP_UP_BUDGET_S, _apply_htf_filter_to_df,
                          _atr_window_evidence, _htf_trend_series,
                          _resolve_regime_windows_spec, live_stop_engine_inputs,
                          stop_raw_fields)
from backtester import (STOP_FIELD_KEYS, STOP_GEOMETRY_INPUT_KEYS, STOP_UNITS_PREVIEW,
                        normalize_regime_side_certification, regime_side_config_errors)


def _fee_platform(platform: str, strategy_type: str) -> str:
    if strategy_type in ("perps", "manual") and platform == "hyperliquid":
        return "hyperliquid"
    if strategy_type == "perps" and platform == "okx":
        return "okx-perps"
    if platform in ("binanceus", "hyperliquid", "robinhood", "luno", "okx", "okx-perps"):
        return platform
    return "binanceus"


def _resolve_gate_on_failure(cfg: Dict[str, Any], regime_cfg: Dict[str, Any]) -> str:
    per_raw = str(cfg.get("regime_gate_on_failure") or "").strip().lower()
    glob_gate = normalize_regime_gate_on_failure(regime_cfg.get("gate_on_failure"))
    return normalize_regime_gate_on_failure(per_raw) if per_raw else glob_gate


def _candles_to_df(candles: List[dict]) -> pd.DataFrame:
    if not candles:
        return pd.DataFrame()
    rows = []
    index = []
    for candle in candles:
        ts = int(candle.get("time") or 0)
        if ts <= 0:
            continue
        dt = datetime.fromtimestamp(ts, tz=timezone.utc)
        rows.append(
            {
                "open": float(candle.get("open") or 0),
                "high": float(candle.get("high") or 0),
                "low": float(candle.get("low") or 0),
                "close": float(candle.get("close") or 0),
                "volume": float(candle.get("volume") or 0),
            }
        )
        index.append(dt)
    if not rows:
        return pd.DataFrame()
    df = pd.DataFrame(rows, index=pd.DatetimeIndex(index, tz=timezone.utc))
    return df.sort_index()


def _trade_to_markers(trade: dict) -> List[dict]:
    markers: List[dict] = []
    entry_ts = _parse_ts(trade.get("entry_date"))
    exit_ts = _parse_ts(trade.get("exit_date"))
    side = str(trade.get("side") or "long").lower()
    entry_price = float(trade.get("entry_price") or 0)
    exit_price = float(trade.get("exit_price") or 0)
    pnl = float(trade.get("pnl") or 0)

    if entry_ts:
        if side == "short":
            markers.append(_marker(entry_ts, "sell", False, entry_price))
        else:
            markers.append(_marker(entry_ts, "buy", False, entry_price))
    if exit_ts:
        markers.append(_marker(exit_ts, "close", True, exit_price, pnl))
    return markers


def _parse_ts(raw: Any) -> int:
    if raw is None or raw == "" or raw == "None":
        return 0
    if isinstance(raw, (int, float)):
        return int(raw)
    text = str(raw).strip()
    if not text:
        return 0
    try:
        if text.isdigit():
            return int(text)
        dt = pd.Timestamp(text)
        if dt.tzinfo is None:
            dt = dt.tz_localize("UTC")
        else:
            dt = dt.tz_convert("UTC")
        return int(dt.timestamp())
    except Exception:
        return 0


def _marker(time: int, kind: str, is_close: bool, price: float, pnl: float = 0.0) -> dict:
    if kind == "buy":
        return {
            "time": time,
            "position": "belowBar",
            "color": "#059669",
            "shape": "arrowUp",
            "text": "BUY",
            "side": "buy",
            "is_close": False,
            "price": price,
        }
    if kind == "sell":
        return {
            "time": time,
            "position": "aboveBar",
            "color": "#dc2626",
            "shape": "arrowDown",
            "text": "SELL",
            "side": "sell",
            "is_close": False,
            "price": price,
        }
    return {
        "time": time,
        "position": "aboveBar",
        "color": "#2563eb",
        "shape": "circle",
        "text": "CLOSE",
        "side": "sell" if is_close else "buy",
        "is_close": True,
        "price": price,
        "realized_pnl": pnl,
    }


_ATR_REGIME_STOP_SPELLINGS = {
    "stop_loss_atr_mult_regime": ("stop_loss_atr_regime",),
    "trailing_stop_atr_mult_regime": (
        "trail_stop_atr_regime",
        "trailing_stop_atr_regime",
    ),
}


def _resolve_atr_regime_stop(cfg: dict, canon: str):
    """Fold the legacy spellings of one per-regime ATR stop field onto its v19
    canonical key, merging equivalent blocks and refusing differing ones the way
    renameV19AtrMultRegimeKeys does in scheduler/config_migration_v19.go."""
    resolved = None
    source = None
    for key in (canon,) + _ATR_REGIME_STOP_SPELLINGS[canon]:
        if key not in cfg:
            continue
        value = cfg[key]
        if source is None:
            resolved, source = value, key
            continue
        if value != resolved:
            raise ValueError(
                f"conflicting ATR-regime stop keys {source!r} and {key!r} both "
                f"normalize to {canon!r} with differing values"
            )
    return resolved


_PREVIEW_LEVERAGE_SOURCES = {
    "tuner_override": True,
    "strategy_config": True,
    "loader_default": False,
}


class ArmRefusal(Exception):
    def __init__(self, reason: str):
        super().__init__(reason)
        self.reason = reason


def _regime_side_preview(cfg: dict) -> dict:
    for key in ("regime_side", "allow_uncertified_regime_side"):
        if key in cfg and not isinstance(cfg[key], bool):
            raise ArmRefusal(f"{key} must be a JSON boolean")
    if not cfg.get("regime_side"):
        if cfg.get("allow_uncertified_regime_side"):
            raise ArmRefusal("allow_uncertified_regime_side requires regime_side: true")
        if cfg.get("regime_side_certification") is not None:
            raise ArmRefusal("regime_side_certification requires regime_side: true")
        return {}
    regime_cfg = dict(cfg.get("regime") or {})
    labels = None
    if regime_cfg.get("enabled"):
        from regime_label_columns import resolve_feature_windows
        try:
            labels = resolve_feature_windows(cfg, regime_cfg)["vocabularies"]["directional"]
        except ValueError as exc:
            raise ArmRefusal(f"regime_side cannot be previewed: {exc}") from exc
    sc = dict(cfg)
    if not str((sc.get("open_strategy") or {}).get("name") or "").strip():
        sc["open_strategy"] = {"name": str(cfg.get("strategy") or "")}
    errs = regime_side_config_errors(sc, regime_cfg, directional_labels=labels)
    if errs:
        raise ArmRefusal("regime_side cannot be previewed: " + "; ".join(errs))
    direction = str(cfg.get("direction") or "").strip().lower()
    if direction not in ("long", "short", "both"):
        raise ArmRefusal(
            "regime_side preview needs the effective base direction (long, short or both) "
            f"in the payload; got {cfg.get('direction')!r}")
    try:
        cert = normalize_regime_side_certification(cfg.get("regime_side_certification"))
    except ValueError as exc:
        raise ArmRefusal(f"regime_side cannot be previewed: {exc}") from exc
    return {
        "regime_side": True,
        "allow_uncertified_regime_side": bool(cfg.get("allow_uncertified_regime_side")),
        "regime_side_certification": cfg.get("regime_side_certification"),
        "direction": direction,
        "htf_filter": bool(cfg.get("htf_filter")),
        "context": cert["context"],
    }


def _preview_stop_kwargs(cfg: dict, prepared_windows=None) -> dict:
    resolved = {k: cfg.get(k) for k in STOP_FIELD_KEYS + STOP_GEOMETRY_INPUT_KEYS}
    resolved["stop_loss_atr_mult_regime"] = _resolve_atr_regime_stop(
        cfg, "stop_loss_atr_mult_regime")
    resolved["trailing_stop_atr_mult_regime"] = _resolve_atr_regime_stop(
        cfg, "trailing_stop_atr_mult_regime")
    if not any(v is not None for v in resolved.values()):
        return {}
    if cfg.get("stop_units") != "live_percent":
        raise ValueError(
            "preview payload carries stop fields without stop_units='live_percent'; "
            "refusing to guess whether they are live percent or engine fractions")
    source = str(cfg.get("leverage_source") or "")
    if source not in _PREVIEW_LEVERAGE_SOURCES:
        raise ValueError(f"preview payload leverage_source must be one of "
                         f"{sorted(_PREVIEW_LEVERAGE_SOURCES)}, got {source!r}")
    leverage = resolved.get("leverage")
    if leverage is None:
        lev = {"status": "missing", "source": source, "value": None}
    elif not isinstance(leverage, (int, float)) or isinstance(leverage, bool) or leverage <= 0:
        lev = {"status": "invalid", "source": source, "value": None}
    else:
        lev = {"status": "verified" if _PREVIEW_LEVERAGE_SOURCES[source] else "unverified",
               "source": source, "value": float(leverage)}
    if prepared_windows is None:
        regime_cfg = dict(cfg.get("regime") or {})
        if regime_cfg.get("enabled") and regime_cfg.get("windows"):
            from regime_label_columns import (prepared_window_keys,
                                              resolve_feature_windows)
            prepared_windows = prepared_window_keys(
                resolve_feature_windows(cfg, regime_cfg))
    window_evidence = _atr_window_evidence(
        cfg, dict(cfg.get("regime") or {}), prepared_windows)
    kwargs, context = live_stop_engine_inputs(
        resolved, raw_fields=stop_raw_fields(resolved), source=STOP_UNITS_PREVIEW,
        leverage=lev, extra_evidence={"atr_regime_window": window_evidence})
    kwargs["capability_context"] = context
    kwargs["stop_platform"] = str(cfg.get("platform") or "").strip().lower()
    return kwargs


def _simulate_one(cfg: dict, candles: List[dict]) -> List[dict]:
    return _simulate_arm(cfg, candles)[0]


def _simulate_arm(cfg: dict, candles: List[dict]) -> tuple:
    strategy_type = str(cfg.get("type") or "spot")
    if strategy_type == "options":
        raise ValueError("options strategies are not supported by the tuner preview yet")

    platform = str(cfg.get("platform") or "binanceus")
    symbol = str(cfg.get("symbol") or "")
    timeframe = str(cfg.get("timeframe") or "")
    open_ref = dict(cfg.get("open_strategy") or {})
    open_name = str(open_ref.get("name") or cfg.get("strategy") or "").strip()
    if not open_name:
        raise ValueError("missing open strategy name")

    reg = load_registry(registry_for_strategy_type(strategy_type))
    if open_name not in reg.STRATEGY_REGISTRY:
        raise ValueError(f"unknown strategy {open_name!r}")

    df = _candles_to_df(candles)
    if df.empty or len(df) < 3:
        return [], None

    params = dict(open_ref.get("params") or {})
    defaults = dict(reg.STRATEGY_REGISTRY[open_name].get("default_params") or {})
    merged_params = {**defaults, **params}

    side_kwargs = _regime_side_preview(cfg)
    df_signals = reg.apply_strategy(open_name, df, merged_params)
    single_close = cfg.get("close_strategy")
    if isinstance(single_close, dict) and single_close.get("name"):
        close_refs = [dict(single_close)]
    else:
        legacy = cfg.get("close_strategies") or []
        if len(legacy) > 1:
            raise ValueError(
                f"{len(legacy)} close_strategies supplied; the array model was "
                "collapsed to a single close_strategy (#842) — keep one "
                "profit-taking close and move risk backstops to strategy-level "
                "stop fields"
            )
        close_refs = [dict(r) for r in legacy]
    if close_refs:
        df_signals = ensure_atr_indicator(
            df_signals, method=str(cfg.get("atr_method") or "simple")
        )

    if cfg.get("htf_filter") and side_kwargs:
        df_signals = df_signals.copy()
        df_signals["htf_trend"] = _htf_trend_series(
            symbol, timeframe, df_signals.index,
            top_up_budget_s=SIMULATOR_HTF_TOP_UP_BUDGET_S).values
    elif cfg.get("htf_filter"):
        df_signals = _apply_htf_filter_to_df(df_signals, symbol, timeframe,
                                             top_up_budget_s=SIMULATOR_HTF_TOP_UP_BUDGET_S)

    regime_cfg = dict(cfg.get("regime") or {})
    regime_enabled = bool(regime_cfg.get("enabled"))
    allowed = list(cfg.get("allowed_regimes") or [])
    gate_on_failure = _resolve_gate_on_failure(cfg, regime_cfg)
    from regime_label_columns import (attach_regime_label_columns,
                                      feature_label_kwargs,
                                      prepared_window_keys,
                                      resolve_feature_windows)
    label_plan = resolve_feature_windows(cfg, regime_cfg)
    label_columns = None
    feature_labels = {}
    prepared = None
    if regime_enabled:
        df_signals, label_columns = attach_regime_label_columns(df_signals, label_plan)
        feature_labels = feature_label_kwargs(label_plan)
        prepared = prepared_window_keys(label_plan)
    bt_kwargs = dict(
        initial_capital=float(cfg.get("initial_capital") or 1000),
        platform=_fee_platform(platform, strategy_type),
        open_strategy={"name": open_name, "params": merged_params},
        close_strategies=close_refs,
        regime_enabled=regime_enabled,
        regime_period=int(regime_cfg.get("period") or 14),
        regime_adx_threshold=float(regime_cfg.get("adx_threshold") or 20),
        regime_windows_spec=_resolve_regime_windows_spec(regime_cfg),
        allowed_regimes=allowed,
        regime_gate_on_failure=gate_on_failure,
        strategy_type=strategy_type,
        regime_label_columns=label_columns,
    )
    policy = cfg.get("regime_directional_policy")
    if regime_enabled and policy:
        bt_kwargs["regime_directional_policy"] = policy
        bt_kwargs["regime_directional_certified_states"] = dict(
            cfg.get("regime_directional_certified_states") or {})
    if side_kwargs:
        bt_kwargs.update({k: side_kwargs[k] for k in (
            "regime_side", "allow_uncertified_regime_side", "regime_side_certification",
            "direction", "htf_filter")})
    bt_kwargs.update(feature_labels)
    bt_kwargs.update(_preview_stop_kwargs(cfg, prepared))
    if platform == "okx" and strategy_type == "perps":
        from backtester import build_stop_capability_context
        context = build_stop_capability_context(
            platform=platform, strategy_type=strategy_type, close_refs=close_refs,
            fields=bt_kwargs, capability_context=bt_kwargs.get("capability_context"))
        owner = context.resolved_stop_owner
        if owner is not None and owner["parameters"].get("geometry") == "okx":
            raise ArmRefusal("OKX exchange stops require a single backtest with recorded OKX marks. "
                             "Use run_backtest.py --mode single --okx-stop-inputs PATH.")
    sizing = cfg.get("perps_sizing")
    if sizing is not None:
        if not isinstance(sizing, dict):
            raise ValueError("perps_sizing must be an object")
        evidence = str(sizing.get("pool_evidence") or "")
        if evidence == "invalid":
            raise ValueError("pool configuration refused: "
                             + str(sizing.get("pool_evidence_reason") or "invalid shared-wallet pool"))
        if sizing.get("budget_source") == "shared_wallet_pool" and evidence != "verified":
            raise ValueError(
                "pool_cap_unverified: strategy simulation has no per-entry available "
                "wallet margin, so it will not size from strategy cash")
        from backtester import normalize_perps_sizing
        lev = bt_kwargs.get("leverage")
        if isinstance(lev, bool) or not isinstance(lev, (int, float)) or lev <= 0:
            lev = None
        bt_kwargs["perps_sizing"] = normalize_perps_sizing(sizing, lev)
    try:
        bt = Backtester(**bt_kwargs)
    except ValueError as exc:
        if policy and "regime_directional_policy" in str(exc):
            raise ArmRefusal(f"regime_directional_policy cannot be previewed: {exc}") from exc
        if side_kwargs and "regime_side" in str(exc):
            raise ArmRefusal(f"regime_side cannot be previewed: {exc}") from exc
        raise
    plan_tf = str(label_plan.get("timeframe") or "").strip().lower()
    chart_tf = str(timeframe or "").strip().lower()
    if regime_enabled and plan_tf and plan_tf != chart_tf and (
            any(label_plan["named"].values()) or bt.reads_regime_labels):
        raise ArmRefusal(
            f"regime.timeframe {plan_tf!r} differs from chart timeframe "
            f"{timeframe!r}; the preview does not fetch regime-timeframe candles")
    try:
        results = bt.run(
            df_signals,
            strategy_name=open_name,
            symbol=symbol,
            timeframe=timeframe,
            params=merged_params,
            save=False,
        )
    except ValueError as exc:
        if bt.regime_directional_policy is not None and "regime_directional_policy" in str(exc):
            raise ArmRefusal(f"regime_directional_policy cannot be previewed: {exc}") from exc
        raise
    markers: List[dict] = []
    for trade in results.get("trades") or []:
        markers.extend(_trade_to_markers(trade))
    markers.sort(key=lambda m: (m.get("time") or 0, m.get("text") or ""))
    return markers, (results.get("regime_side") if side_kwargs else None)


def _resolve_preview_regime_spans(cfg: dict) -> dict:
    from regime import regime_config_has_spans, resolve_regime_spans_for_candles
    regime_cfg = cfg.get("regime")
    if not isinstance(regime_cfg, dict) or not regime_config_has_spans(regime_cfg):
        return cfg
    try:
        resolved = resolve_regime_spans_for_candles(regime_cfg, cfg.get("timeframe"), label="regime")
    except ValueError as exc:
        raise ArmRefusal(str(exc)) from exc
    out = dict(cfg)
    out["regime"] = resolved
    return out


def _run_payload(payload: dict) -> dict:
    candles = list(payload.get("candles") or [])
    configs = list(payload.get("configs") or [])
    if not candles:
        return {"error": "no candles supplied", "markers": {}}
    if not configs:
        return {"error": "no configs supplied", "markers": {}}

    out: Dict[str, List[dict]] = {}
    refusals: Dict[str, str] = {}
    regime_side: Dict[str, dict] = {}
    for item in configs:
        label = str(item.get("label") or "default")
        cfg = dict(item.get("config") or item)
        try:
            cfg = _resolve_preview_regime_spans(cfg)
            out[label], summary = _simulate_arm(cfg, candles)
            if summary is not None:
                regime_side[label] = summary
        except ArmRefusal as exc:
            refusals[label] = exc.reason
        except CloseCapabilityError as exc:
            return {"error": f"{label}: {exc}", "markers": {},
                    "label": label, "close_capability": exc.to_dict()}
        except Exception as exc:
            return {"error": f"{label}: {exc}", "markers": out}
    result = {"markers": out}
    if refusals:
        result["refusals"] = refusals
    if regime_side:
        result["regime_side"] = regime_side
    return result


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--probe-only", action="store_true")
    args = parser.parse_args()

    if args.probe_only:
        print(json.dumps({"ok": True}))
        return

    raw = sys.stdin.read()
    if not raw.strip():
        print(json.dumps({"error": "empty stdin"}))
        sys.exit(1)
    try:
        payload = json.loads(raw)
    except json.JSONDecodeError as exc:
        print(json.dumps({"error": f"invalid json: {exc}"}))
        sys.exit(1)

    try:
        result = _run_payload(payload)
    except Exception as exc:
        print(json.dumps({"error": str(exc), "markers": {}}))
        sys.exit(1)

    if result.get("error"):
        print(json.dumps(result))
        sys.exit(1)
    print(json.dumps(result))


if __name__ == "__main__":
    main()
