from __future__ import annotations

import math

import pandas as pd

try:
    from .atr import standard_atr
    from .closed_bar import (
        RULE_HYPERLIQUID_NATIVE,
        ClosedBarHold,
        ClosedSelection,
        interval_ms_for,
        sealed_frame_timings,
        select_closed,
    )
except ImportError:
    from atr import standard_atr
    from closed_bar import (
        RULE_HYPERLIQUID_NATIVE,
        ClosedBarHold,
        ClosedSelection,
        interval_ms_for,
        sealed_frame_timings,
        select_closed,
    )

try:
    from shared_strategies.open.adx_trend import _compute_adx_components
except ImportError:
    import importlib.util
    from pathlib import Path

    _ADX_TREND_PATH = Path(__file__).resolve().parents[1] / "shared_strategies" / "open" / "adx_trend.py"
    _ADX_SPEC = importlib.util.spec_from_file_location("_di_momentum_adx_trend", _ADX_TREND_PATH)
    if _ADX_SPEC is None or _ADX_SPEC.loader is None:
        raise
    _ADX_MODULE = importlib.util.module_from_spec(_ADX_SPEC)
    _ADX_SPEC.loader.exec_module(_ADX_MODULE)
    _compute_adx_components = _ADX_MODULE._compute_adx_components

CALC_VERSION = "di_momentum.v1"
ATR_PERIOD = 14
ATR_METHOD = "simple"
MIN_ROWS = 15
MAX_PERIOD = 2000


def required_rows(period: int) -> int:
    return max(2 * int(period) + 1, MIN_ROWS)


def _period(value) -> int:
    if isinstance(value, bool):
        raise ClosedBarHold("period must be an integer")
    try:
        p = int(value)
    except (TypeError, ValueError):
        raise ClosedBarHold("period must be an integer")
    if p != value or p < 2 or p > MAX_PERIOD:
        raise ClosedBarHold(f"period {value!r} is outside 2..{MAX_PERIOD}")
    return p


def select_hyperliquid(rows: list, timing, timeframe: str, period, cutoff_ms) -> ClosedSelection:
    p = _period(period)
    need = required_rows(p)
    if not isinstance(rows, list) or not rows:
        raise ClosedBarHold("the candle frame carries no rows")
    for i, row in enumerate(rows):
        if not isinstance(row, list) or len(row) != 6:
            raise ClosedBarHold(f"row {i} is malformed")
    timings = sealed_frame_timings(rows, timing, timeframe)
    selection = select_closed(rows, timings, timeframe=timeframe, cutoff_ms=cutoff_ms,
                              rule=RULE_HYPERLIQUID_NATIVE, keep=need, min_rows=need)
    return verify_selection(selection, timeframe)


def verify_selection(selection: ClosedSelection, timeframe: str) -> ClosedSelection:
    interval = interval_ms_for(timeframe)
    opens = [t.open_ms for t in selection.timings]
    for i in range(1, len(opens)):
        if opens[i] != opens[i - 1] + interval:
            raise ClosedBarHold(
                f"closed rows are not contiguous: row {i} opens at {opens[i]}, expected {opens[i - 1] + interval}")
    expected_boundary = (int(selection.cutoff_ms) // interval) * interval
    if selection.boundary_ms != expected_boundary:
        raise ClosedBarHold(
            f"the newest closed bar ends at {selection.boundary_ms}, expected {expected_boundary} for cutoff "
            f"{selection.cutoff_ms}; the frame is stale")
    return selection


def compute_selected(selection: ClosedSelection, period) -> dict:
    p = _period(period)
    frame = pd.DataFrame(selection.rows, columns=["ts", "open", "high", "low", "close", "volume"])
    comps = _compute_adx_components(
        frame["high"].to_numpy(dtype=float),
        frame["low"].to_numpy(dtype=float),
        frame["close"].to_numpy(dtype=float),
        p,
    )
    adx = float(comps["adx"][-1])
    plus_di = float(comps["plus_di"][-1])
    minus_di = float(comps["minus_di"][-1])
    atr_series = standard_atr(frame, period=ATR_PERIOD, method=ATR_METHOD)
    atr = float(atr_series.iloc[-1]) if len(atr_series) else float("nan")
    for name, value in (("adx", adx), ("plus_di", plus_di), ("minus_di", minus_di), ("atr", atr)):
        if not math.isfinite(value):
            raise ClosedBarHold(f"{name} is not finite")
    for name, value in (("adx", adx), ("plus_di", plus_di), ("minus_di", minus_di)):
        if value < 0 or value > 100:
            raise ClosedBarHold(f"{name} {value} is outside 0..100")
    if atr < 0:
        raise ClosedBarHold("atr is negative")
    return {
        "adx": adx,
        "plus_di": plus_di,
        "minus_di": minus_di,
        "atr": atr,
        "close": float(selection.rows[-1][4]),
        "bar_open_ms": int(selection.bar_open_ms),
        "boundary_ms": int(selection.boundary_ms),
        "rows": len(selection.rows),
        "forming_rows_dropped": int(selection.forming_rows_dropped),
        "input_sha256": selection.input_sha256,
        "calc_version": CALC_VERSION,
        "closure_rule": selection.rule,
        "period": p,
        "atr_period": ATR_PERIOD,
        "atr_method": ATR_METHOD,
    }


def compute(rows: list, timing, timeframe: str, period, cutoff_ms) -> dict:
    return compute_selected(select_hyperliquid(rows, timing, timeframe, period, cutoff_ms), period)


def classify(adx: float, plus_di: float, minus_di: float, threshold: float) -> str:
    if not (adx > threshold) or plus_di == minus_di:
        return "neutral"
    return "up" if plus_di > minus_di else "down"

