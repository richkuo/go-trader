
import argparse
import inspect
import json
import os
import sys
from dataclasses import dataclass, field
from typing import Optional

import pandas as pd

sys.path.insert(0, os.path.join(os.path.dirname(__file__), '..', 'shared_tools'))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.abspath(os.path.join(os.path.dirname(__file__), '..')))

from atr import ensure_atr_indicator, latest_atr
from regime import prepare_check_regime
from registry_loader import load_registry, refuse_quote_capability
from strategy_engine import EngineUnavailable, MixedEngines, add_engine_arguments, engine_identity, select_engine
from strategy_composition import (
    apply_open_side,
    compose_signal,
    evaluate_open_close,
    finalize_decision,
    legacy_close_fraction_from_signal,
    open_action_from_signal,
    rewrite_deprecated_close_ref,
)
from close_registry_loader import evaluate as close_evaluate
from backtester import (
    Backtester,
    decode_close_validation,
    format_close_validation,
    validate_close_capabilities,
    _apply_direction_invert_value,
    _max_close_fraction_series,
    _normalize_open_action,
    _normalize_regime_directional_policy,
    _open_action_from_signal,
    _resolve_regime_directional_entry,
    _signal_from_open_action,
    fee_pct_for_platform,
    normalize_regime_side_certification,
    regime_side_decision,
    regime_side_request,
)

LIVE_MIN_CANDLES = 30
_ENGINE_SLIPPAGE_PCT = float(
    inspect.signature(Backtester.__init__).parameters["slippage_pct"].default
)
DEFAULT_WINDOW = 200


@dataclass
class ParityConfig:
    strategy_name: str
    params: dict = field(default_factory=dict)
    registry: str = "spot"
    platform: str = "binanceus"
    symbol: str = "BTC/USDT"
    timeframe: str = "1h"
    close_refs: Optional[list] = None
    regime_enabled: bool = False
    regime_period: int = 14
    regime_adx_threshold: float = 20.0
    direction: Optional[str] = None
    invert_signal: bool = False
    regime_directional_policy: Optional[dict] = None
    regime_directional_certified_states: Optional[dict] = None
    hurst_gate: Optional[dict] = None
    regime_windows_spec: Optional[dict] = None
    regime_label_plan: Optional[dict] = None
    allowed_regimes: Optional[list] = None
    regime_gate_on_failure: str = "open"
    regime_timeframe: Optional[str] = None
    batched: bool = False
    open_close_config: bool = False
    comparison_mode: Optional[str] = None
    strategy_type: str = "perps"
    stop_kwargs: dict = field(default_factory=dict)
    funding_mode: str = "charge"
    regime_side: bool = False
    allow_uncertified_regime_side: bool = False
    regime_side_certification: Optional[dict] = None
    htf_filter: bool = False

    def __post_init__(self):
        self.regime_directional_policy = _normalize_regime_directional_policy(
            self.regime_directional_policy,
        )
        self._regime_side_cert = None
        if self.regime_side:
            if not (self.regime_enabled and self.regime_label_plan):
                raise ValueError(
                    "regime_side parity needs the live config's regime label plan; the side "
                    "is read from the directional window, never the primary label")
            if self.htf_filter:
                raise ValueError(
                    "regime_side with htf_filter is refused: parity_diff does not model the "
                    "higher-timeframe filter on the mapped side")
            if self.invert_signal or self.regime_directional_policy is not None:
                raise ValueError(
                    "regime_side cannot be combined with invert_signal or "
                    "regime_directional_policy")
            if not _close_names(self.close_refs):
                raise ValueError(
                    "regime_side parity requires an explicit close strategy separate from the "
                    "open strategy")
            if self.direction not in ("long", "short", "both"):
                raise ValueError("regime_side parity needs an explicit base direction")
            self._regime_side_cert = normalize_regime_side_certification(
                self.regime_side_certification)
        elif self.allow_uncertified_regime_side or self.regime_side_certification is not None:
            raise ValueError("allow_uncertified_regime_side and regime_side_certification "
                             "require regime_side")
        regime_tf = str(self.regime_timeframe or "").strip().lower()
        chart_tf = str(self.timeframe or "").strip().lower()
        if self.regime_label_plan and regime_tf and regime_tf != chart_tf:
            raise ValueError(
                f"regime.timeframe {regime_tf!r} differs from chart timeframe "
                f"{self.timeframe!r}; refusing to label regime windows on "
                "candles live does not classify")


_DIRECTIONAL_STAMP_KEY = "directional_regime"


def _script_position_ctx(position_ctx: Optional[dict]) -> dict:
    return {k: v for k, v in (position_ctx or {}).items() if k != _DIRECTIONAL_STAMP_KEY}


def _plan_label_series(feature_frame: pd.DataFrame, plan: dict) -> dict:
    from regime_label_columns import column_name
    windows = plan["windows"]
    named = plan.get("named") or {}

    def col(field: str) -> pd.Series:
        return feature_frame[column_name(windows[field])]

    gate = col("gate")
    dcol = column_name(windows["directional"])
    ready = (feature_frame[dcol + "_ready"].astype(bool)
             & (feature_frame[dcol + "_need"] > 0)
             & (feature_frame[dcol + "_bars"] >= feature_frame[dcol + "_need"])
             & (feature_frame[dcol].fillna("").astype(str).str.strip() != ""))
    return {
        "gate": gate,
        "directional": col("directional"),
        "directional_ready": ready,
        "atr": col("atr"),
        "directional_stamp": col("directional"),
        "atr_stamp": col("atr"),
    }


def config_from_live_config(config_path: str, strategy_id: str,
                            platform: str = "",
                            comparison_mode: Optional[str] = None) -> ParityConfig:
    from run_backtest import (backtest_fee_platform, live_stop_kwargs,
                              load_strategy_config, platform_selection_warning)
    loaded = load_strategy_config(config_path, strategy_id,
                                  inject_user_defaults=True,
                                  comparison_mode=comparison_mode)
    config_platform = str(loaded.get("platform") or "")
    config_type = str(loaded.get("strategy_type") or "")
    if platform:
        warning = platform_selection_warning(config_platform, config_type, platform)
        if warning:
            print(warning, file=sys.stderr)
    else:
        platform = backtest_fee_platform(config_platform, config_type)
    with open(config_path) as fh:
        raw = json.load(fh)
    entry = next(
        (sc for sc in raw.get("strategies", []) or []
         if sc.get("id") == strategy_id),
        {},
    )
    args = entry.get("args") or []
    regime = raw.get("regime") or entry.get("regime") or {}
    open_ref = loaded["open_strategy"]
    stype = str(entry.get("type", "spot"))
    symbol = str(args[1]) if len(args) > 1 else "BTC/USDT"
    timeframe = str(args[2]) if len(args) > 2 else "1h"
    rdp = loaded.get("regime_directional_policy")
    rdp_cert_states = None
    if loaded.get("regime_side") and entry.get("htf_filter"):
        raise ValueError(
            f"strategy {strategy_id!r}: regime_side with htf_filter is refused; parity_diff "
            "does not model the higher-timeframe filter on the mapped side")
    cert_timeframe = str(loaded.get("regime_timeframe") or timeframe).strip().lower() or timeframe
    if rdp:
        from directional_certification import (
            load_certifications, certified_states,
            config_directional_classifier,
        )
        from directional_certification import directional_cert_identity
        certs = load_certifications()
        clf = config_directional_classifier(regime, entry)
        identity = directional_cert_identity(entry, regime) or {}
        rdp_cert_states = certified_states(certs, symbol, cert_timeframe, clf,
                                           window=identity.get("window") or "",
                                           require_window=bool(identity.get("require_window")))
    return ParityConfig(
        strategy_name=open_ref["name"],
        params=dict(open_ref.get("params") or {}),
        registry="futures" if stype in ("perps", "futures", "manual") else "spot",
        platform=platform,
        symbol=symbol,
        timeframe=timeframe,
        close_refs=loaded.get("close_strategies") or None,
        regime_enabled=bool(loaded.get("regime_enabled", regime.get("enabled"))),
        regime_period=int(loaded.get("regime_period", regime.get("period", 14)) or 14),
        regime_adx_threshold=float(
            loaded.get("regime_adx_threshold", regime.get("adx_threshold", 20.0)) or 20.0
        ),
        direction=loaded.get("direction"),
        invert_signal=bool(loaded.get("invert_signal")),
        regime_directional_policy=rdp,
        regime_directional_certified_states=rdp_cert_states,
        hurst_gate=loaded.get("hurst_gate"),
        regime_windows_spec=loaded.get("regime_windows_spec"),
        regime_label_plan=loaded.get("regime_label_windows"),
        allowed_regimes=loaded.get("allowed_regimes"),
        regime_gate_on_failure=loaded.get("regime_gate_on_failure") or "open",
        regime_timeframe=loaded.get("regime_timeframe"),
        open_close_config=bool(entry.get("open_strategy") or entry.get("close_strategy")),
        comparison_mode=comparison_mode,
        strategy_type=str(loaded.get("strategy_type") or "perps"),
        stop_kwargs=live_stop_kwargs(loaded),
        regime_side=bool(loaded.get("regime_side")),
        allow_uncertified_regime_side=bool(loaded.get("allow_uncertified_regime_side")),
        regime_side_certification=loaded.get("regime_side_certification"),
        htf_filter=bool(entry.get("htf_filter")) and bool(loaded.get("regime_side")),
    )


def _normalize_signal(value) -> int:
    try:
        f = float(value)
    except (TypeError, ValueError):
        return 0
    if pd.isna(f):
        return 0
    if f not in (-1.0, 0.0, 1.0):
        raise ValueError(
            f"signal must be in {{-1, 0, 1}} — got {value!r}. The engine "
            f"rejects this signal (Backtester.run) while the live check "
            f"script would coerce it; fix the strategy rather than relying "
            f"on either behavior."
        )
    return int(f)


def _close_names(close_refs: Optional[list]) -> list:
    return [str(r.get("name", "")).strip() for r in (close_refs or [])
            if r.get("name")]


def _effective_directional_pair(cfg: ParityConfig, current_regime: str,
                                position_ctx: Optional[dict]) -> tuple[str, bool]:
    direction = cfg.direction or ""
    invert = bool(cfg.invert_signal)
    ctx = position_ctx or {}
    stamp = ctx.get(_DIRECTIONAL_STAMP_KEY, ctx.get("regime", ""))
    entry = _resolve_regime_directional_entry(
        cfg.regime_directional_policy,
        current_regime,
        str(stamp or ""),
        float(ctx.get("current_quantity", 0.0) or 0.0),
    )
    if entry is not None:
        direction = str(entry["direction"])
        invert = bool(entry["invert_signal"])
    return direction, invert


def _surviving_raw_signal(signal: int, cfg: ParityConfig,
                          current_regime: str,
                          position_ctx: Optional[dict]) -> tuple[int, bool]:
    direction, invert = _effective_directional_pair(
        cfg, current_regime, position_ctx,
    )
    post = int(signal)
    if invert and post:
        post = -post
    d = (direction or "").strip().lower()
    if d == "long" and post < 0:
        return 0, invert
    if d == "short" and post > 0:
        return 0, invert
    return int(signal), invert


def _transform_entry_signal(signal: int, cfg: ParityConfig,
                            current_regime: str,
                            position_ctx: Optional[dict],
                            *,
                            uses_open_close: bool) -> int:
    direction, invert = _effective_directional_pair(
        cfg, current_regime, position_ctx,
    )
    return _apply_direction_invert_value(
        int(signal),
        uses_open_close=uses_open_close,
        direction=direction,
        invert_signal=invert,
    )


def _decision_time(index: pd.Index, i: int):
    if i + 1 < len(index):
        return index[i + 1]
    if i > 0:
        return index[i] + (index[i] - index[i - 1])
    return index[i]


def _regime_side_live_side(cfg: ParityConfig, label: str, ready: bool, flat: bool, when) -> str:
    side, _reason = regime_side_request(
        flat=flat, label=label, ready=ready, direction=cfg.direction,
        certification=cfg._regime_side_cert,
        allow_uncertified=cfg.allow_uncertified_regime_side, when=when)
    return side


def _close_params_by_name(close_refs: Optional[list]) -> dict:
    return {str(r["name"]).strip(): dict(r.get("params") or {})
            for r in (close_refs or []) if r.get("name")}


def _has_close_fraction_columns(result_df: pd.DataFrame) -> bool:
    return any(c == "close_fraction" or str(c).startswith("close_fraction:")
               for c in result_df.columns)


def _feature_labels_from_prepare(window: pd.DataFrame, cfg: ParityConfig) -> dict:
    plan = cfg.regime_label_plan or {}
    spec = plan.get("windows_spec") or cfg.regime_windows_spec
    named = plan.get("named") or {}
    windows = plan.get("windows") or {}
    atr_window = windows.get("atr", "") if named.get("atr") else ""
    limit = int(plan.get("limit") or 0)
    src = window.iloc[-limit:] if limit > 0 and len(window) > limit else window
    payload, _live, _strategy = prepare_check_regime(
        src,
        regime_enabled=True,
        period=cfg.regime_period,
        adx_threshold=cfg.regime_adx_threshold,
        windows_spec=spec,
        atr_window=atr_window,
    )
    from regime_label_columns import spec_window_key

    out = {}
    for field in ("gate", "directional", "atr"):
        key = windows.get(field, "")
        entry = payload.get(spec_window_key(spec, key), {}) if spec else payload
        if not isinstance(entry, dict): entry = {}
        out[field] = str(entry.get("regime") or "")
        for meta in ("ready", "bars", "need"):
            out[field + "_" + meta] = entry.get(meta, False if meta == "ready" else 0)
    return out


def _full_frame_decisions(result_df: pd.DataFrame) -> pd.DataFrame:
    out = pd.DataFrame(index=result_df.index)
    out["signal"] = result_df.get(
        "signal", pd.Series(0, index=result_df.index)
    ).map(_normalize_signal)
    if "open_action" in result_df.columns:
        out["open_action"] = result_df["open_action"].map(_normalize_open_action)
    else:
        out["open_action"] = out["signal"].map(_open_action_from_signal)
    if _has_close_fraction_columns(result_df):
        out["close_fraction"] = _max_close_fraction_series(result_df)
    else:
        out["close_fraction"] = 0.0
    return out


def _live_bar_decision(window: pd.DataFrame, cfg: ParityConfig, reg,
                       position_side: str = "",
                       position_ctx: Optional[dict] = None,
                       decision_time=None) -> dict:
    regime_src = window
    windows_spec = cfg.regime_windows_spec
    atr_window = ""
    if cfg.regime_label_plan:
        windows_spec = cfg.regime_label_plan.get("windows_spec") or windows_spec
        if cfg.regime_label_plan.get("named", {}).get("atr"):
            atr_window = cfg.regime_label_plan["windows"]["atr"]
        limit = int(cfg.regime_label_plan.get("limit") or 0)
        if limit > 0 and len(window) > limit:
            regime_src = window.iloc[-limit:]
    stdout_regime, live_regime, strategy_regime = prepare_check_regime(
        regime_src,
        regime_enabled=cfg.regime_enabled,
        period=cfg.regime_period,
        adx_threshold=cfg.regime_adx_threshold,
        windows_spec=windows_spec,
        atr_window=atr_window,
    )
    directional_regime = str(live_regime or "")
    directional_ready = bool(strategy_regime.get("ready")) if isinstance(strategy_regime, dict) else False
    if cfg.regime_label_plan and isinstance(stdout_regime, dict):
        from regime_label_columns import spec_window_key
        entry = stdout_regime.get(spec_window_key(
            windows_spec, cfg.regime_label_plan["windows"]["directional"])) or {}
        directional_regime = str((entry or {}).get("regime") or "") if isinstance(
            entry, dict) else str(entry or "")
        directional_ready = bool(entry.get("ready")) if isinstance(entry, dict) else False
    params = dict(cfg.params or {})
    params["regime"] = strategy_regime

    close_names = _close_names(cfg.close_refs)
    decision = {"regime": str(live_regime or ""), **{k: strategy_regime.get(k) for k in ("ready", "bars", "need")}}
    if close_names or cfg.open_close_config:
        market_ctx = {"mark_price": float(window["close"].iloc[-1])}
        atr_now = latest_atr(window)
        if atr_now > 0:
            market_ctx["atr"] = atr_now
        if live_regime:
            market_ctx["regime"] = live_regime
        _, invert = _effective_directional_pair(
            cfg, directional_regime, position_ctx,
        )
        evaluation = evaluate_open_close(
            reg.apply_strategy,
            reg.get_strategy,
            window,
            cfg.strategy_name,
            None,
            close_names,
            position_side,
            params,
            _script_position_ctx(position_ctx),
            close_evaluate=close_evaluate,
            market_ctx=market_ctx,
            close_params_by_name=_close_params_by_name(cfg.close_refs),
            invert_open_signal=invert,
        )
        if cfg.regime_side:
            open_side = _regime_side_live_side(
                cfg, directional_regime, directional_ready, not position_side, decision_time)
            decision["open_side"] = open_side
            open_signal = apply_open_side(int(evaluation.open_signal), open_side)
            invert = False
        else:
            open_signal, invert = _surviving_raw_signal(
                int(evaluation.open_signal),
                cfg,
                directional_regime,
                position_ctx,
            )
        final = finalize_decision(
            evaluation, position_side, open_signal, invert_open_signal=invert,
        )
        decision["signal"] = int(final["signal"])
        decision["open_action"] = str(final["open_action"])
        decision["close_fraction"] = float(final["close_fraction"])
        if _has_close_fraction_columns(evaluation.open_result_df):
            decision["close_fraction"] = max(
                decision["close_fraction"],
                float(_max_close_fraction_series(
                    evaluation.open_result_df).iloc[-1]),
            )
        return decision

    result_df = reg.apply_strategy(cfg.strategy_name, window, params)
    last = result_df.iloc[-1]
    decision["signal"] = _transform_entry_signal(
        _normalize_signal(last.get("signal", 0)),
        cfg,
        directional_regime,
        position_ctx,
        uses_open_close=False,
    )
    decision["open_action"] = open_action_from_signal(decision["signal"])
    if _has_close_fraction_columns(result_df):
        decision["close_fraction"] = float(
            _max_close_fraction_series(result_df).iloc[-1])
    else:
        decision["close_fraction"] = 0.0
    return decision


HL_CHECK_SCRIPT = os.path.abspath(os.path.join(
    os.path.dirname(__file__), "..", "shared_scripts", "check_hyperliquid.py"))

_HL_BATCH_MODULE = None


def _load_hl_batch_module():
    global _HL_BATCH_MODULE
    if _HL_BATCH_MODULE is None:
        import importlib.util
        spec = importlib.util.spec_from_file_location(
            "_parity_diff_check_hyperliquid", HL_CHECK_SCRIPT)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        _HL_BATCH_MODULE = mod
    return _HL_BATCH_MODULE


def _hl_batch_slot(mod, cfg: ParityConfig, slot_id: str, position_side: str,
                   position_ctx: Optional[dict], open_side: Optional[str] = None) -> dict:
    refs = {"open": {"name": cfg.strategy_name,
                     "params": dict(cfg.params or {})}}
    if open_side is not None:
        refs["open_side"] = open_side
    if cfg.close_refs:
        refs["closes"] = [
            {"name": ref["name"], "params": dict(ref.get("params") or {})}
            for ref in cfg.close_refs
        ]
    raw = {
        "id": slot_id,
        "strategy": cfg.strategy_name,
        "mode": "paper",
        "mode_args": ["--mode=paper"],
        "htf_filter": False,
        "strategy_refs": refs,
        "position_side": position_side,
        "position_ctx": _script_position_ctx(position_ctx) or None,
    }
    envelope = json.dumps({"v": mod.BATCH_PROTOCOL_VERSION, "slots": [raw]})
    return mod.parse_batch_slots(envelope)[0]


def _hl_shared_state(mod, window: pd.DataFrame, cfg: ParityConfig):
    return mod.build_shared_signal_state(
        cfg.symbol, cfg.timeframe,
        df=window.copy(),
        regime_enabled=cfg.regime_enabled,
        regime_period=cfg.regime_period,
        regime_adx_threshold=cfg.regime_adx_threshold,
        regime_windows_spec=cfg.regime_windows_spec,
    )


def _hl_decision_fields(result: dict) -> dict:
    signal = int(result.get("signal", 0))
    return {
        "signal": signal,
        "open_action": str(result.get("open_action", "")
                           or open_action_from_signal(signal)),
        "close_fraction": float(result.get("close_fraction", 0.0) or 0.0),
    }


def _batched_bar_decisions(window: pd.DataFrame, cfg: ParityConfig,
                           position_side: str = "",
                           position_ctx: Optional[dict] = None,
                           open_side: Optional[str] = None) -> tuple:
    mod = _load_hl_batch_module()
    solo_shared = _hl_shared_state(mod, window, cfg)
    solo = mod.evaluate_signal_slot(
        solo_shared,
        _hl_batch_slot(mod, cfg, "solo", position_side, position_ctx, open_side))

    batch_shared = _hl_shared_state(mod, window, cfg)
    deps = mod._signal_check_deps()
    batched = None
    for slot_id in ("peer", "batched"):
        out = mod.evaluate_signal_slot(
            batch_shared,
            _hl_batch_slot(mod, cfg, slot_id, position_side, position_ctx, open_side),
            deps=deps,
        )
        if slot_id == "batched":
            batched = out
    return _hl_decision_fields(solo), _hl_decision_fields(batched)


def _bt_close_evaluator_fraction(cfg: ParityConfig, i: int,
                                 df: pd.DataFrame, atr_full: pd.Series,
                                 regime_full: Optional[pd.Series],
                                 position_ctx: Optional[dict]) -> float:
    if not position_ctx:
        return 0.0
    position = {
        "side": str(position_ctx.get("side", "")),
        "avg_cost": float(position_ctx.get("avg_cost", 0.0) or 0.0),
        "current_quantity": float(
            position_ctx.get("current_quantity", 0.0) or 0.0),
        "initial_quantity": float(
            position_ctx.get("initial_quantity", 0.0) or 0.0),
        "entry_atr": float(position_ctx.get("entry_atr", 0.0) or 0.0),
        "regime": str(position_ctx.get("regime", "") or ""),
    }
    label = ""
    if regime_full is not None:
        raw_label = regime_full.iloc[i]
        label = "" if pd.isna(raw_label) else str(raw_label)
    market = {"mark_price": float(df["close"].iloc[i]), "regime": label}
    atr_val = float(atr_full.iloc[i]) if pd.notna(atr_full.iloc[i]) else 0.0
    if atr_val > 0:
        market["atr"] = atr_val
    params_by_name = _close_params_by_name(cfg.close_refs)
    best = 0.0
    for name in _close_names(cfg.close_refs):
        resolved, ref_params = rewrite_deprecated_close_ref(
            name, params_by_name.get(name))
        if ref_params is None and resolved == cfg.strategy_name:
            ref_params = dict(cfg.params or {})
        result = close_evaluate(resolved, position, market, ref_params)
        best = max(best, float(result.get("close_fraction", 0.0) or 0.0))
    return best


def _simulate_position_contexts(bt: pd.DataFrame, df: pd.DataFrame,
                                atr_full: pd.Series,
                                regime_full: Optional[pd.Series],
                                cfg: Optional[ParityConfig] = None,
                                *,
                                return_decisions: bool = False,
                                label_series: Optional[dict] = None) -> tuple:
    decisions = bt.copy()
    contexts = []
    registry_fractions = []
    side = ""
    avg_cost = 0.0
    qty = 0.0
    initial_qty = 0.0
    entry_atr = 0.0
    entry_regime = ""
    entry_directional_regime = ""
    directional_full = regime_full
    market_full = regime_full
    atr_stamp_full = regime_full
    directional_stamp_full = None
    directional_ready_full = None
    if label_series:
        directional_full = label_series["directional"]
        market_full = label_series["atr"]
        atr_stamp_full = label_series["atr_stamp"]
        directional_stamp_full = label_series["directional_stamp"]
        directional_ready_full = label_series.get("directional_ready")

    def _label(series: Optional[pd.Series], j: int) -> str:
        if series is None:
            return ""
        raw = series.iloc[j]
        return "" if pd.isna(raw) else str(raw)

    for i in range(len(df)):
        if i > 0:
            eff_signal = int(decisions["signal"].iloc[i - 1])
            eff_action = str(decisions["open_action"].iloc[i - 1])
            eff_close = max(float(decisions["close_fraction"].iloc[i - 1]),
                            registry_fractions[i - 1])
            mark = float(df["close"].iloc[i])

            if side and (eff_close > 0
                         or (side == "long" and eff_signal < 0)
                         or (side == "short" and eff_signal > 0)):
                frac = eff_close if eff_close > 0 else 1.0
                qty = max(qty - qty * min(frac, 1.0), 0.0)
                if qty <= 1e-12:
                    side = ""
                    avg_cost = qty = initial_qty = entry_atr = 0.0
                    entry_regime = ""
                    entry_directional_regime = ""
            elif not side and eff_action in ("long", "short"):
                side = eff_action
                fill_price = (float(df["open"].iloc[i])
                              if "open" in df.columns else mark)
                if side == "long":
                    avg_cost = fill_price * (1 + _ENGINE_SLIPPAGE_PCT)
                else:
                    avg_cost = fill_price * (1 - _ENGINE_SLIPPAGE_PCT)
                qty = initial_qty = 1.0
                atr_val = atr_full.iloc[i]
                entry_atr = float(atr_val) if pd.notna(atr_val) else 0.0
                if not (0.0 < entry_atr <= 0.5 * avg_cost):
                    entry_atr = 0.0
                if atr_stamp_full is not None:
                    entry_regime = _label(atr_stamp_full, i - 1)
                if directional_stamp_full is not None:
                    entry_directional_regime = _label(directional_stamp_full, i - 1)

        ctx = None
        if side:
            ctx = {
                "side": side,
                "avg_cost": avg_cost,
                "current_quantity": qty,
                "initial_quantity": initial_qty or qty,
            }
            if entry_atr > 0:
                ctx["entry_atr"] = entry_atr
            if entry_regime:
                ctx["regime"] = entry_regime
            if directional_stamp_full is not None:
                ctx[_DIRECTIONAL_STAMP_KEY] = entry_directional_regime
        if cfg is not None:
            label = _label(directional_full, i)
            open_as_close = (cfg.open_close_config
                             and not _close_names(cfg.close_refs))
            if cfg.regime_side:
                step = regime_side_decision(
                    _signal_from_open_action(bt["open_action"].iloc[i]),
                    flat=not side, label=label,
                    ready=bool(directional_ready_full.iloc[i]) if directional_ready_full is not None else False,
                    direction=cfg.direction, certification=cfg._regime_side_cert,
                    allow_uncertified=cfg.allow_uncertified_regime_side,
                    when=_decision_time(df.index, i))
                if "open_side" not in decisions.columns:
                    decisions["open_side"] = "none"
                decisions.iloc[i, decisions.columns.get_loc("open_side")] = step["requested_side"]
                transformed = step["mapped"]
            elif _close_names(cfg.close_refs) or cfg.open_close_config:
                raw_open = _signal_from_open_action(bt["open_action"].iloc[i])
                if open_as_close:
                    raw_open = int(bt["signal"].iloc[i])
                _, invert = _effective_directional_pair(cfg, label, ctx)
                inverted = -raw_open if invert and raw_open else raw_open
                if "inverted_open" not in decisions.columns:
                    decisions["inverted_open"] = 0
                decisions.iloc[i, decisions.columns.get_loc("inverted_open")] = inverted
                transformed = _transform_entry_signal(
                    raw_open,
                    cfg,
                    label,
                    ctx,
                    uses_open_close=True,
                )
            else:
                transformed = _transform_entry_signal(
                    int(bt["signal"].iloc[i]),
                    cfg,
                    label,
                    ctx,
                    uses_open_close=False,
                )
            decisions.iloc[i, decisions.columns.get_loc("signal")] = transformed
            decisions.iloc[i, decisions.columns.get_loc("open_action")] = (
                _open_action_from_signal(transformed)
            )
            if open_as_close:
                decisions.iloc[i, decisions.columns.get_loc("close_fraction")] = (
                    legacy_close_fraction_from_signal(inverted, side)
                )
        contexts.append(ctx)
        registry_fractions.append(
            _bt_close_evaluator_fraction(cfg, i, df, atr_full,
                                         market_full, ctx)
            if (cfg is not None and ctx is not None) else 0.0
        )
    if return_decisions:
        return contexts, registry_fractions, decisions
    return contexts, registry_fractions


def compute_parity_frame(
    df: pd.DataFrame,
    strategy_name: Optional[str] = None,
    params: Optional[dict] = None,
    registry: str = "spot",
    window: Optional[int] = DEFAULT_WINDOW,
    stride: int = 1,
    regime_enabled: bool = False,
    regime_period: int = 14,
    regime_adx_threshold: float = 20.0,
    close_refs: Optional[list] = None,
    cfg: Optional[ParityConfig] = None,
    comparison_mode: Optional[str] = None,
) -> pd.DataFrame:
    if cfg is None:
        if not strategy_name:
            raise ValueError("strategy_name or cfg is required")
        cfg = ParityConfig(
            strategy_name=strategy_name,
            params=dict(params or {}),
            registry=registry,
            close_refs=close_refs,
            regime_enabled=regime_enabled,
            regime_period=regime_period,
            regime_adx_threshold=regime_adx_threshold,
            comparison_mode=comparison_mode,
        )
    elif comparison_mode is not None and comparison_mode != cfg.comparison_mode:
        raise ValueError(
            f"comparison_mode {comparison_mode!r} conflicts with the ParityConfig "
            f"comparison_mode {cfg.comparison_mode!r}")
    if stride < 1:
        raise ValueError("stride must be >= 1")
    if window is not None and window < LIVE_MIN_CANDLES:
        raise ValueError(f"window must be >= {LIVE_MIN_CANDLES} (live minimum)")
    close_validation = validate_close_capabilities(
        close_refs=cfg.close_refs,
        comparison_mode=cfg.comparison_mode,
        platform=cfg.platform,
        consumer="decision_parity",
        phase="preflight",
    )
    reg = load_registry(cfg.registry)
    refuse_quote_capability(reg, cfg.strategy_name)
    full_result = reg.apply_strategy(
        cfg.strategy_name, df.copy(), dict(cfg.params or {}))
    bt = _full_frame_decisions(full_result)
    atr_full = ensure_atr_indicator(df.copy())["atr"]

    regime_full = None
    feature_frame = None
    label_series = None
    if cfg.regime_enabled and cfg.regime_label_plan:
        from regime_label_columns import attach_regime_label_columns
        feature_frame = df.copy()
        feature_frame, _label_cols = attach_regime_label_columns(
            feature_frame, cfg.regime_label_plan)
        label_series = _plan_label_series(feature_frame, cfg.regime_label_plan)
        regime_full = label_series["gate"]
    elif cfg.regime_enabled:
        from regime import compute_regime
        regime_frame = compute_regime(
            df, period=cfg.regime_period,
            adx_threshold=cfg.regime_adx_threshold,
        )
        regime_full = regime_frame["regime"]

    has_close_refs = bool(_close_names(cfg.close_refs))
    needs_decision_walk = (
        has_close_refs
        or bool(cfg.open_close_config)
        or bool(cfg.direction)
        or bool(cfg.invert_signal)
        or cfg.regime_directional_policy is not None
        or cfg.regime_side
    )
    if needs_decision_walk:
        contexts, registry_fracs, bt = _simulate_position_contexts(
            bt, df, atr_full, regime_full, cfg, return_decisions=True,
            label_series=label_series)
    else:
        contexts, registry_fracs = [None] * len(df), [0.0] * len(df)

    hurst_series = None
    hurst_states = None
    if cfg.hurst_gate and cfg.hurst_gate.get("enabled"):
        from hurst_gate import HurstGate, hurst_live_frame_bars, rolling_hurst

        frame_bars = hurst_live_frame_bars(
            cfg.regime_windows_spec, cfg.regime_period
        )
        hurst_series = rolling_hurst(df["close"], frame_bars).shift(1)
        runner = HurstGate(cfg.hurst_gate)
        hurst_states = []
        for j in range(len(df)):
            blocked, mult = runner.step(hurst_series.iloc[j], True)
            hurst_states.append((runner.state, bool(blocked), float(mult)))

    start = (window - 1) if window is not None else (LIVE_MIN_CANDLES - 1)
    rows = []
    for i in range(start, len(df), stride):
        lo = max(0, i + 1 - window) if window is not None else 0
        win = df.iloc[lo:i + 1].copy()
        ctx = contexts[i]
        side = str((ctx or {}).get("side", "") or "")
        live = _live_bar_decision(win, cfg, reg,
                                  position_side=side, position_ctx=ctx,
                                  decision_time=_decision_time(df.index, i))

        bt_close = float(bt["close_fraction"].iloc[i])
        bt_signal = int(bt["signal"].iloc[i])
        if has_close_refs:
            bt_close = max(bt_close, registry_fracs[i])
            bt_signal = compose_signal(
                str(bt["open_action"].iloc[i]), bt_close, side)
        elif cfg.open_close_config:
            inverted = int(bt["inverted_open"].iloc[i]) if "inverted_open" in bt.columns else bt_signal
            bt_close = legacy_close_fraction_from_signal(inverted, side)
            bt_signal = compose_signal(
                str(bt["open_action"].iloc[i]), bt_close, side)

        row = {
            "ts": df.index[i],
            "bt_signal": bt_signal,
            "live_signal": int(live["signal"]),
            "bt_open_action": str(bt["open_action"].iloc[i]),
            "live_open_action": str(live["open_action"]),
            "bt_close_fraction": bt_close,
            "live_close_fraction": float(live["close_fraction"]),
        }
        match = (
            row["bt_signal"] == row["live_signal"]
            and row["bt_open_action"] == row["live_open_action"]
            and abs(row["bt_close_fraction"] - row["live_close_fraction"]) < 1e-9
        )
        if cfg.regime_side:
            row["bt_open_side"] = str(bt["open_side"].iloc[i])
            row["live_open_side"] = str(live.get("open_side", ""))
            match = match and row["bt_open_side"] == row["live_open_side"]
        if cfg.regime_enabled and cfg.regime_label_plan and i > 0:
            from regime_label_columns import column_name
            plan = cfg.regime_label_plan
            limit = int(plan.get("limit") or 0)
            prior = df.iloc[max(0, i - limit):i]
            live_features = _feature_labels_from_prepare(prior, cfg)
            row["bt_regime"] = str(regime_full.iloc[i - 1])
            row["live_regime"] = live_features["gate"]
            match = match and row["bt_regime"] == row["live_regime"]
            for field in ("gate", "directional", "atr"):
                col = column_name(plan["windows"][field])
                bt_label = str(feature_frame[col].iloc[i - 1])
                row[f"bt_{field}_regime"] = bt_label
                row[f"live_{field}_regime"] = live_features[field]
                match = match and bt_label == live_features[field]
                for meta in ("ready", "bars", "need"):
                    bt_value = feature_frame[col + "_" + meta].iloc[i - 1]
                    live_value = live_features[field + "_" + meta]
                    row[f"bt_{field}_{meta}"] = bt_value
                    row[f"live_{field}_{meta}"] = live_value
                    match = match and bt_value == live_value
        elif cfg.regime_enabled:
            row["bt_regime"] = str(regime_full.iloc[i])
            row["live_regime"] = str(live["regime"])
            match = match and row["bt_regime"] == row["live_regime"]
            for meta in ("ready", "bars", "need"):
                bt_value = regime_frame["regime_" + meta].iloc[i]
                if meta == "bars" and window is not None:
                    bt_value = min(int(bt_value), window)
                row["bt_" + meta] = bt_value
                row["live_" + meta] = live.get(meta)
                match = match and bt_value == live.get(meta)
        if cfg.batched:
            side_kw = {"open_side": live.get("open_side")} if cfg.regime_side else {}
            solo_dec, batch_dec = _batched_bar_decisions(
                win, cfg, position_side=side, position_ctx=ctx, **side_kw)
            row["solo_signal"] = solo_dec["signal"]
            row["batch_signal"] = batch_dec["signal"]
            row["solo_open_action"] = solo_dec["open_action"]
            row["batch_open_action"] = batch_dec["open_action"]
            row["solo_close_fraction"] = solo_dec["close_fraction"]
            row["batch_close_fraction"] = batch_dec["close_fraction"]
            match = (
                match
                and row["solo_signal"] == row["batch_signal"]
                and row["solo_open_action"] == row["batch_open_action"]
                and abs(row["solo_close_fraction"] - row["batch_close_fraction"]) < 1e-9
            )
        if hurst_states is not None:
            h = hurst_series.iloc[i]
            state, blocked, mult = hurst_states[i]
            row["bt_hurst"] = None if pd.isna(h) else float(h)
            row["bt_hurst_state"] = state or "unknown"
            row["bt_hurst_holds"] = blocked
            row["bt_hurst_size_mult"] = mult
        if i > 0:
            row["backtest_effective_signal"] = int(bt["signal"].iloc[i - 1])
            row["backtest_effective_open_action"] = str(
                bt["open_action"].iloc[i - 1])
            row["backtest_effective_close_fraction"] = float(
                bt["close_fraction"].iloc[i - 1])
            if cfg.regime_enabled:
                row["backtest_effective_regime"] = str(
                    regime_full.iloc[i - 1])
        row["match"] = match
        rows.append(row)
    out = pd.DataFrame(rows)
    out.attrs["close_validation"] = close_validation.to_dict()
    return out


def extract_fills(df: pd.DataFrame, cfg: ParityConfig) -> list:
    return extract_fills_report(df, cfg)["fills"]


def extract_fills_report(df: pd.DataFrame, cfg: ParityConfig) -> dict:
    reg = load_registry(cfg.registry)
    refuse_quote_capability(reg, cfg.strategy_name)
    funded = df
    hl_perps = (str(cfg.platform or "").strip().lower() == "hyperliquid"
                and str(cfg.strategy_type or "").strip().lower() == "perps")
    indicator = cfg.strategy_name in ("funding_skew", "delta_neutral_funding")
    if hl_perps or indicator:
        from run_backtest import _attach_funding_if_needed
        funded = _attach_funding_if_needed(
            df.copy(), cfg.strategy_name, cfg.symbol, None,
            platform=cfg.platform, strategy_type=cfg.strategy_type,
            mode=cfg.funding_mode, timeframe=cfg.timeframe,
        )
    work = reg.apply_strategy(
        cfg.strategy_name, funded.copy(), dict(cfg.params or {}))
    from funding_fetcher import rejoin_funding_columns
    work = rejoin_funding_columns(work, funded)
    if cfg.close_refs:
        work = ensure_atr_indicator(work)
    label_columns = None
    feature_labels = {}
    if cfg.regime_enabled and cfg.regime_label_plan:
        from regime_label_columns import (attach_regime_label_columns,
                                          feature_label_kwargs)
        work, label_columns = attach_regime_label_columns(work, cfg.regime_label_plan)
        feature_labels = feature_label_kwargs(cfg.regime_label_plan)
    bt = Backtester(
        initial_capital=1000.0,
        platform=cfg.platform,
        open_strategy={"name": cfg.strategy_name,
                       "params": dict(cfg.params or {})},
        close_strategies=cfg.close_refs,
        regime_enabled=cfg.regime_enabled,
        regime_period=cfg.regime_period,
        regime_adx_threshold=cfg.regime_adx_threshold,
        regime_windows_spec=cfg.regime_windows_spec,
        allowed_regimes=cfg.allowed_regimes,
        regime_gate_on_failure=cfg.regime_gate_on_failure,
        regime_label_columns=label_columns,
        hurst_gate=cfg.hurst_gate,
        direction=cfg.direction,
        invert_signal=cfg.invert_signal,
        regime_directional_policy=cfg.regime_directional_policy,
        regime_directional_certified_states=cfg.regime_directional_certified_states,
        comparison_mode=cfg.comparison_mode,
        strategy_type=cfg.strategy_type,
        regime_side=cfg.regime_side,
        allow_uncertified_regime_side=cfg.allow_uncertified_regime_side,
        regime_side_certification=cfg.regime_side_certification if cfg.regime_side else None,
        **feature_labels,
        **cfg.stop_kwargs,
    )
    metrics = bt.run(
        work,
        strategy_name=cfg.strategy_name,
        symbol=cfg.symbol,
        timeframe=cfg.timeframe,
        params=dict(cfg.params or {}),
        save=False,
    )
    fee_pct = fee_pct_for_platform(cfg.platform)
    fills = []
    for trade in metrics.get("trades", []) or []:
        shares = abs(float(trade.get("shares", 0) or 0))
        entry_px = float(trade.get("entry_price", 0) or 0)
        fills.append({
            "event": "entry",
            "bar": str(trade.get("entry_date", "")),
            "side": trade.get("side", "long"),
            "fill_px": entry_px,
            "fee": round(entry_px * shares * fee_pct, 6),
        })
        if trade.get("exit_date"):
            exit_px = float(trade.get("exit_price", 0) or 0)
            fills.append({
                "event": "exit",
                "bar": str(trade.get("exit_date", "")),
                "side": trade.get("side", "long"),
                "fill_px": exit_px,
                "fee": round(exit_px * shares * fee_pct, 6),
                "pnl": float(trade.get("pnl", 0) or 0),
            })
    report = {"fills": fills, "strategy_engine": engine_identity(), "close_validation": metrics.get("close_validation")}
    if metrics.get("funding") is not None:
        report["funding"] = metrics["funding"]
    return report


def summarize(frame: pd.DataFrame) -> dict:
    validation = frame.attrs.get("close_validation")
    decoded = decode_close_validation(validation)
    close_complete = decoded["decode_status"] == "ok" and not decoded["incomplete_parity"]
    close_parity = (decoded["parity_status"] if decoded["decode_status"] == "ok"
                    else "unknown")
    if frame.empty:
        return {"bars_compared": 0, "mismatches": 0, "decision_agreement": True,
                "close_parity": close_parity, "close_validation": validation,
                "clean": close_complete}
    mismatched = frame[~frame["match"]]
    summary = {
        "bars_compared": int(len(frame)),
        "mismatches": int(len(mismatched)),
        "decision_agreement": bool(mismatched.empty),
        "close_parity": close_parity,
        "close_validation": validation,
        "clean": bool(mismatched.empty) and close_complete,
    }
    if not mismatched.empty:
        summary["first_mismatch"] = str(mismatched.iloc[0]["ts"])
        summary["last_mismatch"] = str(mismatched.iloc[-1]["ts"])
    if "batch_signal" in frame.columns:
        batch_diff = frame[
            (frame["solo_signal"] != frame["batch_signal"])
            | (frame["solo_open_action"] != frame["batch_open_action"])
            | ((frame["solo_close_fraction"] - frame["batch_close_fraction"]).abs() >= 1e-9)
        ]
        summary["batch_mismatches"] = int(len(batch_diff))
        summary["batch_clean"] = bool(batch_diff.empty)
        if not batch_diff.empty:
            summary["first_batch_mismatch"] = str(batch_diff.iloc[0]["ts"])
    return summary


def _parse_close_refs(raw_list: list) -> list:
    refs = []
    for item in raw_list:
        if ":" in item:
            name, params_json = item.split(":", 1)
            refs.append({"name": name.strip(),
                         "params": json.loads(params_json)})
        else:
            refs.append({"name": item.strip(), "params": {}})
    return refs


def main(argv: Optional[list] = None) -> int:
    parser = argparse.ArgumentParser(
        description="Per-bar backtest-vs-live decision diff (#906 D7.4)"
    )
    add_engine_arguments(parser)
    parser.add_argument("--strategy", default=None,
                        help="Open strategy name (ad-hoc mode)")
    parser.add_argument("--symbol", default="BTC/USDT")
    parser.add_argument("--timeframe", default="1h")
    parser.add_argument("--since", default=None,
                        help="Start date YYYY-MM-DD (bounds the replay)")
    parser.add_argument("--params", default=None,
                        help="JSON dict of strategy param overrides")
    parser.add_argument("--registry", choices=["spot", "futures"],
                        default="spot")
    parser.add_argument("--platform", default=None,
                        choices=["binanceus", "hyperliquid", "robinhood",
                                 "luno", "okx", "okx-perps"],
                        help="Platform for --config runs and --fills. "
                             "Ad-hoc default binanceus. --config default: "
                             "the strategy's "
                             "platform and type (okx perps -> okx-perps); "
                             "options, futures, non-Hyperliquid manual and "
                             "unknown platforms refuse automatic selection "
                             "(exit 2). An explicit value is a research proxy "
                             "that also selects funding and Hyperliquid tier "
                             "behavior and warns when it differs from the "
                             "automatic key or automatic selection refuses")
    parser.add_argument("--close", action="append", default=[],
                        help="Close ref: name or name:{json params} "
                             "(repeatable; single ref since #842)")
    parser.add_argument("--config", default=None,
                        help="Live go-trader config JSON (v13+); replaces "
                             "--strategy/--params/--close with the exact "
                             "live refs")
    parser.add_argument("--strategy-id", default=None,
                        help="Strategy id inside --config")
    parser.add_argument("--window", type=int, default=DEFAULT_WINDOW,
                        help=f"Trailing candle window for the live path "
                             f"(default {DEFAULT_WINDOW}, matching the check "
                             f"scripts' --ohlcv-limit); 0 = expanding window")
    parser.add_argument("--stride", type=int, default=1,
                        help="Compare every Nth bar (speeds up long ranges)")
    parser.add_argument("--regime", action="store_true",
                        help="Also diff the regime label per bar")
    parser.add_argument("--regime-period", type=int, default=14)
    parser.add_argument("--regime-adx-threshold", type=float, default=20.0)
    parser.add_argument("--batched", action="store_true",
                        help="#1442: also evaluate each bar through the "
                             "Hyperliquid batched signal evaluator (as one "
                             "slot of a multi-slot batch) and diff it against "
                             "the same evaluator run alone. Off by default; "
                             "the frame and exit code are unchanged without it.")
    parser.add_argument("--fills", action="store_true",
                        help="Also run the full Backtester and report "
                             "simulated entry/exit fills")
    parser.add_argument("--csv", default=None,
                        help="Write the full per-bar frame to this CSV path")
    parser.add_argument("--jsonl", default=None,
                        help="Write per-bar rows (and fills with --fills) "
                             "as JSON lines to this path")
    parser.add_argument("--max-print", type=int, default=20,
                        help="Max mismatching rows printed to stdout")
    parser.add_argument("--funding", choices=["charge", "partial", "off"],
                        default="charge")
    parser.add_argument("--comparison-mode", dest="comparison_mode", default=None,
                        metavar="MODE",
                        help="#1683 close comparison mode. Omitted = strict: refuses "
                             "closes whose live inputs no platform supplies "
                             "(time_stop, zscore_target) and HL-live-only closes. "
                             "'approximate' compares them for research only: "
                             "zero mismatches then report decision agreement with "
                             "INCOMPLETE close parity (exit 3), never CLEAN.")
    args = parser.parse_args(argv)
    try:
        cfg_doc = None
        if args.config and os.path.isfile(args.config):
            with open(args.config) as fh:
                cfg_doc = json.load(fh)
        select_engine(args, args.config, cfg_doc, args.strategy_id)
    except (EngineUnavailable, MixedEngines, ValueError) as exc:
        print(f"strategy engine: {exc}", file=sys.stderr)
        return 2

    if args.config:
        if not args.strategy_id:
            print("--strategy-id is required with --config", file=sys.stderr)
            return 2
        try:
            cfg = config_from_live_config(args.config, args.strategy_id,
                                          platform=args.platform or "",
                                          comparison_mode=args.comparison_mode)
        except (ValueError, OSError, json.JSONDecodeError) as e:
            print(f"--config: {e}", file=sys.stderr)
            return 2
        cfg.regime_enabled = cfg.regime_enabled or args.regime
        cfg.batched = args.batched
        cfg.funding_mode = args.funding
        symbol, timeframe = cfg.symbol, cfg.timeframe
    else:
        if not args.strategy:
            print("--strategy is required (or use --config + --strategy-id)",
                  file=sys.stderr)
            return 2
        params = None
        if args.params:
            try:
                params = json.loads(args.params)
            except json.JSONDecodeError as e:
                print(f"--params is not valid JSON: {e}", file=sys.stderr)
                return 2
            if not isinstance(params, dict):
                print("--params must be a JSON object", file=sys.stderr)
                return 2
        try:
            close_refs = _parse_close_refs(args.close) or None
        except json.JSONDecodeError as e:
            print(f"--close params are not valid JSON: {e}", file=sys.stderr)
            return 2
        cfg = ParityConfig(
            strategy_name=args.strategy,
            params=dict(params or {}),
            registry=args.registry,
            platform=args.platform or "binanceus",
            symbol=args.symbol,
            timeframe=args.timeframe,
            close_refs=close_refs,
            regime_enabled=args.regime,
            regime_period=args.regime_period,
            regime_adx_threshold=args.regime_adx_threshold,
            batched=args.batched,
            comparison_mode=args.comparison_mode,
            funding_mode=args.funding,
        )
        symbol, timeframe = args.symbol, args.timeframe
        try:
            validate_close_capabilities(close_refs=cfg.close_refs,
                                        comparison_mode=cfg.comparison_mode,
                                        platform=cfg.platform,
                                        consumer="decision_parity",
                                        phase="preflight")
        except ValueError as e:
            print(f"parity: {e}", file=sys.stderr)
            return 2

    from data_fetcher import load_cached_data
    df = load_cached_data(symbol, timeframe, start_date=args.since)
    if df is None or df.empty:
        print(f"No cached data for {symbol} {timeframe} — run a "
              f"backtest first to populate the cache.", file=sys.stderr)
        return 2

    window = args.window if args.window and args.window > 0 else None
    try:
        frame = compute_parity_frame(df, cfg=cfg, window=window,
                                     stride=args.stride)
    except ValueError as e:
        print(f"parity: {e}", file=sys.stderr)
        return 2
    result = summarize(frame)
    if result["bars_compared"] == 0:
        print(f"No bars compared: {len(df)} candles loaded but the trailing "
              f"window needs {window or LIVE_MIN_CANDLES} (after --since/"
              f"--stride). A zero-bar comparison is a data error, not a pass.",
              file=sys.stderr)
        return 2
    fills = extract_fills(df, cfg) if args.fills else []

    if args.csv:
        frame.to_csv(args.csv, index=False)
        print(f"Per-bar frame written to {args.csv}")
    if args.jsonl:
        with open(args.jsonl, "w") as fh:
            for rec in frame.to_dict(orient="records"):
                rec["ts"] = str(rec["ts"])
                fh.write(json.dumps(rec, sort_keys=True, default=str) + "\n")
            for fill in fills:
                fh.write(json.dumps({"fill": fill}, sort_keys=True) + "\n")
            fh.write(json.dumps({"close_validation": result["close_validation"],
                                 "close_parity": result["close_parity"]},
                                sort_keys=True) + "\n")
        print(f"JSONL written to {args.jsonl}")

    print(f"\nParity diff: {cfg.strategy_name} on {symbol} {timeframe} "
          f"(window={'expanding' if window is None else window}, "
          f"stride={args.stride})")
    print(f"  Bars compared: {result['bars_compared']}")
    print(f"  Mismatches:    {result['mismatches']}")
    if "batch_mismatches" in result:
        print(f"  Batch diffs:   {result['batch_mismatches']} "
              f"(batched slot vs solo evaluation, #1442)")
    if args.fills:
        print(f"  Fills:         {len(fills)}")
    print(f"  {format_close_validation(result['close_validation'])}")
    if result["clean"]:
        print("  CLEAN — backtest and live paths agree on every compared bar.")
        return 0
    if result["decision_agreement"]:
        print("  DECISIONS AGREE on every compared bar, but close parity is "
              f"{result['close_parity'].upper()}: the comparison ran in approximate "
              "mode or without close validation, so it is not parity proof.")
        return 3

    print(f"  First mismatch: {result['first_mismatch']}")
    print(f"  Last mismatch:  {result['last_mismatch']}")
    mismatched = frame[~frame["match"]]
    with pd.option_context("display.max_columns", None, "display.width", 240):
        print(mismatched.head(args.max_print).to_string(index=False))
    if len(mismatched) > args.max_print:
        print(f"  … {len(mismatched) - args.max_print} more "
              f"(use --csv for the full frame)")
    return 1


if __name__ == "__main__":
    sys.exit(main())
