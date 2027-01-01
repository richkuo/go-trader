import math
import re

_DECIMAL_TEXT = re.compile(r"-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?")


def finite_number(value):
    if isinstance(value, bool) or not isinstance(value, (int, float, str)):
        return None
    if isinstance(value, str) and not _DECIMAL_TEXT.fullmatch(value):
        return None
    try:
        number = float(value)
    except (OverflowError, ValueError):
        return None
    return number if math.isfinite(number) else None


def history_rates(rows, rate_key, time_key, start_ms, end_ms):
    if not isinstance(rows, list):
        return None
    rates = []
    for row in rows:
        if not isinstance(row, dict):
            return None
        rate, at = finite_number(row.get(rate_key)), row.get(time_key)
        if rate is None or isinstance(at, bool) or not isinstance(at, int) or not start_ms <= at <= end_ms:
            return None
        rates.append(rate)
    return rates


def review_funding(days, now_ms, read_rate, read_history, rate_key, time_key):
    try:
        rate = finite_number(read_rate())
    except Exception:
        return None, None
    if rate is None:
        return None, None
    start_ms = now_ms - days * 86_400_000
    try:
        return rate, history_rates(read_history(start_ms), rate_key, time_key, start_ms, now_ms)
    except Exception:
        return rate, None
