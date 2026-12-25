
from __future__ import annotations

import json
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    import pandas as pd

try:
    from .atr import standard_atr
except ImportError:
    from atr import standard_atr

try:
    from shared_strategies.open.adx_trend import _compute_adx_components
except ImportError:
    import importlib.util
    from pathlib import Path

    _ADX_TREND_PATH = (
        Path(__file__).resolve().parents[1] / "shared_strategies" / "open" / "adx_trend.py"
    )
    _ADX_SPEC = importlib.util.spec_from_file_location("_regime_adx_trend", _ADX_TREND_PATH)
    if _ADX_SPEC is None or _ADX_SPEC.loader is None:
        raise
    _ADX_MODULE = importlib.util.module_from_spec(_ADX_SPEC)
    _ADX_SPEC.loader.exec_module(_ADX_MODULE)
    _compute_adx_components = _ADX_MODULE._compute_adx_components

try:
    from shared_strategies.open.indicators_core import hurst_exponent
except ImportError:
    import importlib.util
    from pathlib import Path

    _INDICATORS_CORE_PATH = (
        Path(__file__).resolve().parents[1] / "shared_strategies" / "open" / "indicators_core.py"
    )
    _HURST_SPEC = importlib.util.spec_from_file_location(
        "_regime_indicators_core", _INDICATORS_CORE_PATH
    )
    if _HURST_SPEC is None or _HURST_SPEC.loader is None:
        raise
    _HURST_MODULE = importlib.util.module_from_spec(_HURST_SPEC)
    _HURST_SPEC.loader.exec_module(_HURST_MODULE)
    hurst_exponent = _HURST_MODULE.hurst_exponent

CLASSIFIER_ADX = "adx"
CLASSIFIER_COMPOSITE = "composite"

REGIME_PRIMARY_WINDOW_KEY = "medium"

COMPOSITE_ADX_PERIOD_CAP = 14

VALID_LABELS_ADX = frozenset({"trending_up", "trending_down", "ranging"})
VALID_LABELS_COMPOSITE = frozenset({
    "trending_up_clean",
    "trending_up_choppy",
    "trending_down_clean",
    "trending_down_choppy",
    "ranging_quiet",
    "ranging_volatile",
    "ranging_directional",
    "ranging_directional_up",
    "ranging_directional_down",
})
_VALID_LABELS = VALID_LABELS_ADX

RANGING_DIRECTIONAL_BARE = "ranging_directional"
RANGING_DIRECTIONAL_SUBS = frozenset({"ranging_directional_up", "ranging_directional_down"})


REGIME_GATE_ON_FAILURE_OPEN = "open"
REGIME_GATE_ON_FAILURE_CLOSED = "closed"
VALID_REGIME_GATE_ON_FAILURE = frozenset({
    REGIME_GATE_ON_FAILURE_OPEN,
    REGIME_GATE_ON_FAILURE_CLOSED,
})


def normalize_regime_gate_on_failure(value) -> str:
    v = str(value or "").strip().lower()
    if not v:
        return REGIME_GATE_ON_FAILURE_OPEN
    if v not in VALID_REGIME_GATE_ON_FAILURE:
        raise ValueError(
            f"regime_gate_on_failure must be 'open' or 'closed', got {value!r}"
        )
    return v


def regime_label_allows_entry(allowed, current: str, on_failure: str = "open") -> bool:
    if not allowed:
        return True
    if not current:
        return on_failure != REGIME_GATE_ON_FAILURE_CLOSED
    if current in allowed:
        return True
    if current in RANGING_DIRECTIONAL_SUBS and RANGING_DIRECTIONAL_BARE in allowed:
        return True
    return False


_DEFAULT_COMPOSITE_THRESHOLDS = {
    "return_eff": 0.05,
    "range_eff": 0.03,
    "adx": 25.0,
    "efficiency": 0.5,
}
_COMPOSITE_THRESHOLD_ALIASES = {
    "return_pct": "return_eff",
    "range_pct": "range_eff",
}

_REGIME_COLUMNS = ("regime", "regime_score", "adx", "plus_di", "minus_di", "regime_ready", "regime_bars", "regime_need")
_DEFAULT_METRICS: dict = {"adx": 0.0, "plus_di": 0.0, "minus_di": 0.0, "atr_pct": 0.0}
_DEFAULT_RESULT: dict = {"regime": "ranging", "score": 0.0, "metrics": dict(_DEFAULT_METRICS)}


def required_regime_bars(period: int = 14, classifier: str = CLASSIFIER_ADX) -> int:
    if period < 2:
        raise ValueError("regime period must be at least 2")
    if classifier in (CLASSIFIER_COMPOSITE, "composite7"):
        return max(period, 2 * min(period, COMPOSITE_ADX_PERIOD_CAP) + 1)
    if classifier not in (CLASSIFIER_ADX, "adx3"):
        raise ValueError(f"unsupported classifier {classifier!r}")
    return 2 * period + 1


def _readiness(bars: int, period: int, classifier: str) -> dict:
    need = required_regime_bars(period, classifier)
    return {"ready": bars >= need, "bars": bars, "need": need}


def _cold_snapshot(bars: int, period: int, classifier: str) -> dict:
    return {"regime": "", "score": 0.0, "metrics": dict(_DEFAULT_METRICS),
            "classifier": classifier, **_readiness(bars, period, classifier)}


def _usable_snapshot(snap, spec=None) -> dict:
    if not isinstance(snap, dict):
        return {"regime": ""}
    out = dict(snap)
    ready, bars, need = (out.get(key) for key in ("ready", "bars", "need"))
    valid = (type(ready) is bool and type(bars) is int and type(need) is int
             and bars >= 0 and need > 0 and ready == (bars >= need)
             and isinstance(out.get("regime"), str)
             and bool(out["regime"]) == ready
             and (not ready or out["regime"] in VALID_LABELS_ADX | VALID_LABELS_COMPOSITE))
    if valid and spec is not None:
        try:
            norm = _normalize_spec({"period": spec} if type(spec) is int else spec)
            valid = need == required_regime_bars(norm["period"], norm["classifier"])
            valid = valid and (not ready or out["regime"] in valid_labels_for_classifier(norm["classifier"]))
        except (TypeError, ValueError):
            valid = False
    if not valid:
        return {"regime": ""}
    return out


def valid_labels_for_classifier(classifier: str) -> frozenset[str]:
    if str(classifier or "").strip().lower() == CLASSIFIER_COMPOSITE:
        return VALID_LABELS_COMPOSITE
    return VALID_LABELS_ADX


def normalize_composite_thresholds(
    thresholds: dict[str, Any] | None,
    *,
    with_defaults: bool = True,
) -> dict[str, float]:
    raw = dict(thresholds or {})
    allowed = set(_DEFAULT_COMPOSITE_THRESHOLDS) | set(_COMPOSITE_THRESHOLD_ALIASES)
    unknown = sorted(str(k) for k in raw if k not in allowed)
    if unknown:
        raise ValueError(f"unknown composite threshold key(s): {', '.join(unknown)}")

    out = dict(_DEFAULT_COMPOSITE_THRESHOLDS) if with_defaults else {}
    for key in _DEFAULT_COMPOSITE_THRESHOLDS:
        if key in raw:
            out[key] = float(raw[key])
            continue
        alias = next((old for old, new in _COMPOSITE_THRESHOLD_ALIASES.items() if new == key), None)
        if alias and alias in raw:
            out[key] = float(raw[alias])
    return out


def _normalize_spec(spec: dict[str, Any], *, default_adx_threshold: float = 20.0) -> dict[str, Any]:
    if "span" in spec:
        raise ValueError("span windows must be resolved to a bar period before this point "
                         "(use resolve_regime_window_spans with the regime candle timeframe)")
    out = dict(spec)
    out["classifier"] = str(out.get("classifier") or CLASSIFIER_ADX).strip().lower()
    if out["classifier"] not in (CLASSIFIER_ADX, CLASSIFIER_COMPOSITE):
        raise ValueError(f"unsupported classifier {out['classifier']!r}")
    period = out.get("period")
    if not isinstance(period, int) or isinstance(period, bool) or period < 2:
        raise ValueError(f"period must be an int >= 2, got {period!r}")
    out["period"] = period
    if out["classifier"] == CLASSIFIER_ADX:
        th = float(out.get("adx_threshold") or default_adx_threshold)
        out["adx_threshold"] = th
    else:
        raw_th = out.get("thresholds") or {}
        th = normalize_composite_thresholds(raw_th)
        out["thresholds"] = th
    return out


def _window_slice(df: pd.DataFrame, period: int) -> pd.DataFrame:
    if len(df) <= period:
        return df
    return df.iloc[-period:]


def _atr_at_end(df: pd.DataFrame, period: int) -> float:
    atr_series = standard_atr(df, period=period, method="simple")
    atr_val = atr_series.iloc[-1] if not atr_series.empty else float("nan")
    try:
        atr_val = float(atr_val)
    except (TypeError, ValueError):
        atr_val = 0.0
    return atr_val if atr_val > 0 else 0.0


def _composite_efficiency_metrics(window: pd.DataFrame, atr_val: float, period: int) -> dict:
    denom = atr_val * period
    close_end = float(window["close"].iloc[-1])
    close_start = float(window["close"].iloc[0])
    net = close_end - close_start
    hi = float(window["high"].max())
    lo = float(window["low"].min())
    path = float(window["close"].diff().abs().sum())
    return {
        "return_eff": net / denom if denom > 0 else 0.0,
        "range_eff": (hi - lo) / denom if denom > 0 else 0.0,
        "efficiency": abs(net) / path if path > 0 else 0.0,
        "close_end": close_end,
    }


def map_composite_label(
    return_eff: float,
    adx_val: float,
    range_eff: float,
    efficiency: float,
    thresholds: dict[str, float],
) -> str:
    thresholds = normalize_composite_thresholds(thresholds)
    ret_th = float(thresholds["return_eff"])
    range_th = float(thresholds["range_eff"])
    adx_th = float(thresholds.get("adx", _DEFAULT_COMPOSITE_THRESHOLDS["adx"]))
    eff_th = float(thresholds.get("efficiency", _DEFAULT_COMPOSITE_THRESHOLDS["efficiency"]))

    big_move = abs(return_eff) >= ret_th
    up = return_eff > 0
    high_adx = adx_val >= adx_th
    wide = range_eff >= range_th
    clean = efficiency >= eff_th and high_adx

    if big_move:
        if up:
            return "trending_up_clean" if clean else "trending_up_choppy"
        return "trending_down_clean" if clean else "trending_down_choppy"
    if high_adx:
        if return_eff > 0:
            return "ranging_directional_up"
        if return_eff < 0:
            return "ranging_directional_down"
        return "ranging_directional"
    if wide:
        return "ranging_volatile"
    return "ranging_quiet"


def latest_regime_composite(
    df: pd.DataFrame,
    period: int,
    thresholds: dict[str, float] | None = None,
) -> dict:
    import pandas as pd

    th = normalize_composite_thresholds(thresholds)
    if len(df) < required_regime_bars(period, CLASSIFIER_COMPOSITE):
        return _cold_snapshot(len(df), period, CLASSIFIER_COMPOSITE)

    window = _window_slice(df, period)
    atr_val = _atr_at_end(df, period)
    if atr_val <= 0:
        return {
            "regime": "ranging_quiet",
            "score": 0.0,
            "classifier": CLASSIFIER_COMPOSITE,
            **_readiness(len(df), period, CLASSIFIER_COMPOSITE),
            "metrics": dict(_DEFAULT_METRICS),
        }

    eff = _composite_efficiency_metrics(window, atr_val, period)

    adx_period = min(period, COMPOSITE_ADX_PERIOD_CAP)
    reg_df = compute_regime(df, period=adx_period, adx_threshold=th["adx"])
    adx_val = float(reg_df["adx"].iloc[-1]) if len(reg_df) else 0.0

    label = map_composite_label(eff["return_eff"], adx_val, eff["range_eff"], eff["efficiency"], th)
    score = min(adx_val / 100.0, 1.0)
    close_end = eff["close_end"]
    metrics = {
        "adx": adx_val,
        "return_eff": round(eff["return_eff"], 4),
        "range_eff": round(eff["range_eff"], 4),
        "efficiency": round(eff["efficiency"], 4),
        "atr_pct": round(atr_val / close_end * 100.0, 4) if close_end else 0.0,
    }
    hurst_val = hurst_exponent(df["close"])
    if pd.notna(hurst_val):
        metrics["hurst"] = round(hurst_val, 4)
    return {
        "regime": label,
        "score": score,
        "classifier": CLASSIFIER_COMPOSITE,
        **_readiness(len(df), period, CLASSIFIER_COMPOSITE),
        "metrics": metrics,
    }


def classify_window(
    df: pd.DataFrame,
    spec: dict[str, Any],
    *,
    default_adx_threshold: float = 20.0,
) -> dict:
    norm = _normalize_spec(spec, default_adx_threshold=default_adx_threshold)
    if norm["classifier"] == CLASSIFIER_COMPOSITE:
        snap = latest_regime_composite(df, norm["period"], norm.get("thresholds"))
    else:
        snap = latest_regime(df, norm["period"], norm["adx_threshold"])
        snap["classifier"] = CLASSIFIER_ADX
    return snap


def compute_regime(
    df: pd.DataFrame,
    period: int = 14,
    adx_threshold: float = 20.0,
) -> pd.DataFrame:
    result = df.copy()
    n = len(result)

    result["regime"] = ""
    need = required_regime_bars(period, CLASSIFIER_ADX)
    result["regime_bars"] = range(1, n + 1)
    result["regime_need"] = need
    result["regime_ready"] = result["regime_bars"] >= need
    result["regime_score"] = 0.0
    result["adx"] = 0.0
    result["plus_di"] = 0.0
    result["minus_di"] = 0.0

    if n == 0 or n <= period:
        return result

    components = _compute_adx_components(
        result["high"].values,
        result["low"].values,
        result["close"].values,
        period,
    )
    plus_di = components["plus_di"]
    minus_di = components["minus_di"]
    adx_arr = components["adx"]
    adx_start = components["adx_start"]

    result["adx"] = adx_arr
    result["plus_di"] = plus_di
    result["minus_di"] = minus_di

    first = max(adx_start, need - 1)
    if first >= n:
        return result
    labels = [""] * first
    scores = [0.0] * first
    for adx_val, plus, minus in zip(adx_arr[first:].tolist(), plus_di[first:].tolist(), minus_di[first:].tolist()):
        scores.append(min(adx_val / 100.0, 1.0))
        if adx_val < adx_threshold:
            labels.append("ranging")
        elif plus > minus:
            labels.append("trending_up")
        elif minus > plus:
            labels.append("trending_down")
        else:
            labels.append("ranging")
    result["regime_score"] = scores
    result["regime"] = labels

    return result


def _effective_composite_adx_period(period: int, adx_period_cap) -> int:
    """ADX length used inside the composite. None means the composite period, uncapped."""
    if adx_period_cap == COMPOSITE_ADX_PERIOD_CAP:
        return min(period, COMPOSITE_ADX_PERIOD_CAP)
    if adx_period_cap is None:
        if period < 2:
            raise ValueError("regime period must be at least 2")
        return int(period)
    if isinstance(adx_period_cap, bool) or not isinstance(adx_period_cap, int) or adx_period_cap < 1:
        raise ValueError(
            f"adx_period_cap must be a positive int or None, got {adx_period_cap!r}"
        )
    if period < 2:
        raise ValueError("regime period must be at least 2")
    return min(int(period), adx_period_cap)


def _composite_ready_need(period: int, adx_period_cap) -> int:
    """Bars required before a composite label is eligible.

    The shipped cap matches ``required_regime_bars``. Any other cap, including
    uncapped, uses the same formula with that cap's effective ADX period.
    """
    if adx_period_cap == COMPOSITE_ADX_PERIOD_CAP:
        return required_regime_bars(period, CLASSIFIER_COMPOSITE)
    effective = _effective_composite_adx_period(period, adx_period_cap)
    return max(int(period), 2 * effective + 1)


def _composite_tail_start(n: int, tail: int | None) -> int:
    if tail is None:
        return 0
    if isinstance(tail, bool) or not isinstance(tail, int) or tail < 1:
        raise ValueError(f"tail must be a positive int, got {tail!r}")
    return max(0, n - tail)


def compute_regime_composite(
    df: pd.DataFrame,
    period: int,
    thresholds: dict[str, float] | None = None,
    *,
    adx_period_cap: int | None = COMPOSITE_ADX_PERIOD_CAP,
    tail: int | None = None,
) -> pd.DataFrame:
    th = normalize_composite_thresholds(thresholds)
    first = _composite_tail_start(len(df), tail)
    result = df.copy()
    n = len(result)
    result["regime"] = ""
    need = _composite_ready_need(period, adx_period_cap)
    result["regime_bars"] = range(1, n + 1)
    result["regime_need"] = need
    result["regime_ready"] = result["regime_bars"] >= need
    result["regime_score"] = 0.0
    result["adx"] = 0.0
    result["plus_di"] = 0.0
    result["minus_di"] = 0.0
    if n == 0:
        return result

    adx_period = _effective_composite_adx_period(period, adx_period_cap)
    adx_df = compute_regime(result, period=adx_period, adx_threshold=th["adx"])
    result["adx"] = adx_df["adx"].values
    result["plus_di"] = adx_df["plus_di"].values
    result["minus_di"] = adx_df["minus_di"].values

    atr_series = standard_atr(result, period=period, method="simple")
    labels = [""] * n
    scores = [0.0] * n
    for i in range(max(need - 1, first), n):
        window = result.iloc[i - period + 1 : i + 1]
        atr_val = float(atr_series.iloc[i]) if i < len(atr_series) else 0.0
        if not (atr_val > 0):
            labels[i] = "ranging_quiet"
            continue
        eff = _composite_efficiency_metrics(window, atr_val, period)
        adx_val = float(result["adx"].iloc[i])
        labels[i] = map_composite_label(eff["return_eff"], adx_val, eff["range_eff"], eff["efficiency"], th)
        scores[i] = min(adx_val / 100.0, 1.0)
    result["regime"] = labels
    result["regime_score"] = scores
    return result if tail is None else result.iloc[first:]


def composite_feature_matrix(
    df: pd.DataFrame,
    period: int,
    thresholds: dict[str, float] | None = None,
    *,
    adx_period_cap: int | None = COMPOSITE_ADX_PERIOD_CAP,
    tail: int | None = None,
) -> pd.DataFrame:
    import pandas as pd

    th = normalize_composite_thresholds(thresholds)
    first = _composite_tail_start(len(df), tail)
    cols = ["return_eff", "range_eff", "efficiency", "adx"]
    out = pd.DataFrame(float("nan"), index=df.index[first:], columns=cols)
    n = len(df)
    if n == 0:
        return out
    adx_period = _effective_composite_adx_period(period, adx_period_cap)
    adx_df = compute_regime(df, period=adx_period, adx_threshold=th["adx"])
    atr_series = standard_atr(df, period=period, method="simple")
    for i in range(max(_composite_ready_need(period, adx_period_cap) - 1, first), n):
        window = df.iloc[i - period + 1 : i + 1]
        atr_val = float(atr_series.iloc[i]) if i < len(atr_series) else 0.0
        if not (atr_val > 0):
            continue
        eff = _composite_efficiency_metrics(window, atr_val, period)
        out.iat[i - first, 0] = eff["return_eff"]
        out.iat[i - first, 1] = eff["range_eff"]
        out.iat[i - first, 2] = eff["efficiency"]
        out.iat[i - first, 3] = float(adx_df["adx"].iloc[i])
    return out


def latest_regime(
    df: pd.DataFrame,
    period: int = 14,
    adx_threshold: float = 20.0,
) -> dict:
    if len(df) < required_regime_bars(period):
        return _cold_snapshot(len(df), period, CLASSIFIER_ADX)

    reg_df = compute_regime(df, period=period, adx_threshold=adx_threshold)
    last = reg_df.iloc[-1]

    atr_val = _atr_at_end(df, period)
    close_val = float(df["close"].iloc[-1])
    atr_pct = (atr_val / close_val * 100.0) if close_val != 0 else 0.0

    return {
        "regime": str(last["regime"]),
        **_readiness(len(df), period, CLASSIFIER_ADX),
        "score": float(last["regime_score"]),
        "metrics": {
            "adx": float(last["adx"]),
            "plus_di": float(last["plus_di"]),
            "minus_di": float(last["minus_di"]),
            "atr_pct": round(atr_pct, 4),
        },
    }


def compute_multi_regime(
    df: pd.DataFrame,
    windows: dict[str, Any],
    adx_threshold: float = 20.0,
    *,
    default_adx_threshold: float | None = None,
) -> dict[str, dict]:
    if not windows:
        raise ValueError("windows must be a non-empty dict")
    if default_adx_threshold is None:
        default_adx_threshold = adx_threshold

    out: dict[str, dict] = {}
    for name in sorted(windows.keys()):
        trimmed = str(name).strip()
        if not trimmed:
            raise ValueError("window names must be non-empty strings")
        if trimmed.lower() == "regime":
            raise ValueError(
                "window name 'regime' is reserved (conflicts with legacy regime snapshot JSON)"
            )
        value = windows[name]
        if isinstance(value, int) and not isinstance(value, bool):
            if value < 2:
                raise ValueError(f"window {trimmed!r}: period must be >= 2, got {value}")
            spec = {"classifier": CLASSIFIER_ADX, "period": value, "adx_threshold": default_adx_threshold}
        elif isinstance(value, dict):
            spec = value
        else:
            raise ValueError(f"window {trimmed!r}: must be int or object spec, got {type(value).__name__}")
        out[trimmed] = classify_window(df, spec, default_adx_threshold=default_adx_threshold)
    return out


def regime_payload_for_config(
    df: pd.DataFrame,
    *,
    period: int = 14,
    adx_threshold: float = 20.0,
    windows: dict[str, dict[str, Any]] | None = None,
) -> dict | str:
    if windows:
        return compute_multi_regime(df, windows, default_adx_threshold=adx_threshold)
    return classify_window(
        df,
        {"classifier": CLASSIFIER_ADX, "period": period, "adx_threshold": adx_threshold},
        default_adx_threshold=adx_threshold,
    )


def regime_label_from_payload(payload: dict | str, window_key: str = "") -> str:
    if isinstance(payload, str):
        return ""
    if not isinstance(payload, dict):
        return ""
    if "regime" in payload and isinstance(payload.get("regime"), str):
        if "score" in payload or "metrics" in payload:
            return str(_usable_snapshot(payload).get("regime") or "")
    key = (window_key or "").strip()
    if key and key in payload:
        entry = payload[key]
        if isinstance(entry, dict):
            return str(_usable_snapshot(entry).get("regime") or "")
    return ""


def required_ohlcv_limit(
    period: int = 14,
    windows: dict[str, dict[str, Any]] | None = None,
    *,
    base_limit: int = 200,
    margin: int = 10,
) -> int:
    max_period = period
    if windows:
        if regime_config_has_spans({"windows": windows}):
            raise ValueError("span windows must be resolved to a bar period before the candle limit is sized")
        for spec in windows.values():
            if isinstance(spec, int) and not isinstance(spec, bool):
                p = spec
            else:
                p = int(spec.get("period") or period)
            if p > max_period:
                max_period = p
    warmup = required_regime_bars(max(max_period, 14))
    return max(base_limit, warmup + margin)


def regime_from_injected_payload(
    raw: str | None,
    *,
    atr_window: str = "",
    windows_spec: dict | None = None,
) -> tuple[dict | str, str, dict]:
    disabled = {"regime": "", "score": 0.0, "metrics": dict(_DEFAULT_METRICS)}
    text = str(raw or "").strip()
    if not text:
        return "", "", disabled
    try:
        payload = json.loads(text)
    except (ValueError, TypeError):
        return "", "", disabled
    if not isinstance(payload, dict) or not payload:
        return "", "", disabled
    if "regime" in payload and (not windows_spec or len(windows_spec) == 1):
        expected = next(iter(windows_spec.values())) if windows_spec else None
        snap = _usable_snapshot(payload, expected)
        label = str(snap.get("regime") or "")
        return snap, label, snap

    windows: dict[str, dict] = {}
    for name in sorted(windows_spec if windows_spec else payload):
        key = str(name).strip()
        if key:
            expected = windows_spec.get(name) if windows_spec else None
            windows[key] = _usable_snapshot(payload.get(name), expected)
    if not windows:
        return "", "", disabled

    primary_key = (
        REGIME_PRIMARY_WINDOW_KEY
        if REGIME_PRIMARY_WINDOW_KEY in windows
        else sorted(windows.keys())[0]
    )
    strategy_payload = windows.get(primary_key, disabled)
    atr_key = (atr_window or primary_key).strip() or primary_key
    atr_entry = windows.get(atr_key, disabled)
    live_atr = str(atr_entry.get("regime") or "")
    return windows, live_atr, strategy_payload


def prepare_check_regime(
    df: pd.DataFrame,
    *,
    regime_enabled: bool,
    period: int = 14,
    adx_threshold: float = 20.0,
    windows: dict[str, dict[str, Any]] | None = None,
    windows_spec: dict[str, dict[str, Any]] | None = None,
    atr_window: str = "",
    injected_payload_json: str | None = None,
) -> tuple[dict | str, str, dict]:
    disabled = {"regime": "", "score": 0.0, "metrics": dict(_DEFAULT_METRICS)}
    if not regime_enabled:
        return "", "", disabled
    spec_map = windows_spec if windows_spec is not None else windows
    if injected_payload_json is not None:
        expected = spec_map or {"default": {"classifier": CLASSIFIER_ADX, "period": period}}
        return regime_from_injected_payload(injected_payload_json, atr_window=atr_window, windows_spec=expected)

    if spec_map:
        multi = compute_multi_regime(df, spec_map, default_adx_threshold=adx_threshold)
        primary_key = (
            REGIME_PRIMARY_WINDOW_KEY
            if REGIME_PRIMARY_WINDOW_KEY in spec_map
            else sorted(spec_map.keys())[0]
        )
        strategy_payload = multi.get(primary_key, disabled)
        atr_key = (atr_window or primary_key).strip() or primary_key
        atr_entry = multi.get(atr_key, disabled)
        live_atr = str(atr_entry.get("regime") or "")
        return multi, live_atr, strategy_payload

    legacy = classify_window(
        df,
        {"classifier": CLASSIFIER_ADX, "period": period, "adx_threshold": adx_threshold},
        default_adx_threshold=adx_threshold,
    )
    label = str(legacy.get("regime") or "")
    return legacy, label, legacy


def _override_ready(snap) -> bool:
    return (isinstance(snap, dict) and snap.get("ready") is True
            and isinstance(snap.get("regime"), str) and bool(snap.get("regime")))


def apply_regime_override(
    measured_payload,
    live_atr: str,
    strategy_payload,
    override: dict | None,
    *,
    atr_window: str = "",
) -> tuple[str, Any, dict | None]:
    if not override:
        return live_atr, strategy_payload, None
    label = override["label"]
    windows = set(override["windows"])
    echo = {"revision": override["revision"], "label": label, "applied": {}}
    if not isinstance(measured_payload, dict) or not measured_payload:
        return live_atr, strategy_payload, echo
    if isinstance(measured_payload.get("regime"), str):
        if "default" in windows and _override_ready(measured_payload):
            echo["applied"]["default"] = measured_payload["regime"]
            strategy_payload = {**strategy_payload, "regime": label} if isinstance(strategy_payload, dict) else strategy_payload
            live_atr = label
        return live_atr, strategy_payload, echo
    primary_key = (
        REGIME_PRIMARY_WINDOW_KEY
        if REGIME_PRIMARY_WINDOW_KEY in measured_payload
        else sorted(measured_payload.keys())[0]
    )
    atr_key = (atr_window or primary_key).strip() or primary_key
    for key in sorted(windows):
        snap = measured_payload.get(key)
        if _override_ready(snap):
            echo["applied"][key] = snap["regime"]
    if primary_key in echo["applied"] and isinstance(strategy_payload, dict):
        strategy_payload = {**strategy_payload, "regime": label}
    if atr_key in echo["applied"]:
        live_atr = label
    return live_atr, strategy_payload, echo


_SPAN_UNIT_MINUTES = {"m": 1, "h": 60, "d": 24 * 60, "w": 7 * 24 * 60}
_SPAN_WINDOW_KEYS = frozenset({"classifier", "period", "span", "adx_threshold", "thresholds"})
_INT64_MAX = (1 << 63) - 1
REGIME_SPAN_MAX_BARS = 1 << 20


def _duration_looks_calendar(text: str) -> bool:
    lowered = text.lower()
    return "M" in text or "mo" in lowered or lowered.endswith("y")


def parse_regime_duration_minutes(raw: Any) -> int:
    """Mirror scheduler parseRegimeDurationMinutes: N followed by m, h, d or w."""
    if not isinstance(raw, str):
        raise ValueError(f"span must be a string such as '7d', got {raw!r}")
    text = raw.strip()
    if _duration_looks_calendar(text):
        raise ValueError(f"{raw!r} is a calendar duration; months and years have no fixed length, so use m, h, d or w")
    if len(text) < 2 or text[-1] not in _SPAN_UNIT_MINUTES or not text[:-1].isascii() or not text[:-1].isdigit():
        raise ValueError(f"span must be a positive whole number followed by m, h, d or w (for example '7d'), got {raw!r}")
    n = int(text[:-1])
    if n <= 0:
        raise ValueError(f"span must be greater than zero, got {raw!r}")
    unit = _SPAN_UNIT_MINUTES[text[-1]]
    if n > _INT64_MAX // unit:
        raise ValueError(f"span {raw!r} is too large")
    return n * unit


def regime_timeframe_fixed_minutes(timeframe: Any) -> int:
    text = str(timeframe or "").strip()
    if not text:
        raise ValueError("the candle timeframe is unknown")
    if _duration_looks_calendar(text):
        raise ValueError(f"candle timeframe {timeframe!r} is a calendar interval with no fixed length")
    try:
        return parse_regime_duration_minutes(text)
    except ValueError:
        raise ValueError(f"candle timeframe {timeframe!r} has no fixed length") from None


def _window_span(value: Any) -> str | None:
    if isinstance(value, str):
        return value
    if isinstance(value, dict) and "span" in value:
        return value["span"]
    return None


def regime_config_has_spans(regime: dict | None) -> bool:
    windows = (regime or {}).get("windows") or {}
    if not isinstance(windows, dict):
        return False
    return any(_window_span(v) is not None for v in windows.values())


def resolve_regime_window_span(name: str, value: Any, timeframe: str) -> Any:
    """Resolve one configured window to the period-only form the scheduler emits.

    Bars are the ceiling of span / timeframe. Fewer than 2 bars is refused.
    """
    span = _window_span(value)
    if span is None:
        return value
    if isinstance(value, dict):
        extra = sorted(set(value) - _SPAN_WINDOW_KEYS)
        if extra:
            raise ValueError(f"regime.windows[{name!r}]: unknown field {extra[0]!r}")
        if "period" in value:
            raise ValueError(f"regime.windows[{name!r}]: set exactly one of period or span")
    minutes = parse_regime_duration_minutes(span)
    tf_minutes = regime_timeframe_fixed_minutes(timeframe)
    bars = -(-minutes // tf_minutes)
    if bars < 2:
        raise ValueError(
            f"regime.windows[{name!r}]: span {span.strip()!r} is {bars} bar(s) on {timeframe} candles; "
            "a window needs at least 2 bars")
    if bars > REGIME_SPAN_MAX_BARS:
        raise ValueError(
            f"regime.windows[{name!r}]: span {span.strip()!r} is {bars} bars on {timeframe} candles, "
            f"above the {REGIME_SPAN_MAX_BARS}-bar limit")
    if isinstance(value, str):
        return {"classifier": CLASSIFIER_ADX, "period": bars}
    out = {k: v for k, v in value.items() if k != "span"}
    out["period"] = bars
    return out


def resolve_regime_window_spans(regime: dict | None, timeframe: str | None) -> dict:
    """Return a copy of a config regime block with every span window resolved.

    The timeframe is the regime candle timeframe: regime.timeframe when set,
    else the strategy timeframe. Configs with no span windows return a copy
    with the windows unchanged.
    """
    out = dict(regime or {})
    windows = out.get("windows") or {}
    if not isinstance(windows, dict) or not regime_config_has_spans(out):
        return out
    tf = str(timeframe or "").strip()
    out["windows"] = {name: resolve_regime_window_span(str(name), value, tf)
                      for name, value in windows.items()}
    return out


def effective_regime_timeframe(regime: dict | None, strategy_timeframe: str | None) -> str:
    override = str((regime or {}).get("timeframe") or "").strip().lower()
    return override or str(strategy_timeframe or "").strip()


def strategy_args_timeframe(strategy: dict | None) -> str:
    args = (strategy or {}).get("args")
    if not isinstance(args, list) or len(args) < 3 or args[2] is None:
        return ""
    tf = str(args[2]).strip()
    return "" if tf.startswith("-") else tf


def strategy_regime_candle_timeframe(regime: dict | None, strategy: dict | None) -> str:
    """Regime candle timeframe, matching regimeEffectiveTimeframe after manualRegimeStrategy.

    A manual strategy with fewer than three args uses strategy["timeframe"], or
    "1h" when that field is empty (resolveManualATRTimeframe). regime.timeframe
    overrides either source.
    """
    strategy = strategy or {}
    raw = ""
    if str(strategy.get("type") or "") == "manual":
        args = strategy.get("args")
        if not isinstance(args, list) or len(args) < 3:
            raw = str(strategy.get("timeframe") or "").strip() or "1h"
        else:
            raw = strategy_args_timeframe(strategy)
    else:
        raw = strategy_args_timeframe(strategy)
    return effective_regime_timeframe(regime, raw)


def resolve_regime_for_strategy(regime: dict | None, strategy: dict | None, *, label: str = "") -> dict:
    """Mirror scheduler regimeConfigForStrategy.

    Options strategies are not span consumers: the regime block is returned
    unchanged. A manual strategy with fewer than three args resolves on
    strategy["timeframe"], or "1h" when that field is empty.

    A disabled regime is not a special case. Go refuses regime.windows unless
    regime.enabled is true (validateRegimeWindowsConfig), so a disabled span
    never reaches a loaded scheduler. An unresolvable span still raises here,
    enabled or not, and a span that does convert is still resolved.
    """
    if not isinstance(regime, dict) or not regime_config_has_spans(regime):
        return regime if isinstance(regime, dict) else {}
    if str((strategy or {}).get("type") or "") == "options":
        return regime
    timeframe = strategy_regime_candle_timeframe(regime, strategy)
    try:
        return resolve_regime_window_spans(regime, timeframe)
    except ValueError as exc:
        raise ValueError(f"{label + ': ' if label else ''}{exc}") from None


def resolve_regime_spans_for_candles(regime: dict | None, candle_timeframe: str | None, *,
                                     label: str = "") -> dict:
    """Resolve spans for an offline evaluation that classifies one candle series.

    When regime.timeframe names a frame other than the candles being
    classified, span windows are refused: periods for one interval are never
    applied to bars of another.
    """
    if not regime_config_has_spans(regime):
        return dict(regime or {})
    candle_tf = str(candle_timeframe or "").strip()
    override = str((regime or {}).get("timeframe") or "").strip().lower()
    prefix = f"{label}: " if label else ""
    if override and override != candle_tf.lower():
        raise ValueError(
            f"{prefix}span windows resolve on regime.timeframe {override!r}, but this evaluation "
            f"classifies {candle_tf or 'unknown'!r} candles; supply {override!r} candles or use period windows")
    try:
        return resolve_regime_window_spans(regime, override or candle_tf)
    except ValueError as exc:
        raise ValueError(f"{prefix}{exc}") from None


def parse_regime_windows_spec_json(raw: str | None) -> dict[str, dict[str, Any]] | None:
    if raw is None:
        return None
    text = str(raw).strip()
    if not text:
        return None
    parsed = json.loads(text)
    if not isinstance(parsed, dict) or not parsed:
        raise ValueError("regime windows spec JSON must be a non-empty object")
    out: dict[str, dict[str, Any]] = {}
    for name, value in parsed.items():
        key = str(name).strip()
        if not key:
            raise ValueError("regime window names must be non-empty")
        if key.lower() == "regime":
            raise ValueError(
                "regime window name 'regime' is reserved (conflicts with legacy regime snapshot JSON)"
            )
        if isinstance(value, int) and not isinstance(value, bool):
            out[key] = {"classifier": CLASSIFIER_ADX, "period": value}
        elif isinstance(value, dict):
            out[key] = _normalize_spec(value)
        else:
            raise ValueError(f"regime window {key!r}: must be int or object spec")
    return out


def parse_regime_windows_json(raw: str | None) -> dict[str, int] | None:
    spec = parse_regime_windows_spec_json(raw)
    if spec is None:
        return None
    return {name: int(s["period"]) for name, s in spec.items()}


def ensure_regime_columns(
    df: pd.DataFrame,
    period: int = 14,
    adx_threshold: float = 20.0,
    *,
    classifier: str = CLASSIFIER_ADX,
    thresholds: dict[str, float] | None = None,
    windows_spec: dict[str, dict[str, Any]] | None = None,
    gate_window: str = "",
) -> pd.DataFrame:
    if all(col in df.columns for col in _REGIME_COLUMNS):
        return df

    cls = classifier
    th = thresholds
    p = period
    if windows_spec:
        key = (gate_window or "").strip() or ("medium" if "medium" in windows_spec else sorted(windows_spec.keys())[0])
        spec = windows_spec.get(key) or next(iter(windows_spec.values()))
        cls = str(spec.get("classifier") or CLASSIFIER_ADX).lower()
        p = int(spec["period"])
        if cls == CLASSIFIER_COMPOSITE:
            th = spec.get("thresholds") or _DEFAULT_COMPOSITE_THRESHOLDS
        else:
            adx_threshold = float(spec.get("adx_threshold") or adx_threshold)

    if cls == CLASSIFIER_COMPOSITE:
        reg_df = compute_regime_composite(df, period=p, thresholds=th)
    else:
        reg_df = compute_regime(df, period=p, adx_threshold=adx_threshold)
    for col in _REGIME_COLUMNS:
        df[col] = reg_df[col].values
    return df


def primary_regime_window_key(windows: dict | None) -> str:
    """Mirror scheduler primaryRegimeWindowKey: exact "medium", else the sorted name."""
    if not windows:
        return ""
    if "medium" in windows:
        return "medium"
    names = sorted(str(name) for name in windows)
    return names[0] if names else ""


def resolve_strategy_regime_window(strategy: dict | None, field: str, regime: dict | None) -> str:
    """Mirror scheduler resolveStrategyRegimeWindow."""
    names = {
        "gate": "regime_gate_window",
        "atr": "regime_atr_window",
        "directional": "regime_directional_window",
    }
    if field not in names:
        return ""
    configured = str((strategy or {}).get(names[field]) or "")
    key = configured.strip().lower()
    windows = (regime or {}).get("windows") or {}
    multi = bool((regime or {}).get("enabled")) and len(windows) > 0
    if key in ("", "default"):
        if multi:
            return primary_regime_window_key(windows)
        return "default"
    return key


def classifier_for_window(regime: dict | None, window_key: str) -> str:
    """Mirror scheduler regimeClassifierForWindow."""
    windows = (regime or {}).get("windows") or {}
    if not windows:
        return CLASSIFIER_ADX
    key = (window_key or "").strip().lower()
    if key in ("", "default"):
        key = primary_regime_window_key(windows).strip().lower()
    for name, spec in windows.items():
        if str(name).strip().lower() == key:
            # An integer window is an ADX period, matching RegimeWindowsMap.
            if isinstance(spec, (int, str)) and not isinstance(spec, bool):
                return CLASSIFIER_ADX
            classifier = str((spec or {}).get("classifier") or "").strip().lower()
            return classifier or CLASSIFIER_ADX
    return CLASSIFIER_ADX


def _payload_window_label(payload, window_key: str, windows: dict | None) -> str:
    if isinstance(payload, str):
        return payload.strip()
    if not isinstance(payload, dict):
        return ""
    key = (window_key or "").strip()
    if key in ("", "default"):
        key = primary_regime_window_key(windows or {})
    if not key:
        if "regime" in payload and isinstance(payload.get("regime"), str):
            return str(payload.get("regime") or "").strip()
        return ""
    entry = payload.get(key)
    if isinstance(entry, dict):
        return str(entry.get("regime") or "").strip()
    if key in payload and isinstance(payload.get(key), str):
        return str(payload.get(key) or "").strip()
    return ""


def bounded_window_labels(
    df: pd.DataFrame,
    *,
    period: int = 14,
    adx_threshold: float = 20.0,
    windows_spec: dict | None = None,
    limit: int,
    columns: dict[str, str],
) -> pd.DataFrame:
    """Label each bar from the trailing `limit` rows that end at that bar.

    `columns` maps an output column name to a window key. An empty window key
    reads the primary label. Bars with fewer than `limit` rows stay blank.
    This does not shift; callers that need a closed-bar decision shift once.
    """
    if limit < 1:
        raise ValueError(f"lookback limit must be positive, got {limit}")
    n = len(df)
    prepared = {col: [""] * n for col in columns}
    for col in columns:
        prepared.update({col + "_ready": [False] * n, col + "_bars": [0] * n, col + "_need": [0] * n})
    spec = windows_spec or None
    for i in range(n):
        start = max(0, i - limit + 1)
        payload, _live, _strategy = prepare_check_regime(
            df.iloc[start:i + 1],
            regime_enabled=True,
            period=period,
            adx_threshold=adx_threshold,
            windows_spec=spec,
        )
        for col, window_key in columns.items():
            key = window_key if window_key not in ("", "default") else primary_regime_window_key(spec)
            snap = payload.get(key, {}) if spec else payload
            snap = _usable_snapshot(snap)
            prepared[col][i] = str(snap.get("regime") or "")
            for field in ("ready", "bars", "need"):
                prepared[col + "_" + field][i] = snap.get(field, False if field == "ready" else 0)
    for col, values in prepared.items():
        df[col] = values
    return df
