
import sys
import os
import json
import importlib
import itertools
from typing import Dict, List, Optional, Any, Tuple
from datetime import timedelta

import numpy as np
import pandas as pd

from registry_loader import load_registry, refuse_quote_capability
from backtester import (STOP_OWNERS_NEEDING_ATR, Backtester, CloseCapabilityError,
                        _close_fraction_columns, aggregate_close_validations,
                        charge_funding_rejected)
from atr import ensure_atr_indicator

_SHARED_TOOLS = os.path.join(os.path.dirname(__file__), "..", "shared_tools")
if _SHARED_TOOLS not in sys.path:
    sys.path.insert(0, _SHARED_TOOLS)
from funding_fetcher import rejoin_funding_columns
from closed_bar import FIXED_INTERVAL_PARAM, bind_fixed_interval_params


_EXPECTED_FOLD_ERRORS = (KeyError, ValueError, TypeError, IndexError, ZeroDivisionError)


def generate_param_grid(param_ranges: Dict[str, list]) -> List[dict]:
    keys = list(param_ranges.keys())
    values = list(param_ranges.values())
    combos = list(itertools.product(*values))
    return [dict(zip(keys, combo)) for combo in combos]


def warmup_exit_long_entry(warmup_with_signal: pd.DataFrame,
                             slippage_pct: float) -> Optional[dict]:
    if len(warmup_with_signal) == 0 or "signal" not in warmup_with_signal.columns:
        return None

    shifted = warmup_with_signal.copy()
    shifted["signal"] = shifted["signal"].shift(1).fillna(0)
    has_open = "open" in shifted.columns

    in_position = False
    entry_price = None
    entry_date = None
    high_water = 0.0
    for idx, row in shifted.iterrows():
        fill_price = row["open"] if has_open else row["close"]
        sig = row["signal"]
        if sig == 1 and not in_position:
            entry_price = fill_price * (1 + slippage_pct)
            entry_date = idx
            in_position = True
            high_water = float(row["close"])
        elif sig == -1 and in_position:
            in_position = False
            entry_price = None
            entry_date = None
            high_water = 0.0
        elif in_position:
            high_water = max(high_water, float(row["close"]))

    if in_position and entry_price is not None:
        seed = {"entry_price": entry_price, "entry_date": entry_date,
                "high_water": high_water}
        if "atr" in shifted.columns:
            try:
                atr_val = float(shifted["atr"].loc[entry_date])
            except (KeyError, TypeError, ValueError):
                atr_val = 0.0
            if atr_val > 0 and atr_val <= 0.5 * entry_price:
                seed["entry_atr"] = atr_val
        return seed
    return None


def scored_engine_can_open_short(engine: Backtester, scored: pd.DataFrame) -> bool:
    if getattr(engine, "regime_side", False):
        return engine.direction != "long"
    policy = engine.regime_directional_policy
    if policy and any(entry.get("direction") in ("short", "both") for entry in policy.values()):
        return True
    has_actions = "open_action" in scored.columns
    if not (has_actions or _close_fraction_columns(scored) or engine.close_strategies):
        return engine.direction == "short"
    if has_actions and policy is None:
        return True
    return engine.direction != "long"


def warmup_handoff_prefix(engine: Backtester, prefix: pd.DataFrame,
                          scored: pd.DataFrame) -> Optional[pd.DataFrame]:
    if len(prefix) == 0:
        return None
    if scored_engine_can_open_short(engine, scored):
        return None
    return prefix


def _candidate_tie_key(params: dict, stack: dict) -> Tuple[str, str]:
    spec = {k: stack.get(k) for k in
            ("close_strategies", "stop_loss_atr_mult", "trailing_stop_atr_mult")}
    return (json.dumps(params, sort_keys=True, default=str),
            json.dumps(spec, sort_keys=True, default=str))


def max_indicator_lookback(param_ranges: Dict[str, list]) -> int:
    max_lb = 0
    for key, values in param_ranges.items():
        if key == FIXED_INTERVAL_PARAM:
            continue
        for v in values:
            if isinstance(v, int) and v > max_lb:
                max_lb = v
    return max_lb


ATR_CLOSE_WARMUP = 14

_OPEN_STRATEGIES = os.path.join(os.path.dirname(__file__), "..", "shared_strategies", "open")

UNSEEDED_ENTRY_ONLY_STRATEGIES = frozenset({"calendar_conditioned_entry", "elder_force_pullback"})

RECURSION_HISTORY_STRATEGIES = frozenset({"trix_momentum", "true_strength_index"})


def strategy_warmup_bars(strategy_name: str, param_grid: List[dict], param_ranges: Dict[str, list]) -> int:
    if strategy_name == "calendar_conditioned_entry":
        if _OPEN_STRATEGIES not in sys.path:
            sys.path.insert(0, _OPEN_STRATEGIES)
        from calendar_conditioned_entry import required_history_bars
        return max(required_history_bars(p) for p in param_grid)
    if strategy_name == "elder_force_pullback":
        if _OPEN_STRATEGIES not in sys.path:
            sys.path.insert(0, _OPEN_STRATEGIES)
        from elder_force_pullback import DEFAULT_PARAMS, required_history_bars
        history = max(
            required_history_bars(merged["trend_period"], merged["slope_span"], merged["recursion_length"])
            for merged in ({**DEFAULT_PARAMS, **p} for p in param_grid)
        )
        return max(history, max_indicator_lookback(param_ranges))
    if strategy_name == "klinger_divergence":
        if _OPEN_STRATEGIES not in sys.path:
            sys.path.insert(0, _OPEN_STRATEGIES)
        from klinger_divergence import support_bars
        defaults = load_registry("futures").STRATEGY_REGISTRY[strategy_name]["default_params"]
        history = max(
            support_bars(merged["replay_bars"], merged["left_span"], merged["max_separation"],
                         merged["right_span"], merged["setup_expiry"])
            for merged in ({**defaults, **p} for p in param_grid)
        )
        return max(history, max_indicator_lookback(param_ranges))
    if strategy_name == "sweep_absorption_ifvg":
        if _OPEN_STRATEGIES not in sys.path:
            sys.path.insert(0, _OPEN_STRATEGIES)
        from sweep_absorption_ifvg import support_for_params
        return max(support_for_params(p)["decision_bars"] for p in param_grid)
    if strategy_name == "volume_spike_breakout":
        if _OPEN_STRATEGIES not in sys.path:
            sys.path.insert(0, _OPEN_STRATEGIES)
        from volume_spike_breakout import DEFAULT_PARAMS, required_history_bars
        history = max(
            required_history_bars(merged["lookback"], merged["vol_period"])
            for merged in ({**DEFAULT_PARAMS, **p} for p in param_grid)
        )
        return max(history, max_indicator_lookback(param_ranges))
    if strategy_name == "inversion_fvg":
        if _OPEN_STRATEGIES not in sys.path:
            sys.path.insert(0, _OPEN_STRATEGIES)
        from inversion_fvg import DEFAULT_PARAMS, required_history_bars
        history = max(
            required_history_bars(merged["max_gap_age"], merged["retest_window"])
            for merged in ({**DEFAULT_PARAMS, **p} for p in param_grid)
        )
        return max(history, max_indicator_lookback(param_ranges))
    lookback = max_indicator_lookback(param_ranges)
    if strategy_name in RECURSION_HISTORY_STRATEGIES:
        if _OPEN_STRATEGIES not in sys.path:
            sys.path.insert(0, _OPEN_STRATEGIES)
        module = importlib.import_module(strategy_name)
        default = module.DEFAULT_PARAMS["recursion_length"]
        return max([lookback] + [module.required_history_bars(p.get("recursion_length", default))
                                 for p in param_grid])
    return lookback

HORIZON_BOUND_TIME_STOP_PARAMS = {"calendar_conditioned_entry": "holding_bars"}


def strategy_horizon(strategy_name: str, params: dict, default_params: dict):
    key = HORIZON_BOUND_TIME_STOP_PARAMS.get(strategy_name)
    if key is None:
        return None
    return int(params.get(key, default_params.get(key)))


def bind_time_stop_horizons(strategy_name: str, stacks: List[dict], param_grid: List[dict],
                            default_params: dict) -> List[tuple]:
    if strategy_name not in HORIZON_BOUND_TIME_STOP_PARAMS:
        return [(stack, None) for stack in stacks]
    horizons = sorted({strategy_horizon(strategy_name, p, default_params) for p in param_grid})
    out = []
    seen = set()
    for stack in stacks:
        refs = stack.get("close_strategies") or []
        if not any(ref.get("name") == "time_stop" for ref in refs):
            out.append((stack, None))
            continue
        for horizon in horizons:
            bound = dict(stack)
            bound["close_strategies"] = [
                {**ref, "params": {**(ref.get("params") or {}), "max_bars": horizon}}
                if ref.get("name") == "time_stop" else ref
                for ref in refs
            ]
            key = json.dumps({k: bound.get(k) for k in ("close_strategies", "stop_loss_atr_mult",
                                                         "trailing_stop_atr_mult")},
                             sort_keys=True, default=str)
            if key in seen:
                continue
            seen.add(key)
            bound["label"] = close_stack_label(bound)
            out.append((bound, horizon))
    return out


_CLOSE_STACK_SPEC_KEYS = {"close", "stop_loss_atr_mult", "trailing_stop_atr_mult"}


def _fmt_num(v) -> str:
    return f"{v:g}"


def close_stack_label(stack: dict) -> str:
    parts = []
    for ref in stack.get("close_strategies") or []:
        params = ref.get("params") or {}
        tiers = params.get("tp_tiers")
        if tiers:
            ladder = ",".join(
                f"{_fmt_num(t.get('atr_multiple', t.get('profit_pct', '?')))}x"
                f":{_fmt_num(t.get('close_fraction', '?'))}"
                for t in tiers
            )
            extra = {k: v for k, v in params.items() if k != "tp_tiers"}
        else:
            ladder = ""
            extra = dict(params)
        suffix = "".join(f" {k}={v}" for k, v in sorted(extra.items()))
        parts.append(f"{ref['name']}[{ladder}]{suffix}" if ladder
                     else f"{ref['name']}{suffix}")
    if stack.get("stop_loss_atr_mult"):
        parts.append(f"sl_atr={_fmt_num(stack['stop_loss_atr_mult'])}")
    if stack.get("trailing_stop_atr_mult"):
        parts.append(f"trail_atr={_fmt_num(stack['trailing_stop_atr_mult'])}")
    return " ".join(parts) if parts else "baseline"


def generate_close_stack_grid(specs: List[dict]) -> List[dict]:
    stacks: List[dict] = []
    seen = set()
    for i, spec in enumerate(specs):
        if not isinstance(spec, dict):
            raise ValueError(f"close-stack spec {i} must be a dict, got {type(spec).__name__}")
        unknown = set(spec) - _CLOSE_STACK_SPEC_KEYS
        if unknown:
            raise ValueError(
                f"close-stack spec {i} has unknown keys {sorted(unknown)}; "
                f"allowed: {sorted(_CLOSE_STACK_SPEC_KEYS)}")
        close = spec.get("close")
        if close is not None and (not isinstance(close, dict) or not close.get("name")):
            raise ValueError(f"close-stack spec {i}: 'close' needs a 'name'")
        param_ranges = dict((close or {}).get("params") or {})
        for k, v in param_ranges.items():
            if not isinstance(v, list) or not v:
                raise ValueError(
                    f"close-stack spec {i}: close param {k!r} must be a "
                    f"non-empty list of candidate values")
            if k == "tp_tiers" and not all(isinstance(c, list) for c in v):
                raise ValueError(
                    f"close-stack spec {i}: tp_tiers candidates must each be "
                    f"a non-empty list of tier dicts (a whole ladder is ONE "
                    f"candidate value — wrap a single ladder as [ladder])")
        close_combos = generate_param_grid(param_ranges) if close else [None]
        sl_values = spec.get("stop_loss_atr_mult", [None])
        trail_values = spec.get("trailing_stop_atr_mult", [None])
        for close_params, sl, trail in itertools.product(close_combos, sl_values, trail_values):
            if sl and trail:
                raise ValueError(
                    f"close-stack spec {i} produces a combo with both "
                    f"stop_loss_atr_mult={sl} and trailing_stop_atr_mult={trail}; "
                    f"the stop owners are mutually exclusive — split into "
                    f"separate specs")
            stack = {
                "close_strategies": (
                    [{"name": close["name"], "params": close_params}]
                    if close else []
                ),
                "stop_loss_atr_mult": sl,
                "trailing_stop_atr_mult": trail,
            }
            key = json.dumps(stack, sort_keys=True, default=str)
            if key in seen:
                continue
            seen.add(key)
            stack["label"] = close_stack_label(stack)
            stacks.append(stack)
    if not stacks:
        raise ValueError("close-stack specs expanded to an empty grid")
    return stacks


def _result_metric(result: dict, metric: str) -> float:
    if metric == "dd_adjusted_return":
        if result.get("liquidated"):
            return -100.0
        ret = float(result.get("total_return_pct", 0) or 0)
        dd = float(result.get("max_drawdown_pct", 0) or 0)
        return ret / abs(dd) if dd else 0.0
    v = result.get(metric, 0)
    return v if isinstance(v, (int, float)) else -np.inf


_TP_LADDER_DEFAULT = [
    {"atr_multiple": 1.5, "close_fraction": 0.4},
    {"atr_multiple": 3.0, "close_fraction": 0.8},
    {"atr_multiple": 5.0, "close_fraction": 1.0},
]
_TP_LADDER_TIGHT = [
    {"atr_multiple": 1.0, "close_fraction": 0.5},
    {"atr_multiple": 2.0, "close_fraction": 0.8},
    {"atr_multiple": 3.0, "close_fraction": 1.0},
]
_TP_LADDER_RUNNER = [
    {"atr_multiple": 2.0, "close_fraction": 0.33},
    {"atr_multiple": 4.0, "close_fraction": 0.66},
    {"atr_multiple": 6.0, "close_fraction": 1.0},
]

DEFAULT_CLOSE_STACK_SPECS = [
    {"close": None},
    {"close": None, "stop_loss_atr_mult": [1.5, 2.0, 3.0]},
    {"close": None, "trailing_stop_atr_mult": [2.0, 2.5, 3.0]},
    {"close": {"name": "tiered_tp_atr",
               "params": {"tp_tiers": [_TP_LADDER_DEFAULT, _TP_LADDER_TIGHT,
                                       _TP_LADDER_RUNNER]}},
     "stop_loss_atr_mult": [None, 1.5, 2.0, 3.0]},
    {"close": {"name": "tiered_tp_atr",
               "params": {"tp_tiers": [_TP_LADDER_DEFAULT, _TP_LADDER_TIGHT,
                                       _TP_LADDER_RUNNER]}},
     "trailing_stop_atr_mult": [2.0, 3.0]},
]


def walk_forward_optimize(
    df: pd.DataFrame,
    strategy_name: str,
    param_ranges: Dict[str, list],
    n_splits: int = 5,
    train_pct: float = 0.7,
    optimize_metric: str = "sharpe_ratio",
    initial_capital: float = 1000.0,
    symbol: str = "BTC/USDT",
    timeframe: str = "1d",
    registry: str = "spot",
    platform: str = "binanceus",
    verbose: bool = True,
    regime_enabled: bool = False,
    regime_period: int = 14,
    regime_adx_threshold: float = 20.0,
    allowed_regimes: Optional[List[str]] = None,
    stop_loss_atr_mult: Optional[float] = None,
    trailing_stop_atr_mult: Optional[float] = None,
    close_strategies: Optional[List[dict]] = None,
    close_stack_grid: Optional[List[dict]] = None,
    direction: Optional[str] = None,
    comparison_mode: Optional[str] = None,
    stop_kwargs: Optional[dict] = None,
    regime_windows_spec: Optional[dict] = None,
    regime_gate_on_failure: str = "open",
    regime_label_plan: Optional[dict] = None,
    stack_contexts: Optional[List[dict]] = None,
    flat_start: bool = False,
    terminal_funding_accrual: Optional[float] = None,
) -> dict:
    from book_inputs import refuse_book_input_strategy
    refuse_book_input_strategy(strategy_name, "walk-forward optimization")
    total_len = len(df)
    window_size = total_len // n_splits
    if window_size < 50:
        raise ValueError(f"Not enough data: {total_len} rows / {n_splits} splits = {window_size} rows per window. Need >= 50.")

    if close_stack_grid and (close_strategies or stop_loss_atr_mult
                             or trailing_stop_atr_mult or stop_kwargs):
        raise ValueError(
            "close_stack_grid is mutually exclusive with the fixed "
            "close_strategies / stop_loss_atr_mult / trailing_stop_atr_mult / "
            "stop_kwargs inputs — the grid owns the close stack")
    if stack_contexts is not None:
        if not close_stack_grid or len(stack_contexts) != len(close_stack_grid):
            raise ValueError(
                "stack_contexts needs a close_stack_grid with one validated stop context per stack")
        for i, (stack, ctx) in enumerate(zip(close_stack_grid, stack_contexts)):
            if not isinstance(ctx, dict):
                raise ValueError(f"stack_contexts[{i}] must be a dict of engine stop inputs")
            for ref in stack.get("close_strategies") or []:
                if ref.get("name") == "time_stop":
                    raise ValueError("stack_contexts does not take a time_stop stack")
            for key in ("stop_loss_atr_mult", "trailing_stop_atr_mult"):
                if ctx.get(key) != stack.get(key):
                    raise ValueError(
                        f"stack_contexts[{i}].{key}={ctx.get(key)!r} disagrees with the "
                        f"stack's {key}={stack.get(key)!r}")
    extra_stop_kwargs = {}
    for key, value in (stop_kwargs or {}).items():
        if key in ("stop_loss_atr_mult", "trailing_stop_atr_mult"):
            expected = stop_loss_atr_mult if key == "stop_loss_atr_mult" \
                else trailing_stop_atr_mult
            if value != expected:
                raise ValueError(
                    f"stop_kwargs.{key}={value!r} disagrees with {key}={expected!r}")
            continue
        extra_stop_kwargs[key] = value
    if close_stack_grid and direction is None:
        direction = "long"
    label_columns = None
    feature_labels = {}
    if regime_label_plan:
        from regime_label_columns import (engine_label_columns,
                                          feature_label_kwargs,
                                          require_label_frame)
        require_label_frame(df, regime_label_plan)
        label_columns = engine_label_columns(regime_label_plan)
        feature_labels = feature_label_kwargs(regime_label_plan)
        if regime_windows_spec is None:
            regime_windows_spec = regime_label_plan.get("windows_spec")
    normalized_direction = str(direction).strip().lower() if direction else None
    if normalized_direction == "short":
        raise ValueError(
            "direction='short' is not supported by walk-forward optimization "
            "yet — the warmup seeder (the engine prefix handoff) passes no "
            "prefix to an engine that can open a short, so every fold would "
            "start flat and drop a short the prefix still holds. "
            "Measure the short leg with run_backtest.py --mode single "
            "--direction short or eval_windows.py --direction short."
        )

    from lead_lag_history import refuse_leader_input_strategy
    from volume_profile_replay import refuse_volume_profile_strategy
    refuse_leader_input_strategy(strategy_name, "walk-forward optimization")
    refuse_volume_profile_strategy(strategy_name, "walk-forward optimization")
    reg = load_registry(registry)
    refuse_quote_capability(reg, strategy_name)
    apply_strategy = reg.apply_strategy

    default_params = reg.STRATEGY_REGISTRY[strategy_name]["default_params"] \
        if strategy_name in reg.STRATEGY_REGISTRY else {}
    param_grid = [bind_fixed_interval_params(default_params, p, timeframe)
                  for p in generate_param_grid(param_ranges)]
    warmup = strategy_warmup_bars(strategy_name, param_grid, param_ranges)
    seed_warmup = strategy_name not in UNSEEDED_ENTRY_ONLY_STRATEGIES

    if close_stack_grid:
        stacks = close_stack_grid
    else:
        fixed = {
            "close_strategies": list(close_strategies or []),
            "stop_loss_atr_mult": stop_loss_atr_mult,
            "trailing_stop_atr_mult": trailing_stop_atr_mult,
        }
        fixed["label"] = close_stack_label(fixed)
        stacks = [fixed]
    bound_stacks = bind_time_stop_horizons(strategy_name, stacks, param_grid, default_params)
    stacks = [stack for stack, _ in bound_stacks]
    stack_horizons = [horizon for _, horizon in bound_stacks]
    if normalized_direction == "both" and any(
        not stack.get("close_strategies") for stack in stacks
    ):
        raise ValueError(
            "direction='both' requires a close evaluator on every close "
            "stack — a no-close (baseline) stack runs the plain single-leg "
            "path, which cannot open one side and close the other")
    def _stack_stop_kwargs(i: int) -> dict:
        if stack_contexts is None:
            return extra_stop_kwargs
        return {k: v for k, v in stack_contexts[i].items()
                if k not in ("stop_loss_atr_mult", "trailing_stop_atr_mult")}

    stack_bts = [
        (stack, Backtester(
            initial_capital=initial_capital, platform=platform,
            regime_enabled=regime_enabled, regime_period=regime_period,
            regime_adx_threshold=regime_adx_threshold,
            allowed_regimes=allowed_regimes,
            regime_windows_spec=regime_windows_spec,
            regime_gate_on_failure=regime_gate_on_failure,
            regime_label_columns=label_columns,
            stop_loss_atr_mult=stack.get("stop_loss_atr_mult"),
            trailing_stop_atr_mult=stack.get("trailing_stop_atr_mult"),
            close_strategies=stack.get("close_strategies"),
            direction=direction,
            comparison_mode=comparison_mode,
            **feature_labels,
            **_stack_stop_kwargs(i),
        ))
        for i, stack in enumerate(stacks)
    ]

    def _terminal_accrual(next_idx: int):
        if not flat_start:
            return None
        if next_idx < total_len:
            if "funding_accrual" not in df.columns:
                return None
            value = df["funding_accrual"].iloc[next_idx]
            return float(value) if value == value else 0.0
        return terminal_funding_accrual
    stack_validations = [
        {"label": stack["label"], "close_validation": stack_bt._close_validation.to_dict()}
        for stack, stack_bt in stack_bts
    ]
    grid_validation = aggregate_close_validations(
        v["close_validation"] for v in stack_validations)

    needs_atr = any(stack.get("close_strategies") for stack, _ in stack_bts)
    uses_exits = needs_atr or any(
        stack.get("stop_loss_atr_mult") or stack.get("trailing_stop_atr_mult")
        for stack, _ in stack_bts
    ) or any(stack_bt.stop_owner in STOP_OWNERS_NEEDING_ATR for _, stack_bt in stack_bts)
    if uses_exits:
        warmup = max(warmup, ATR_CLOSE_WARMUP)

    if verbose:
        print(f"\nWalk-Forward Optimization: {strategy_name}")
        print(f"  Data: {len(df)} candles | Splits: {n_splits} | Train: {train_pct:.0%}")
        print(f"  Parameter combinations: {len(param_grid)}")
        if len(stack_bts) > 1 or close_stack_grid:
            joint = sum(1 for p in param_grid for h in stack_horizons
                        if h is None or strategy_horizon(strategy_name, p, default_params) == h)
            print(f"  Close stacks: {len(stack_bts)} "
                  f"(joint grid: {joint} combos)")
        print(f"  Warmup bars per fold: {warmup}")
        print(f"  Optimizing: {optimize_metric}")

    window_results = []
    funding_skipped_candidates = 0
    funding_skipped_folds = 0

    for fold in range(n_splits):
        start_idx = fold * window_size
        end_idx = min(start_idx + window_size, total_len) if fold < n_splits - 1 else total_len
        window_df = df.iloc[start_idx:end_idx]

        train_size = int(len(window_df) * train_pct)
        train_df = window_df.iloc[:train_size]
        test_df = window_df.iloc[train_size:]

        if len(train_df) < 30 or len(test_df) < 10:
            continue

        train_boundary = start_idx + train_size
        train_start_ext = max(0, start_idx - warmup)
        test_start_ext = max(0, train_boundary - warmup)
        train_ext_df = df.iloc[train_start_ext:train_boundary]
        test_ext_df = df.iloc[test_start_ext:end_idx]
        train_trim = start_idx - train_start_ext
        test_trim = train_boundary - test_start_ext

        if verbose:
            print(f"\n  Fold {fold+1}/{n_splits}: "
                  f"Train {train_df.index[0].strftime('%Y-%m-%d')}→{train_df.index[-1].strftime('%Y-%m-%d')} "
                  f"| Test {test_df.index[0].strftime('%Y-%m-%d')}→{test_df.index[-1].strftime('%Y-%m-%d')}")

        train_boundary_idx = max(train_trim - 1, 0)

        best_metric = -np.inf
        best_key = None
        best_params = None
        best_stack = None
        best_bt = None
        fold_funding_rejects = 0
        for params in param_grid:
            try:
                signals_ext = apply_strategy(strategy_name, train_ext_df, params)
                if regime_label_plan:
                    from regime_label_columns import overlay_regime_columns
                    signals_ext = overlay_regime_columns(train_ext_df, signals_ext)
                if uses_exits:
                    signals_ext = ensure_atr_indicator(signals_ext)
            except CloseCapabilityError:
                raise
            except _EXPECTED_FOLD_ERRORS as e:
                if verbose:
                    print(f"    [skip] fold {fold+1} {strategy_name} {params}: {type(e).__name__}: {e}")
                continue
            signals_ext = rejoin_funding_columns(signals_ext, train_ext_df)
            if flat_start:
                signals_df = signals_ext.iloc[train_trim:]
                train_prefix = signals_ext.iloc[:0]
            else:
                signals_df = signals_ext.iloc[train_boundary_idx:]
                train_prefix = signals_ext.iloc[:train_boundary_idx] if seed_warmup \
                    else signals_ext.iloc[:0]
            horizon = strategy_horizon(strategy_name, params, default_params)
            for (stack, stack_bt), stack_horizon in zip(stack_bts, stack_horizons):
                if stack_horizon is not None and stack_horizon != horizon:
                    continue
                try:
                    train_prefix_run = warmup_handoff_prefix(stack_bt, train_prefix, signals_df)
                    if flat_start:
                        result = stack_bt.run(signals_df, strategy_name=strategy_name,
                                              symbol=symbol, timeframe=timeframe,
                                              params=params, save=False,
                                              indicator_frame=signals_ext,
                                              terminal_funding_accrual=_terminal_accrual(train_boundary))
                    else:
                        result = stack_bt.run(signals_df, strategy_name=strategy_name,
                                              symbol=symbol, timeframe=timeframe,
                                              params=params, save=False,
                                              warmup_prefix=train_prefix_run)
                    if charge_funding_rejected(result):
                        funding_skipped_candidates += 1
                        fold_funding_rejects += 1
                        continue
                    metric_val = _result_metric(result, optimize_metric)
                    candidate_key = _candidate_tie_key(params, stack)
                    if metric_val > best_metric or (
                            metric_val == best_metric and best_key is not None
                            and candidate_key < best_key):
                        best_metric = metric_val
                        best_key = candidate_key
                        best_params = params
                        best_stack = stack
                        best_bt = stack_bt
                except CloseCapabilityError:
                    raise
                except _EXPECTED_FOLD_ERRORS as e:
                    if verbose:
                        print(f"    [skip] fold {fold+1} {strategy_name} {params} "
                              f"[{stack['label']}]: {type(e).__name__}: {e}")
                    continue

        if best_params is None:
            if fold_funding_rejects > 0:
                funding_skipped_folds += 1
            continue

        test_boundary_idx = max(test_trim - 1, 0)
        try:
            test_signals_ext = apply_strategy(strategy_name, test_ext_df, best_params)
            if regime_label_plan:
                from regime_label_columns import overlay_regime_columns
                test_signals_ext = overlay_regime_columns(test_ext_df, test_signals_ext)
            if uses_exits:
                test_signals_ext = ensure_atr_indicator(test_signals_ext)
            test_signals_ext = rejoin_funding_columns(test_signals_ext, test_ext_df)
            if flat_start:
                test_signals = test_signals_ext.iloc[test_trim:]
                test_result = best_bt.run(test_signals, strategy_name=strategy_name,
                                          symbol=symbol, timeframe=timeframe,
                                          params=best_params, save=False,
                                          indicator_frame=test_signals_ext,
                                          terminal_funding_accrual=_terminal_accrual(end_idx))
            else:
                test_signals = test_signals_ext.iloc[test_boundary_idx:]
                test_prefix = test_signals_ext.iloc[:test_boundary_idx] if seed_warmup \
                    else test_signals_ext.iloc[:0]
                test_prefix_run = warmup_handoff_prefix(best_bt, test_prefix, test_signals)
                test_result = best_bt.run(test_signals, strategy_name=strategy_name,
                                          symbol=symbol, timeframe=timeframe,
                                          params=best_params, save=False,
                                          warmup_prefix=test_prefix_run)
            if charge_funding_rejected(test_result):
                funding_skipped_folds += 1
                continue
        except CloseCapabilityError:
            raise
        except _EXPECTED_FOLD_ERRORS as e:
            if verbose:
                print(f"    [skip] fold {fold+1} validation {strategy_name}: {type(e).__name__}: {e}")
            continue

        window_results.append({
            "fold": fold + 1,
            "best_params": best_params,
            "best_close_stack": best_stack["label"],
            "best_close_stack_spec": {
                k: best_stack.get(k) for k in
                ("close_strategies", "stop_loss_atr_mult", "trailing_stop_atr_mult")
            },
            "best_close_stack_validation": best_bt._close_validation.to_dict(),
            "best_close_stack_index": next(i for i, (_, bt) in enumerate(stack_bts) if bt is best_bt),
            "train_metric": best_metric,
            "test_result": test_result,
            "train_period": f"{train_df.index[0].strftime('%Y-%m-%d')} to {train_df.index[-1].strftime('%Y-%m-%d')}",
            "test_period": f"{test_df.index[0].strftime('%Y-%m-%d')} to {test_df.index[-1].strftime('%Y-%m-%d')}",
        })

        if verbose:
            print(f"    Best params: {best_params}")
            if len(stack_bts) > 1:
                print(f"    Best close stack: {best_stack['label']}")
            print(f"    Train {optimize_metric}: {best_metric:.3f}")
            print(f"    Test return: {test_result['total_return_pct']:+.2f}% | "
                  f"Sharpe: {test_result['sharpe_ratio']:.3f} | "
                  f"MaxDD: {test_result['max_drawdown_pct']:.2f}%")

    if not window_results:
        error = "No valid optimization windows"
        if funding_skipped_folds > 0:
            error = "No valid optimization windows: incomplete funding"
        if verbose:
            print(f"  {error}")
            print(f"  Funding-skipped folds: {funding_skipped_folds}")
            print(f"  Funding-skipped candidates: {funding_skipped_candidates}")
        return {"error": error, "strategy": strategy_name,
                "n_splits": n_splits,
                "n_valid_folds": 0,
                "funding_skipped_folds": funding_skipped_folds,
                "funding_skipped_candidates": funding_skipped_candidates,
                "close_validation": grid_validation,
                "close_stack_validations": stack_validations}

    oos_returns = [w["test_result"]["total_return_pct"] for w in window_results]
    oos_sharpes = [w["test_result"]["sharpe_ratio"] for w in window_results]
    oos_drawdowns = [w["test_result"]["max_drawdown_pct"] for w in window_results]

    all_params = [str(w["best_params"]) for w in window_results]
    from collections import Counter
    most_common_params = Counter(all_params).most_common(1)[0][0]
    most_common_stack = Counter(
        w["best_close_stack"] for w in window_results
    ).most_common(1)[0][0]

    summary = {
        "strategy": strategy_name,
        "n_splits": n_splits,
        "n_valid_folds": len(window_results),
        "funding_skipped_folds": funding_skipped_folds,
        "funding_skipped_candidates": funding_skipped_candidates,
        "param_grid_size": len(param_grid),
        "close_stack_grid_size": len(stack_bts),
        "optimize_metric": optimize_metric,
        "oos_mean_return": round(np.mean(oos_returns), 2),
        "oos_median_return": round(np.median(oos_returns), 2),
        "oos_std_return": round(np.std(oos_returns), 2),
        "oos_mean_sharpe": round(np.mean(oos_sharpes), 3),
        "oos_mean_drawdown": round(np.mean(oos_drawdowns), 2),
        "oos_worst_drawdown": round(min(oos_drawdowns), 2),
        "most_common_best_params": most_common_params,
        "most_common_best_close_stack": most_common_stack,
        "close_validation": grid_validation,
        "close_stack_validations": stack_validations,
        "window_results": window_results,
    }

    if verbose:
        print(f"\n{'='*60}")
        print(f"  WALK-FORWARD SUMMARY: {strategy_name}")
        print(f"{'='*60}")
        print(f"  Valid folds: {summary['n_valid_folds']}/{n_splits}")
        print(f"  Funding-skipped folds: {summary['funding_skipped_folds']}")
        print(f"  Funding-skipped candidates: {summary['funding_skipped_candidates']}")
        print(f"  OOS Mean Return: {summary['oos_mean_return']:+.2f}%")
        print(f"  OOS Median Return: {summary['oos_median_return']:+.2f}%")
        print(f"  OOS Return StdDev: {summary['oos_std_return']:.2f}%")
        print(f"  OOS Mean Sharpe: {summary['oos_mean_sharpe']:.3f}")
        print(f"  OOS Mean MaxDD: {summary['oos_mean_drawdown']:.2f}%")
        print(f"  OOS Worst MaxDD: {summary['oos_worst_drawdown']:.2f}%")
        print(f"  Most Stable Params: {summary['most_common_best_params']}")
        if len(stack_bts) > 1:
            print(f"  Most Stable Close Stack: {summary['most_common_best_close_stack']}")
        from backtester import format_close_validation
        print(f"  {format_close_validation(grid_validation)}")

    return summary


DEFAULT_PARAM_RANGES = {
    "sma_crossover": {
        "fast_period": [10, 15, 20, 25],
        "slow_period": [40, 50, 60, 80],
    },
    "ema_crossover": {
        "fast_period": [8, 12, 16, 20],
        "slow_period": [21, 26, 34, 50],
    },
    "rsi": {
        "period": [10, 14, 21],
        "overbought": [65, 70, 75],
        "oversold": [25, 30, 35],
    },
    "bollinger_bands": {
        "period": [15, 20, 25, 30],
        "num_std": [1.5, 2.0, 2.5],
    },
    "macd": {
        "fast_period": [8, 12, 16],
        "slow_period": [21, 26, 34],
        "signal_period": [7, 9, 12],
    },
    "mean_reversion": {
        "lookback": [20, 30, 40, 50],
        "entry_std": [1.0, 1.5, 2.0],
        "exit_std": [0.0, 0.5, 1.0],
    },
    "momentum": {
        "roc_period": [10, 14, 21, 30],
        "threshold": [3.0, 5.0, 7.0, 10.0],
    },
    "volume_weighted": {
        "sma_period": [15, 20, 30],
        "vol_multiplier": [1.2, 1.5, 2.0],
    },
    "triple_ema": {
        "short_period": [5, 8, 13],
        "mid_period": [15, 21, 30],
        "long_period": [40, 55, 80],
    },
    "triple_ema_bidir": {
        "short_period": [5, 8, 13],
        "mid_period": [15, 21, 30],
        "long_period": [40, 55, 80],
    },
    "tema_cross": {
        "short_period": [3, 5, 8],
        "mid_period": [10, 13, 18],
        "long_period": [25, 34, 50],
    },
    "tema_cross_bd": {
        "short_period": [3, 5, 8],
        "mid_period": [10, 13, 18],
        "long_period": [25, 34, 50],
    },
    "rsi_macd_combo": {
        "rsi_period": [10, 14],
        "rsi_oversold": [30, 35, 40],
        "rsi_overbought": [60, 65, 70],
        "macd_fast": [8, 12],
        "macd_slow": [21, 26],
        "macd_signal": [7, 9],
    },
    "stoch_rsi": {
        "rsi_period": [10, 14, 21],
        "stoch_period": [10, 14, 21],
        "overbought": [75, 80, 85],
        "oversold": [15, 20, 25],
    },
    "supertrend": {
        "atr_period": [7, 10, 14],
        "multiplier": [2.0, 3.0, 4.0],
    },
    "ichimoku_cloud": {
        "tenkan_period": [7, 9, 11],
        "kijun_period": [22, 26, 30],
        "senkou_b_period": [44, 52, 60],
    },
    "pairs_spread": {
        "lookback": [20, 30, 40, 50],
        "entry_z": [1.5, 2.0, 2.5],
        "exit_z": [0.0, 0.5, 1.0],
    },
    "squeeze_momentum": {
        "bb_period": [15, 20, 25],
        "kc_period": [15, 20, 25],
        "kc_mult": [1.0, 1.5, 2.0],
        "mom_lookback": [8, 12, 16],
    },
    "atr_breakout": {
        "atr_period": [10, 14, 20],
        "multiplier": [1.0, 1.5, 2.0],
    },
    "amd_ifvg": {
        "min_ifvg_pct": [0.03, 0.05, 0.1],
        "sweep_threshold_pct": [0.005, 0.01, 0.02],
    },
    "heikin_ashi_ema": {
        "ema_period": [13, 21, 34],
        "confirmation": [1, 2, 3],
    },
    "order_blocks": {
        "atr_period": [10, 14, 20],
        "displacement_mult": [1.0, 1.5, 2.0],
        "ob_lookback": [15, 20, 30],
        "max_ob_age": [30, 50, 80],
    },
    "vwap_reversion": {
        "entry_std": [1.0, 1.5, 2.0],
        "exit_std": [0.0, 0.2, 0.5],
    },
    "anchored_vwap": {
        "pivot_strength": [3, 5, 8],
        "buffer_atr_mult": [0.1, 0.25, 0.5],
        "confirm_bars": [1, 2, 3],
        "gate_rsi_period": [0, 14, 21],
        "gate_ema_period": [0, 100, 200],
    },
    "anchored_vwap_channel": {
        "pivot_strength": [3, 5, 8],
        "buffer_atr_mult": [0.1, 0.25, 0.5],
        "confirm_bars": [1, 2, 3],
        "min_width_atr_mult": [1.0, 1.5, 2.5],
    },
    "anchored_vwap_reversion": {
        "pivot_strength": [3, 5, 8],
        "entry_atr_mult": [1.0, 1.5, 2.0],
        "buffer_atr_mult": [0.1, 0.25, 0.5],
        "confirm_bars": [1, 2, 3],
    },
    "chaikin_money_flow_breakout": {
        "flow_window": [10, 20, 40, 80],
        "breakout_window": [10, 20, 40, 80],
        "flow_threshold": [0.0, 0.05, 0.10, 0.20],
    },
    "volume_spike_breakout": {
        "lookback": [10, 20, 40, 80, 100],
        "vol_period": [10, 20, 40, 80, 100],
        "vol_multiplier": [1.0, 1.5, 2.0, 3.0],
        "min_body_frac": [0.0, 0.25, 0.5],
    },
    "inversion_fvg": {
        "min_fvg_atr": [0.0, 0.25, 0.5, 1.0],
        "max_gap_age": [24, 48, 96],
        "retest_window": [12, 24, 48],
        "entry_level": [0.25, 0.5, 0.75],
    },
    "open_interest_breakout": {
        "price_lookback": [10, 20, 40],
        "oi_lookback": [2, 4, 8],
        "oi_change_threshold": [0.0, 0.002, 0.005, 0.01],
    },
    "connors_rsi_reversion": {
        "price_period": [2, 3, 5],
        "streak_period": [2, 3],
        "rank_window": [50, 100, 150],
        "oversold": [5.0, 10.0, 20.0],
        "overbought": [80.0, 90.0, 95.0],
    },
    "fisher_reversal": {
        "lookback": [5, 9, 13, 21],
        "extreme": [0.75, 1.0, 1.5, 2.0],
    },
    "elder_ray_pullback": {
        "ema_period": [8, 13, 21],
        "slope_span": [1, 3, 5],
        "pullback_window": [4, 8, 16],
    },
    "adaptive_moving_average": {
        "efficiency_period": [5, 10, 20],
        "fast_period": [2, 3],
        "slow_period": [20, 30, 50],
        "slope_span": [1, 3, 5],
        "recursion_length": [60, 120, 160],
    },
    "schaff_trend_cycle": {
        "fast_period": [12, 23],
        "slow_period": [26, 50],
        "cycle_length": [8, 10, 12],
        "lower_threshold": [20.0, 25.0],
        "upper_threshold": [75.0, 80.0],
    },
    "trix_momentum": {
        "period": [12, 18],
        "signal_period": [6, 9, 12],
        "recursion_length": [120, 144, 192],
    },
    "camarilla_pivot_reversal": {},
    "macro_event_breakout": {
        "range_bars": [3, 6, 12],
        "post_window_bars": [3, 6],
        "confirm_bars": [1, 2],
        "cooldown_bars": [24],
    },
    "perpetual_premium_reversion": {
        "lookback_samples": [30, 60],
        "entry_z": [1.5, 2.0, 2.5],
        "turn_span": [1, 2],
    },
    "cumulative_volume_delta_divergence": {
        "left_span": [2, 3, 4],
        "right_span": [2, 3],
        "min_separation": [3, 6],
        "max_separation": [24, 36],
        "delta_threshold": [0.0, 0.05, 0.10],
        "setup_expiry": [3, 6, 12],
        "session_hours": [4],
        "delta_confirmation": [True],
    },
    "sweep_absorption_ifvg": {
        "sweep_atr_mult": [0.0, 0.1, 0.25],
        "absorption_threshold": [0.0, 0.05, 0.1],
        "min_fvg_atr": [0.1, 0.25],
        "min_displacement_atr": [0.25, 0.5],
        "setup_expiry": [6, 12],
        "entry_level": [0.5],
        "absorption_filter": [True],
    },
    "volume_profile_reclaim": {
        "profile_bins": [32, 64, 128],
        "value_area_fraction": [0.6, 0.7, 0.8],
        "session_bounds": [False],
    },
    "order_book_imbalance": {
        "depth_levels": [1, 5, 10, 20],
        "entry_threshold": [0.20, 0.30, 0.40],
        "confirmation_observations": [2, 3, 5],
        "max_spread_bps": [2.0, 5.0, 10.0],
        "min_combined_depth_usd": [10000.0, 100000.0, 1000000.0],
        "max_snapshot_age_ms": [1000, 2000, 5000],
    },
    "bitcoin_lead_lag": {
        "lag_bars": [1, 2],
        "horizon_bars": [2, 4, 8],
        "training_bars": [240, 480],
        "impulse_z": [1.5, 2.0, 2.5],
        "min_r2": [0.0, 0.01],
        "min_edge_bps": [0.0, 10.0],
        "cost_bps": [20.0],
        "signal_mode": ["lead_lag"],
    },
    "mass_index_reversal": {
        "ema_period": [9],
        "sum_period": [20, 25, 30],
        "upper_threshold": [26.75, 27.0, 27.5],
        "lower_threshold": [26.0, 26.5],
        "trend_period": [30, 50, 70],
        "slope_span": [5],
        "confirm_lookback": [3, 5, 8],
        "max_bulge_age": [25, 50],
        "recursion_length": [72],
        "bulge_filter": [1],
    },
    "calendar_conditioned_entry": {
        "training_bars": [2184, 4368],
        "holding_bars": [1, 4, 8],
        "refit_bars": [168],
        "min_effective_obs": [8],
        "confidence": [0.9],
        "cost_hurdle": [0.002],
    },
    "stochastic_momentum_index": {
        "range_period": [8, 10, 14],
        "smoothing_period": [2, 3, 4],
        "signal_period": [2, 3, 4],
        "recursion_length": [48, 60, 80],
        "oversold": [-50.0, -40.0, -30.0],
        "overbought": [30.0, 40.0, 50.0],
    },
    "elder_force_pullback": {
        "force_period": [8, 13],
        "trend_period": [30, 50, 80],
        "slope_span": [3, 5, 10],
        "recursion_length": [150, 180, 197],
        "volume_weighting": [1],
    },
    "true_strength_index": {
        "slow_period": [20, 25, 30],
        "fast_period": [8, 13, 18],
        "signal_period": [5, 7, 9],
        "recursion_length": [180, 198],
    },
    "klinger_divergence": {
        "fast_period": [21, 34],
        "slow_period": [55, 65],
        "signal_period": [9, 13],
        "replay_bars": [96, 112, 128],
        "left_span": [2, 3],
        "right_span": [2, 3],
        "min_separation": [3, 5],
        "max_separation": [24, 40],
        "setup_expiry": [6, 12],
        "divergence_test": [True],
    },
    "vortex_trend": {
        "period": [7, 14, 21, 28],
        "min_separation": [0.0, 0.02, 0.05, 0.10],
    },
    "relative_vigor_index": {
        "period": [4, 6, 8, 10, 14, 20, 30],
        "zero_line_filter": [True],
    },
    "awesome_oscillator": {
        "fast_period": [3, 5, 8, 13],
        "slow_period": [21, 34, 55, 89],
    },
    "chande_momentum": {
        "period": [10, 14, 20, 30, 40, 60],
        "threshold": [10.0, 15.0, 25.0, 35.0, 50.0],
    },
    "dual_thrust": {
        "lookback_sessions": [2, 3, 4, 5, 7],
        "k_long": [0.25, 0.5, 0.75, 1.0],
        "k_short": [0.25, 0.5, 0.75, 1.0],
        "session_start_hour": [0],
    },
    "on_balance_volume_divergence": {
        "left_span": [2, 3, 5],
        "right_span": [2, 3, 5],
        "min_separation": [3, 5, 8],
        "max_separation": [20, 40, 60],
        "volume_threshold": [0.0, 0.05, 0.10, 0.20],
        "setup_expiry": [6, 12, 24],
        "volume_test": [True],
    },
    "williams_r_reversal": {
        "lookback": [7, 14, 21, 28],
        "oversold": [-90.0, -80.0, -70.0],
        "overbought": [-30.0, -20.0, -10.0],
    },
    "money_flow_index_reversal": {
        "lookback": [7, 14, 28, 56],
        "oversold": [10.0, 20.0, 30.0],
        "overbought": [70.0, 80.0, 90.0],
    },
    "aroon_trend": {
        "period": [10, 14, 25, 50, 100],
        "strength": [50.0, 70.0, 85.0],
    },
    "regression_channel_reversion": {
        "fit_window": [20, 35, 50, 75, 100, 150, 197],
        "band_multiplier": [1.5, 2.0, 2.5, 3.0],
        "slope_ceiling": [0.0, 0.025, 0.05, 0.10, 0.20],
        "min_residual_std": [0.0, 0.1, 1.0],
    },
    "ultimate_oscillator": {
        "short_window": [5, 7, 9],
        "mid_window": [12, 14, 18],
        "long_window": [24, 28, 40],
        "bullish_threshold": [60.0, 70.0, 80.0],
        "bearish_threshold": [20.0, 30.0, 40.0],
        "breakout_lookback": [10, 20, 40],
    },
    "ease_of_movement_breakout": {
        "eom_period": [7, 14, 21, 28],
        "breakout_window": [10, 20, 40, 60],
    },
    "analog_retrieval": {
        "horizon": [6, 12, 24],
        "k_neighbors": [15, 25, 50],
        "min_t_stat": [1.5, 2.0, 2.5],
        "min_edge_atr": [0.1, 0.25, 0.5],
    },
    "chart_pattern": {
        "pivot_lookback": [3, 5, 7],
        "tolerance": [0.02, 0.03, 0.05],
        "vol_multiplier": [1.2, 1.5, 2.0],
        "htf_gate_factor": [0, 2, 4],
    },
    "liquidity_sweeps": {
        "swing_lookback": [10, 20, 30],
        "confirmation": [1, 2, 3],
    },
    "parabolic_sar": {
        "iaf": [0.01, 0.02, 0.03],
        "af_step": [0.01, 0.02, 0.03],
        "max_af": [0.1, 0.2, 0.3],
    },
    "range_scalper": {
        "bb_period": [10, 14, 20],
        "bw_threshold": [0.005, 0.008, 0.012],
        "rsi_period": [5, 7, 10],
    },
    "sweep_squeeze_combo": {
        "swing_lookback": [5, 10, 15],
        "min_agree": [2, 3],
    },
    "adx_trend": {
        "adx_period": [10, 14, 20],
        "adx_threshold": [20, 25, 30],
    },
    "donchian_breakout": {
        "entry_period": [10, 20, 30],
        "exit_period": [5, 10, 15],
    },
    "commodity_channel_trend": {
        "lookback": [14, 20, 30, 50],
        "threshold": [50.0, 100.0, 150.0, 200.0],
        "trend_period": [20, 50, 100, 150],
    },
    "momentum_pro": {
        "ema_fast": [13, 20, 26],
        "ema_mid": [34, 50, 80],
        "ema_long": [200],
        "adx_threshold": [18.0, 20.0, 25.0],
        "pullback_window": [4, 6, 8],
        "vol_mult": [0.0, 1.2, 1.5],
    },
    "mean_reversion_pro": {
        "lookback": [20, 30, 40],
        "entry_std": [1.5, 2.0, 2.5],
        "adx_max": [20.0, 25.0, 30.0],
        "rsi_oversold": [25.0, 30.0, 35.0],
        "rsi_overbought": [65.0, 70.0, 75.0],
        "touch_entry": [0, 1],
        "turn_entry": [0, 1],
    },
    "rsi_bb_combo": {
        "bb_period": [14, 20, 30],
        "bb_std": [1.5, 2.0, 2.5],
        "rsi_oversold": [25.0, 30.0, 35.0],
        "rsi_overbought": [65.0, 70.0, 75.0],
        "confirm_window": [2, 3, 5],
    },
    "mtf_confluence": {
        "htf_factor": [3, 4, 6],
        "htf_ema_fast": [10, 20, 26],
        "htf_ema_slow": [40, 50],
        "ltf_ema": [13, 20],
        "pullback_window": [4, 6, 8],
    },
    "vol_momentum": {
        "mom_window": [16, 24, 48],
        "entry_threshold": [0.20, 0.30, 0.40],
        "exit_threshold": [0.0, 0.05, 0.10],
        "eff_entry": [0.25, 0.35, 0.45],
    },
    "funding_skew": {
        "funding_window": [96, 168, 336],
        "z_entry": [1.0, 1.5, 2.0],
        "z_exit": [0.25, 0.5],
        "confirm_ema": [10, 20, 40],
    },
    "regime_adaptive": {
        "period": [14, 20, 30],
        "adx_threshold": [20.0, 25.0, 30.0],
        "efficiency_threshold": [0.3, 0.4, 0.5],
        "breakout_lookback": [10, 20, 30],
        "mr_entry_z": [1.5, 2.0],
        "slow_veto_threshold": [0.03, 0.05, 0.08],
    },
    "regime_adaptive_htf": {
        "htf_factor": [4, 6, 8],
        "confirm_buckets": [1, 2, 3],
        "period": [10, 14],
        "mr_entry_z": [1.75, 2.0, 2.25],
        "trend_entry": ["off", "breakout"],
        "slow_trend_lookback": [100],
    },
    "consolidation_range": {
        "box_width_pct": [0.03, 0.05, 0.08, 0.10],
        "min_bars": [12, 16, 24],
        "edge_entry_frac": [0.1, 0.2, 0.33],
    },
    "atr_band_revert": {
        "period": [14, 20, 30],
        "atr_period": [10, 14, 20],
        "k_entry": [1.0, 1.5, 2.0],
    },
    "bear_pullback_st": {
        "ema_short": [13, 20, 26],
        "ema_mid": [34, 50, 80],
        "adx_threshold": [18, 20, 25],
        "pullback_window": [3, 5, 8],
    },
    "vwap_rejection_st": {
        "ema_short": [13, 20, 26],
        "ema_mid": [34, 50, 80],
        "rsi_max_reclaim": [45.0, 50.0, 55.0],
        "rally_window": [3, 5, 8],
        "rally_touch_buffer_pct": [0.0005, 0.001, 0.002],
    },
    "breakout": {
        "lookback": [10, 20, 30],
        "atr_period": [10, 14, 20],
        "atr_multiplier": [1.0, 1.5, 2.0],
    },
    "session_breakout": {
        "session": ["asian", "us_open", "us_close"],
        "lookback": [1, 2, 3],
        "volume_threshold": [1.2, 1.5, 2.0],
        "atr_multiplier": [0.0, 0.5, 1.0],
    },
    "delta_neutral_funding": {
        "entry_threshold": [0.00005, 0.0001, 0.00015],
        "exit_threshold": [0.0, 0.00002, 0.00005],
        "drift_threshold": [1.5, 2.0, 2.5],
    },
    "inventory_market_making": {},
    "hold": {},
}


if __name__ == "__main__":
    np.random.seed(42)
    dates = pd.date_range("2020-01-01", periods=500, freq="D")
    prices = 100 + np.cumsum(np.random.randn(500) * 2)
    df = pd.DataFrame({
        "open": prices,
        "high": prices + abs(np.random.randn(500)),
        "low": prices - abs(np.random.randn(500)),
        "close": prices + np.random.randn(500) * 0.5,
        "volume": np.random.randint(1000, 10000, 500).astype(float),
    }, index=dates)

    result = walk_forward_optimize(
        df, "sma_crossover",
        {"fast_period": [10, 20], "slow_period": [40, 50]},
        n_splits=3, verbose=True
    )
