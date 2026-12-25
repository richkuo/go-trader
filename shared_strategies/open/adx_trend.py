from __future__ import annotations

from typing import TYPE_CHECKING

if TYPE_CHECKING:
    import numpy as np
    import pandas as pd


def _wilder_sum(values: np.ndarray, period: int) -> np.ndarray:
    import numpy as np

    out = np.zeros(len(values))
    out[period] = np.sum(values[1 : period + 1])
    value = float(out[period])
    tail = [value]
    for item in values[period + 1 :].tolist():
        value = value - value / period + item
        tail.append(value)
    out[period:] = tail
    return out


def _compute_adx_components(
    high: np.ndarray,
    low: np.ndarray,
    close: np.ndarray,
    period: int,
) -> dict:
    import numpy as np

    n = len(high)
    tr = np.zeros(n)
    plus_dm = np.zeros(n)
    minus_dm = np.zeros(n)

    h_l = high[1:] - low[1:]
    h_pc = np.abs(high[1:] - close[:-1])
    l_pc = np.abs(low[1:] - close[:-1])
    widest = np.where(h_pc > h_l, h_pc, h_l)
    tr[1:] = np.where(l_pc > widest, l_pc, widest)

    up_move = high[1:] - high[:-1]
    down_move = low[:-1] - low[1:]
    plus_dm[1:] = np.where((up_move > down_move) & (up_move > 0), up_move, 0.0)
    minus_dm[1:] = np.where((down_move > up_move) & (down_move > 0), down_move, 0.0)

    smooth_tr = _wilder_sum(tr, period)
    smooth_plus_dm = _wilder_sum(plus_dm, period)
    smooth_minus_dm = _wilder_sum(minus_dm, period)

    plus_di = np.zeros(n)
    minus_di = np.zeros(n)
    dx = np.zeros(n)
    with np.errstate(all="ignore"):
        moved = smooth_tr != 0
        np.divide(100.0 * smooth_plus_dm, smooth_tr, out=plus_di, where=moved)
        np.divide(100.0 * smooth_minus_dm, smooth_tr, out=minus_di, where=moved)
        di_sum = plus_di + minus_di
        np.divide(100.0 * np.abs(plus_di - minus_di), di_sum, out=dx, where=di_sum != 0)

    adx = np.zeros(n)
    adx_start = period * 2
    if adx_start >= n:
        return {"plus_di": plus_di, "minus_di": minus_di, "adx": adx, "adx_start": adx_start}

    adx_start = period * 2 - 1
    value = float(np.mean(dx[period : adx_start + 1]))
    tail = [value]
    for item in dx[adx_start + 1 :].tolist():
        value = (value * (period - 1) + item) / period
        tail.append(value)
    adx[adx_start:] = tail

    return {"plus_di": plus_di, "minus_di": minus_di, "adx": adx, "adx_start": adx_start}


def adx_trend_core(
    df: pd.DataFrame,
    adx_period: int = 14,
    adx_threshold: float = 25.0,
) -> pd.DataFrame:
    result = df.copy()
    result["signal"] = 0

    n = len(result)
    if n < adx_period * 2 + 1:
        return result

    components = _compute_adx_components(
        result["high"].values,
        result["low"].values,
        result["close"].values,
        adx_period,
    )
    plus_di = components["plus_di"]
    minus_di = components["minus_di"]
    adx = components["adx"]
    adx_start = components["adx_start"]

    if adx_start >= n:
        return result

    sig_col = result.columns.get_loc("signal")
    for i in range(adx_start + 1, n):
        if adx[i] <= adx_threshold:
            continue

        prev_bull = plus_di[i - 1] > minus_di[i - 1]
        curr_bull = plus_di[i] > minus_di[i]

        if curr_bull and not prev_bull:
            result.iloc[i, sig_col] = 1
        elif not curr_bull and prev_bull:
            result.iloc[i, sig_col] = -1

    return result
