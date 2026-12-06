import math
from typing import Callable, Optional

POLICY_FROZEN = "frozen"
POLICY_TIGHTEN = "tighten_only"
POLICY_BOUNDED = "bounded_widen"
POLICIES = (POLICY_FROZEN, POLICY_TIGHTEN, POLICY_BOUNDED)
ACTIVE_POLICIES = (POLICY_TIGHTEN, POLICY_BOUNDED)
MIN_WIDEN_RATIO = 1.0
MAX_WIDEN_RATIO = 2.0
SUPPORTED_OWNERS = ("fixed_atr", "fixed_atr_regime", "trailing_atr", "trailing_atr_regime")
FIXED_OWNERS = ("fixed_atr", "fixed_atr_regime")
TRAILING_OWNERS = ("trailing_atr", "trailing_atr_regime")
STRICT_TIGHTER_SLACK = 0.0005
ATR_PERIOD = 14


class LiveATRStopConfigError(ValueError):
    pass


def _finite_positive(v) -> bool:
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(v) and v > 0


def normalize_config(raw) -> Optional[dict]:
    if raw is None:
        return None
    if not isinstance(raw, dict):
        raise LiveATRStopConfigError(f"live_atr_stop must be an object, got {raw!r}")
    unknown = sorted(set(raw) - {"policy", "max_widen_ratio"})
    if unknown:
        raise LiveATRStopConfigError(f"live_atr_stop has unknown keys {unknown}")
    policy = raw.get("policy")
    if policy is None or (isinstance(policy, str) and not policy.strip()):
        policy = POLICY_TIGHTEN
    if not isinstance(policy, str) or policy.strip().lower() not in POLICIES:
        raise LiveATRStopConfigError(f"live_atr_stop.policy must be one of {list(POLICIES)}, got {policy!r}")
    policy = policy.strip().lower()
    ratio = raw.get("max_widen_ratio")
    if policy == POLICY_BOUNDED:
        if isinstance(ratio, bool) or not isinstance(ratio, (int, float)) or not math.isfinite(ratio) \
                or not (MIN_WIDEN_RATIO < ratio <= MAX_WIDEN_RATIO):
            raise LiveATRStopConfigError(
                f"live_atr_stop.max_widen_ratio must be finite, greater than {MIN_WIDEN_RATIO:g} and at most "
                f"{MAX_WIDEN_RATIO:g} for policy {POLICY_BOUNDED}, got {ratio!r}")
        ratio = float(ratio)
    elif ratio is not None:
        raise LiveATRStopConfigError(f"live_atr_stop.max_widen_ratio is only valid with policy {POLICY_BOUNDED}")
    else:
        ratio = 0.0
    return {"policy": policy, "max_widen_ratio": ratio}


def active(cfg: Optional[dict]) -> bool:
    return cfg is not None and cfg.get("policy") in ACTIVE_POLICIES


def adverse_distance(side: str, anchor: float, trigger: float) -> float:
    if side == "long":
        return anchor - trigger
    if side == "short":
        return trigger - anchor
    return 0.0


def max_adverse_px(side: str, anchor: float, max_dist: float) -> float:
    if not _finite_positive(anchor) or not _finite_positive(max_dist):
        return 0.0
    return anchor - max_dist if side == "long" else anchor + max_dist


def clamp_inward(side: str, candidate: float, bound: float) -> float:
    if not _finite_positive(bound):
        return candidate
    return max(candidate, bound) if side == "long" else min(candidate, bound)


def looser(side: str, candidate: float, incumbent: float) -> bool:
    return candidate < incumbent if side == "long" else candidate > incumbent


def strictly_tighter(side: str, candidate: float, resting: float) -> bool:
    if candidate <= 0 or resting <= 0:
        return False
    slack = resting * STRICT_TIGHTER_SLACK
    if side == "long":
        return candidate > resting + slack
    return candidate < resting - slack


def breached(side: str, mark: float, trigger: float) -> bool:
    if mark <= 0 or trigger <= 0:
        return False
    return mark <= trigger if side == "long" else mark >= trigger


def tick(px: float) -> float:
    if not _finite_positive(px):
        return 0.0
    return 10 ** (math.floor(math.log10(px)) - 4)


def trigger_matches(listed: float, requested: float) -> bool:
    if not _finite_positive(listed) or not _finite_positive(requested):
        return False
    return abs(listed - requested) <= tick(requested) + requested * 1e-9


def fixed_trigger(side: str, anchor: float, fraction: float) -> float:
    if not _finite_positive(anchor) or not _finite_positive(fraction):
        return 0.0
    return anchor * (1.0 - fraction) if side == "long" else anchor * (1.0 + fraction)


def trail_trigger(side: str, high_water: float, fraction: float) -> float:
    if not _finite_positive(high_water) or not _finite_positive(fraction):
        return 0.0
    return high_water * (1.0 - fraction) if side == "long" else high_water * (1.0 + fraction)


def decide(*, policy: str, ratio: float, owner: str, side: str, anchor: float, mark: float,
           high_water: float, entry_atr: float, basis_atr: float, closed_atr: float,
           fraction_at: Callable[[float], float], incumbent: float, initial_distance: float,
           no_widen: bool) -> dict:
    def hold(reason):
        return {"action": "hold", "reason": reason, "consume": False}

    def none(reason):
        return {"action": "none", "reason": reason, "consume": True}

    if not all(_finite_positive(v) for v in (entry_atr, basis_atr, closed_atr, anchor)):
        return hold("geometry_inputs_missing")
    if side not in ("long", "short"):
        return hold("side_unknown")
    if policy == POLICY_TIGHTEN:
        candidate = min(basis_atr, min(closed_atr, entry_atr))
    elif policy == POLICY_BOUNDED:
        if not (MIN_WIDEN_RATIO < ratio <= MAX_WIDEN_RATIO):
            return hold("ratio_invalid")
        candidate = min(closed_atr, entry_atr * ratio)
    else:
        return hold("policy_inactive")
    if abs(candidate - basis_atr) <= basis_atr * 1e-9:
        return none("basis_unchanged")
    wider = candidate > basis_atr
    if owner in FIXED_OWNERS:
        candidate_px = fixed_trigger(side, anchor, fraction_at(candidate))
    elif owner in TRAILING_OWNERS:
        hw = high_water if _finite_positive(high_water) else anchor
        if mark > 0 and ((side == "long" and mark > hw) or (side == "short" and mark < hw)):
            hw = mark
        candidate_px = trail_trigger(side, hw, fraction_at(candidate))
    else:
        return hold("owner_unknown")
    if not _finite_positive(candidate_px):
        return hold("candidate_unresolved")
    if not _finite_positive(incumbent):
        return hold("incumbent_unconfirmed")
    if not wider:
        if owner in FIXED_OWNERS and not strictly_tighter(side, candidate_px, incumbent):
            return none("candidate_not_tighter")
        if breached(side, mark, candidate_px):
            return none("candidate_crossed_by_mark")
        return {"action": "tighten", "basis": candidate, "trigger": candidate_px, "max_adverse": 0.0,
                "consume": True, "reason": ""}
    if no_widen:
        return none("no_widen_latched")
    if not _finite_positive(initial_distance):
        return none("initial_distance_missing")
    bound = max_adverse_px(side, anchor, ratio * initial_distance)
    if not _finite_positive(bound):
        return none("adverse_bound_unresolved")
    widened = clamp_inward(side, candidate_px, bound)
    if not looser(side, widened, incumbent) or trigger_matches(widened, incumbent):
        return none("widen_cap_reached")
    return {"action": "widen", "basis": candidate, "trigger": widened, "max_adverse": bound,
            "consume": True, "reason": ""}
