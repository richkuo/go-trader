from __future__ import annotations

import hashlib
import json
import math
from dataclasses import dataclass
from typing import Optional

MEASUREMENT_VERSION = "di_momentum_reach.v1"
DIRECTIONS = ("down", "up")

RULE_OPENING_GAP = "open_decides"
RULE_SAME_BAR = "both_orders_else_ambiguous"
RULE_CONTINUITY = "fixed_interval_contiguous"
RULE_GAP = "incomplete"
RULE_CENSORING = "incomplete_at_data_end"
RULE_PERCENTILE = "nearest_rank"
RULE_RANDOM = "sha256_rank_same_stratum_excluding_signals"
RULE_SIGNAL = "classified_after_other_contiguous_eligible_bar"
RULE_HALF = "anchor_half_forward_unbounded"

PINNED_RULES = {
    "opening_gap_rule": RULE_OPENING_GAP,
    "same_bar_rule": RULE_SAME_BAR,
    "continuity_rule": RULE_CONTINUITY,
    "gap_rule": RULE_GAP,
    "censoring_rule": RULE_CENSORING,
    "percentile_rule": RULE_PERCENTILE,
    "random_rule": RULE_RANDOM,
    "signal_rule": RULE_SIGNAL,
    "half_rule": RULE_HALF,
}

PERCENTILES = (25, 50, 75, 90)
QUARTER_ATR = 0.25

OUTCOME_DETERMINATE = "determinate"
OUTCOME_AMBIGUOUS = "ambiguous"
OUTCOME_INCOMPLETE = "incomplete"

TOUCH_ADVERSE = "adverse"
TOUCH_FAVORABLE = "favorable"
TOUCH_TIE = "tie"
TOUCH_NEITHER = "neither"
TOUCH_INCOMPLETE = "incomplete"


@dataclass(frozen=True)
class Bar:
    open_ms: int
    open: float
    high: float
    low: float
    close: float

    def valid(self) -> bool:
        vals = (self.open, self.high, self.low, self.close)
        if not all(isinstance(v, (int, float)) and math.isfinite(v) for v in vals):
            return False
        if min(vals) <= 0 or self.high < self.low:
            return False
        return self.low <= self.open <= self.high and self.low <= self.close <= self.high


@dataclass(frozen=True)
class Excursion:
    outcome: str
    value: Optional[float]
    bars: int
    reason: str


def canonical_bytes(obj) -> bytes:
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), allow_nan=False).encode("utf-8")


def sha256_hex(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _units(direction: str, anchor: float, atr: float):
    if direction == "down":
        return lambda p: (anchor - p) / atr
    if direction == "up":
        return lambda p: (p - anchor) / atr
    raise ValueError(f"direction {direction!r} is not down or up")


def _extremes(direction: str, bar: Bar):
    if direction == "down":
        return bar.low, bar.high
    return bar.high, bar.low


def _forward_step(forward: list, k: int, anchor_open_ms: int, interval_ms: int):
    if k >= len(forward):
        return None, "the data ends before the path terminates"
    bar = forward[k]
    if bar.open_ms != anchor_open_ms + (k + 1) * interval_ms:
        return None, f"gap before forward bar {k + 1}"
    if not bar.valid():
        return None, f"invalid forward bar {k + 1}"
    return bar, ""


def measure_excursion(anchor_close: float, atr: float, direction: str, forward: list, anchor_open_ms: int,
                      interval_ms: int, horizon_bars: int, pullback_atr: float) -> Excursion:
    if not (math.isfinite(anchor_close) and anchor_close > 0 and math.isfinite(atr) and atr > 0):
        return Excursion(OUTCOME_INCOMPLETE, None, 0, "the anchor close or ATR is not finite and positive")
    x = _units(direction, anchor_close, atr)
    running = 0.0
    for k in range(horizon_bars):
        bar, why = _forward_step(forward, k, anchor_open_ms, interval_ms)
        if bar is None:
            return Excursion(OUTCOME_INCOMPLETE, None, k, why)
        adv_px, fav_px = _extremes(direction, bar)
        x_open, x_adv, x_fav, x_close = x(bar.open), x(adv_px), x(fav_px), x(bar.close)
        if x_open <= running - pullback_atr:
            return Excursion(OUTCOME_DETERMINATE, running, k + 1, "pullback at the open")
        m_a = max(running, x_open, x_adv)
        end_a = x_fav <= m_a - pullback_atr
        m_b = max(running, x_open)
        end_b = x_fav <= m_b - pullback_atr
        if not end_b:
            m_b = max(m_b, x_adv)
            end_b = x_close <= m_b - pullback_atr
        if end_a != end_b or m_a != m_b:
            return Excursion(OUTCOME_AMBIGUOUS, None, k + 1, "the intrabar order changes the result")
        running = m_a
        if end_a:
            return Excursion(OUTCOME_DETERMINATE, running, k + 1, "pullback inside the bar")
    return Excursion(OUTCOME_DETERMINATE, running, horizon_bars, "horizon reached")


def first_touch(anchor_close: float, atr: float, direction: str, forward: list, anchor_open_ms: int,
                interval_ms: int, horizon_bars: int, barrier_atr: float) -> str:
    if not (math.isfinite(anchor_close) and anchor_close > 0 and math.isfinite(atr) and atr > 0):
        return TOUCH_INCOMPLETE
    x = _units(direction, anchor_close, atr)
    for k in range(horizon_bars):
        bar, _ = _forward_step(forward, k, anchor_open_ms, interval_ms)
        if bar is None:
            return TOUCH_INCOMPLETE
        adv_px, fav_px = _extremes(direction, bar)
        x_open = x(bar.open)
        if x_open >= barrier_atr:
            return TOUCH_ADVERSE
        if x_open <= -barrier_atr:
            return TOUCH_FAVORABLE
        hit_adv = x(adv_px) >= barrier_atr
        hit_fav = x(fav_px) <= -barrier_atr
        if hit_adv and hit_fav:
            return TOUCH_TIE
        if hit_adv:
            return TOUCH_ADVERSE
        if hit_fav:
            return TOUCH_FAVORABLE
    return TOUCH_NEITHER


def nearest_rank(sorted_values: list, pct: int):
    n = len(sorted_values)
    if n == 0:
        return None
    idx = (pct * n + 99) // 100 - 1
    return sorted_values[max(0, min(n - 1, idx))]


def excursion_summary(values: list) -> dict:
    ordered = sorted(values)
    return {
        "n": len(ordered),
        "percentiles_atr": {f"p{p}": nearest_rank(ordered, p) for p in PERCENTILES},
        "below_quarter_atr": sum(1 for v in ordered if v < QUARTER_ATR),
    }


def build_table(values: list, supported_max_atr: float) -> list:
    ordered = sorted(values)
    n = len(ordered)
    distinct = sorted({v for v in ordered if 0 < v <= supported_max_atr})
    if not distinct or distinct[-1] != supported_max_atr:
        distinct.append(supported_max_atr)
    table = []
    j = 0
    for d in distinct:
        while j < n and ordered[j] < d:
            j += 1
        table.append({"d": float(d), "n": n - j})
    return table


def level_for_rate(table: list, determinate: int, num: int, den: int):
    best = None
    for entry in table:
        if entry["n"] > 0 and entry["n"] * den >= num * determinate:
            best = entry
    return best


def share_at(table: list, distance_atr: float):
    if not table or not (distance_atr > 0) or distance_atr > table[-1]["d"]:
        return None
    for entry in table:
        if entry["d"] >= distance_atr:
            return entry["n"]
    return None


def random_rank(seed: str, direction: str, stratum: int, open_ms: int) -> str:
    return sha256_hex(f"{seed}|{direction}|{stratum}|{open_ms}".encode("utf-8"))


def select_random(candidates: list, signal_counts: dict, matches_per_signal: int, seed: str,
                  direction: str) -> tuple[list, dict]:
    by_stratum: dict = {}
    for open_ms, stratum in candidates:
        by_stratum.setdefault(stratum, []).append(open_ms)
    chosen = []
    shortfall = {}
    for stratum in sorted(signal_counts):
        want = signal_counts[stratum] * matches_per_signal
        pool = sorted(by_stratum.get(stratum, []), key=lambda t: (random_rank(seed, direction, stratum, t), t))
        take = pool[:want]
        if len(take) < want:
            shortfall[str(stratum)] = want - len(take)
        chosen.extend(take)
    return sorted(chosen), shortfall
