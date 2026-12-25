
from __future__ import annotations

import importlib.util
import json
import inspect
import os
import sys
from dataclasses import dataclass
from typing import Callable, Iterable, Optional


CLOSE_OWNER_ON_CHAIN_TP = "on_chain_tp"
VALID_CLOSE_OWNERS = {CLOSE_OWNER_ON_CHAIN_TP}
VALID_POSITION_SIDES = {"", "long", "short"}
VALID_OPEN_ACTIONS = {"long", "short", "none"}
VALID_OPEN_SIDES = ("long", "short", "none")
POSITION_CONTEXT_PARAM_KEYS = {
    "side", "avg_cost", "current_quantity", "initial_quantity", "entry_atr", "regime",
    "risk_anchor_price", "tp_model",
}


@dataclass
class CloseEvaluation:
    strategy: str
    close_fraction: float
    tier_fill_price: float = 0.0
    resting_fill: Optional[dict] = None


@dataclass
class OpenCloseEvaluation:
    open_strategy: str
    close_strategies: list[str]
    open_result_df: pd.DataFrame
    open_signal: int
    close_evaluations: list[CloseEvaluation]
    close_owner: Optional[str] = None


def parse_strategy_refs_arg(raw: Optional[str], validate_open_side: bool = True) -> Optional[dict]:
    if not raw:
        return None
    import json
    payload = json.loads(raw)
    open_block = payload.get("open") or {}
    closes_block = payload.get("closes") or []
    open_name = open_block.get("name") or None
    open_params = open_block.get("params") or None
    close_names: list[str] = []
    close_params_by_name: dict[str, dict] = {}
    for ref in closes_block:
        if not isinstance(ref, dict):
            continue
        name = (ref.get("name") or "").strip()
        if not name:
            continue
        close_names.append(name)
        ref_params = ref.get("params")
        if ref_params:
            close_params_by_name[name] = ref_params
    parsed = {
        "open_name": open_name,
        "open_params": open_params,
        "close_csv": ",".join(close_names) if close_names else None,
        "close_params_by_name": close_params_by_name or None,
        "close_owner": payload.get("close_owner") or None,
    }
    if "invert_open_signal" in payload:
        parsed["invert_open_signal"] = payload.get("invert_open_signal")
    if "open_side" in payload:
        parsed["open_side"] = parse_open_side(payload["open_side"]) if validate_open_side else payload["open_side"]
    if "regime_override" in payload:
        parsed["regime_override"] = parse_regime_override(payload["regime_override"])
    return parsed


def parse_regime_override(value) -> dict:
    if not isinstance(value, dict):
        raise ValueError(f"regime_override must be an object, got {value!r}")
    revision = value.get("revision")
    label = value.get("label")
    windows = value.get("windows")
    if type(revision) is not int or revision <= 0:
        raise ValueError(f"regime_override.revision must be a positive integer, got {revision!r}")
    if not isinstance(label, str) or not label.strip():
        raise ValueError(f"regime_override.label must be a non-empty string, got {label!r}")
    if not isinstance(windows, list) or not windows or not all(isinstance(w, str) and w.strip() for w in windows):
        raise ValueError(f"regime_override.windows must be a non-empty list of window names, got {windows!r}")
    return {"revision": revision, "label": label.strip(), "windows": sorted({w.strip() for w in windows})}


def parse_open_side(value) -> str:
    if not isinstance(value, str) or value not in VALID_OPEN_SIDES:
        raise ValueError(f"open_side must be one of {list(VALID_OPEN_SIDES)}, got {value!r}")
    return value


def apply_open_side(raw_signal, open_side: str) -> int:
    side = parse_open_side(open_side)
    if normalize_signal(raw_signal) == 0 or side == "none":
        return 0
    return 1 if side == "long" else -1


def parse_invert_open_signal(value) -> bool:
    if value is None:
        return False
    if isinstance(value, bool):
        return value
    raise ValueError(f"invert_open_signal must be a bool, got {value!r}")


def parse_close_strategies(raw: Optional[str | Iterable[str]]) -> list[str]:
    if raw is None:
        return []
    if isinstance(raw, str):
        parts = raw.split(",")
    else:
        parts = list(raw)
    return [str(part).strip() for part in parts if str(part).strip()]


def normalize_signal(value) -> int:
    try:
        signal = int(value)
    except (TypeError, ValueError):
        return 0
    if signal > 0:
        return 1
    if signal < 0:
        return -1
    return 0


def open_action_from_signal(signal: int) -> str:
    if signal > 0:
        return "long"
    if signal < 0:
        return "short"
    return "none"


def clamp_close_fraction(value) -> float:
    try:
        fraction = float(value)
    except (TypeError, ValueError):
        return 0.0
    if fraction < 0:
        return 0.0
    if fraction > 1:
        return 1.0
    return fraction


def legacy_close_fraction_from_signal(signal: int, position_side: str) -> float:
    position_side = (position_side or "").strip().lower()
    if position_side == "long" and signal < 0:
        return 1.0
    if position_side == "short" and signal > 0:
        return 1.0
    return 0.0


def best_close_evaluation(evaluations: Iterable[CloseEvaluation]) -> Optional[CloseEvaluation]:
    best = None
    best_fraction = 0.0
    for evaluation in evaluations:
        fraction = clamp_close_fraction(evaluation.close_fraction)
        if fraction > best_fraction:
            best_fraction = fraction
            best = evaluation
    return best


def max_close_fraction(evaluations: Iterable[CloseEvaluation]) -> tuple[float, str]:
    best = best_close_evaluation(evaluations)
    if best is None:
        return 0.0, ""
    return clamp_close_fraction(best.close_fraction), best.strategy


def _positive_price(value) -> float:
    try:
        price = float(value or 0.0)
    except (TypeError, ValueError):
        return 0.0
    if price != price or price in (float("inf"), float("-inf")) or price <= 0:
        return 0.0
    return price


def compose_signal(open_action: str, close_fraction: float, position_side: str) -> int:
    position_side = (position_side or "").strip().lower()
    open_action = (open_action or "none").strip().lower()
    if position_side not in VALID_POSITION_SIDES:
        raise ValueError(f"position_side must be one of {sorted(VALID_POSITION_SIDES)}, got {position_side!r}")
    if open_action not in VALID_OPEN_ACTIONS:
        raise ValueError(f"open_action must be one of {sorted(VALID_OPEN_ACTIONS)}, got {open_action!r}")

    if clamp_close_fraction(close_fraction) > 0:
        if position_side == "long":
            return -1
        if position_side == "short":
            return 1
        return 0

    if position_side:
        return 0
    if open_action == "long":
        return 1
    if open_action == "short":
        return -1
    return 0


def effective_close_strategies(
    positional_strategy: str,
    open_strategy: Optional[str],
    close_strategies: Optional[Iterable[str]],
    close_owner: Optional[str] = None,
) -> list[str]:
    if close_owner is not None:
        if close_owner not in VALID_CLOSE_OWNERS:
            raise ValueError(f"close_owner must be one of {sorted(VALID_CLOSE_OWNERS)}, got {close_owner!r}")
        return []
    explicit = parse_close_strategies(close_strategies)
    if explicit:
        return explicit
    return [(open_strategy or positional_strategy).strip()]


def _safe_list_strategy_names(list_fn: Optional[Callable[[], Iterable[str]]]) -> list[str]:
    if list_fn is None:
        return []
    try:
        return list(list_fn())
    except Exception:
        return []


_CANONICAL_OPEN_REGISTRY_MODULE = "_go_trader_composer_open_registry"
_CANONICAL_OPEN_REGISTRY_PATH = os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "shared_strategies", "open", "registry.py")


def _canonical_open_registry():
    loaded = sys.modules.get(_CANONICAL_OPEN_REGISTRY_MODULE)
    if loaded is not None:
        origin = getattr(loaded, "__file__", None) or ""
        if os.path.realpath(origin) != os.path.realpath(_CANONICAL_OPEN_REGISTRY_PATH):
            raise ImportError(f"module {_CANONICAL_OPEN_REGISTRY_MODULE} is loaded from {origin!r}, "
                              f"not {_CANONICAL_OPEN_REGISTRY_PATH!r}")
        return loaded
    spec = importlib.util.spec_from_file_location(_CANONICAL_OPEN_REGISTRY_MODULE, _CANONICAL_OPEN_REGISTRY_PATH)
    module = importlib.util.module_from_spec(spec)
    sys.modules[_CANONICAL_OPEN_REGISTRY_MODULE] = module
    try:
        spec.loader.exec_module(module)
    except BaseException:
        sys.modules.pop(_CANONICAL_OPEN_REGISTRY_MODULE, None)
        raise
    return module


def _canonical_production_refused_entry(name: str) -> Optional[dict]:
    entry = _canonical_open_registry().STRATEGIES.get(name)
    if isinstance(entry, dict) and entry.get("production_refused"):
        return entry
    return None


_CLOSE_REGISTRY_LOADER_PATH = os.path.join(os.path.dirname(os.path.abspath(__file__)), "close_registry_loader.py")


def _close_registry_loader():
    loaded = sys.modules.get("close_registry_loader")
    if loaded is not None and os.path.realpath(getattr(loaded, "__file__", "") or "") == os.path.realpath(
            _CLOSE_REGISTRY_LOADER_PATH):
        return loaded
    spec = importlib.util.spec_from_file_location("_go_trader_composer_close_loader", _CLOSE_REGISTRY_LOADER_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _research_only_close_names() -> frozenset:
    return frozenset(_close_registry_loader().research_only_strategy_names())


def _strategy_or_production_refused(get_strategy: Callable[[str], object], name: str) -> object:
    try:
        return get_strategy(name)
    except ValueError:
        refused = _canonical_production_refused_entry(name)
        if refused is None:
            raise
        return refused


_DEPRECATED_CLOSE_NAMES = {"tp_at_pct": "tiered_tp_pct"}


def canonical_close_name(name: str) -> str:
    name = (name or "").strip()
    return _DEPRECATED_CLOSE_NAMES.get(name, name)


def close_names_include_avwap_stop(close_names: Iterable[str]) -> bool:
    return any(canonical_close_name(name) == "avwap_stop" for name in close_names)


def warn_avwap_stop_missing_context() -> None:
    print(
        "[WARN] close strategy 'avwap_stop' is configured but the open strategy "
        "produced no usable 'avwap' value; the AVWAP exit can never fire and the "
        "position is protected only by the engine stop-loss. Verify the open "
        "strategy is an AVWAP-family strategy that emits an 'avwap' column (#1196).",
        file=sys.stderr,
    )


def rewrite_deprecated_close_ref(name: str, params: Optional[dict]) -> tuple[str, Optional[dict]]:
    name = (name or "").strip()
    resolved = canonical_close_name(name)
    if name != "tp_at_pct":
        return resolved, params
    pct = 0.03
    if params and params.get("pct") is not None:
        try:
            pct = max(float(params.get("pct", 0.03)), 0.0)
        except (TypeError, ValueError):
            pct = 0.03
    out: dict = {
        "tp_tiers": [{"profit_pct": pct, "close_fraction": 1.0}],
    }
    if params and "sl_after" in params:
        out["sl_after"] = params["sl_after"]
    return resolved, out


EDGE_STATUS_NO_EDGE = "no_edge"
ALLOW_NO_EDGE_FLAG = "--allow-no-edge"
MODE_FLAG = "--mode"
GATE_MODE_PAPER = "paper"
GATE_MODE_LIVE = "live"
GATE_MODE_MISSING = "missing"
GATE_MODE_INVALID = "invalid"


@dataclass(frozen=True)
class GateMode:
    kind: str
    detail: str = ""


@dataclass(frozen=True)
class Acknowledgement:
    value: bool
    error: str = ""


NATIVE_CLOSE_ROLE = "native_close"
RESEARCH_ROUTE_TEXT = "Hyperliquid perps check_hyperliquid.py route with a sealed shared or websocket market feed (--market-stdin)"
RESEARCH_PAPER_ONLY_HINT = "research-only: explicit paper mode only; live is refused until a separate reviewed promotion"


@dataclass(frozen=True)
class StrategyReference:
    role: str
    name: str


def parse_raw_gate_mode(tokens) -> GateMode:
    if tokens is None:
        return GateMode(GATE_MODE_MISSING)
    if not isinstance(tokens, (list, tuple)) or not all(isinstance(t, str) for t in tokens):
        return GateMode(GATE_MODE_INVALID, f"mode evidence must be a list of strings, got {tokens!r}")
    tokens = list(tokens)
    values: list[str] = []
    i = 0
    while i < len(tokens):
        token = tokens[i]
        if token == MODE_FLAG:
            if i + 1 >= len(tokens):
                return GateMode(GATE_MODE_INVALID, "dangling --mode with no value")
            values.append(tokens[i + 1])
            i += 2
            continue
        if token.startswith(MODE_FLAG + "="):
            values.append(token[len(MODE_FLAG) + 1:])
        i += 1
    if not values:
        return GateMode(GATE_MODE_MISSING)
    if len(values) > 1:
        return GateMode(GATE_MODE_INVALID, f"--mode given {len(values)} times ({values!r})")
    value = values[0]
    if value == GATE_MODE_PAPER:
        return GateMode(GATE_MODE_PAPER)
    if value == GATE_MODE_LIVE:
        return GateMode(GATE_MODE_LIVE)
    return GateMode(GATE_MODE_INVALID, f"--mode value {value!r} is not exactly 'paper' or 'live'")


def parse_allow_no_edge_tokens(tokens) -> Acknowledgement:
    hits = [
        t for t in (tokens or [])
        if isinstance(t, str) and (t == ALLOW_NO_EDGE_FLAG or t.startswith(ALLOW_NO_EDGE_FLAG + "="))
    ]
    if not hits:
        return Acknowledgement(False)
    if len(hits) > 1:
        return Acknowledgement(False, f"{ALLOW_NO_EDGE_FLAG} given {len(hits)} times")
    if hits[0] != ALLOW_NO_EDGE_FLAG:
        return Acknowledgement(False, f"{ALLOW_NO_EDGE_FLAG} takes no value, got {hits[0]!r}")
    return Acknowledgement(True)


def parse_allow_no_edge_value(slot: dict, key: str = "allow_no_edge") -> Acknowledgement:
    if key not in slot:
        return Acknowledgement(False)
    value = slot[key]
    if value is True:
        return Acknowledgement(True)
    if value is False:
        return Acknowledgement(False)
    return Acknowledgement(False, f"{key} must be a JSON boolean, got {value!r}")


def resolve_strategy_references(
    positional_strategy: str,
    open_strategy: Optional[str],
    close_strategies: Optional[str | Iterable[str]],
    get_open_strategy: Callable[[str], object],
    get_close_strategy: Callable[[str], object],
    list_open_strategies: Optional[Callable[[], Iterable[str]]] = None,
    list_close_strategies: Optional[Callable[[], Iterable[str]]] = None,
) -> list[StrategyReference]:
    open_name = (open_strategy or positional_strategy or "").strip()
    refs = [StrategyReference("open", open_name)] if open_name else []
    for name in parse_close_strategies(close_strategies):
        resolved = canonical_close_name(name)
        if resolved in _research_only_close_names():
            refs.append(StrategyReference(NATIVE_CLOSE_ROLE, resolved))
            continue
        try:
            get_close_strategy(resolved)
            continue
        except ValueError:
            pass
        try:
            get_open_strategy(resolved)
        except ValueError as exc:
            if _canonical_production_refused_entry(resolved) is not None:
                refs.append(StrategyReference("close", resolved))
                continue
            raise ValueError(
                f"Unknown close strategy: {name}. "
                f"Available close strategies: {_safe_list_strategy_names(list_close_strategies)}; "
                f"fallback open strategies: {_safe_list_strategy_names(list_open_strategies)}"
            ) from exc
        refs.append(StrategyReference("close", resolved))
    return refs


def _research_mode_text(gate_mode: GateMode) -> str:
    if gate_mode.kind == GATE_MODE_LIVE:
        return "explicit live mode"
    if gate_mode.kind == GATE_MODE_MISSING:
        return "missing mode"
    return f"invalid mode ({gate_mode.detail})"


def admit_strategy_references(
    references: Iterable[StrategyReference],
    gate_mode: GateMode,
    acknowledgement: Acknowledgement,
    get_strategy: Callable[[str], object],
    open_name: Optional[str] = None,
    research_route: bool = False,
) -> None:
    references = list(references)
    for ref in references:
        if ref.role == NATIVE_CLOSE_ROLE:
            raise ValueError(
                f"close strategy '{ref.name}' is quote-owned and research-only: only the quote coordinator runs it, "
                "and every scalar, batch and fallback check refuses it in any mode")
    if open_name is None:
        open_name = next((ref.name for ref in reversed(references) if ref.role == "open"), "")
    open_name = (open_name or "").strip()
    for ref in references:
        entry = _strategy_or_production_refused(get_strategy, ref.name)
        if not (isinstance(entry, dict) and entry.get("production_refused")):
            continue
        evidence = entry.get("edge_ref") or "unknown"
        if gate_mode.kind != GATE_MODE_PAPER:
            raise ValueError(
                f"{ref.role} strategy '{ref.name}' is production_refused (evidence {evidence}): "
                f"{_research_mode_text(gate_mode)} is refused with or without allow_no_edge; "
                f"{RESEARCH_PAPER_ONLY_HINT}")
        if entry.get("quote"):
            raise ValueError(
                f"{ref.role} strategy '{ref.name}' is production_refused and is a quote capability (evidence {evidence}): "
                "it has no scalar signal and only the admitted quote coordinator runs it, in every mode")
        if not research_route:
            raise ValueError(
                f"{ref.role} strategy '{ref.name}' is production_refused (evidence {evidence}): explicit paper "
                f"evaluation runs only on the {RESEARCH_ROUTE_TEXT}, whose sealed market payload carries its inputs")
        if ref.role == "close" and ref.name != open_name:
            raise ValueError(
                f"close strategy '{ref.name}' is production_refused (evidence {evidence}) and the open strategy is "
                f"'{open_name}': a research close evaluates only when it equals the effective open strategy, because "
                "sealed inputs attach only to the open strategy")
    for ref in references:
        entry = _strategy_or_production_refused(get_strategy, ref.name)
        if isinstance(entry, dict) and entry.get("quote"):
            raise ValueError(
                f"{ref.role} strategy '{ref.name}' is a quote capability; "
                "it has no scalar signal and only the admitted quote coordinator runs it")
        if not isinstance(entry, dict) or entry.get("edge_status") != EDGE_STATUS_NO_EDGE:
            continue
        source = entry.get("edge_source") or "unknown"
        evidence = entry.get("edge_ref") or "unknown"
        label = f"{ref.role} strategy '{ref.name}' is edge_status=no_edge (source {source}, evidence {evidence})"
        if gate_mode.kind == GATE_MODE_INVALID:
            raise ValueError(f"{label}: invalid mode input refused ({gate_mode.detail})")
        if acknowledgement.error:
            raise ValueError(f"{label}: invalid acknowledgement refused ({acknowledgement.error})")
        if gate_mode.kind == GATE_MODE_PAPER:
            continue
        if acknowledgement.value is True:
            continue
        mode_text = "explicit live mode" if gate_mode.kind == GATE_MODE_LIVE else "missing mode (treated as live)"
        raise ValueError(
            f"{label}: {mode_text} requires allow_no_edge: true on the strategy "
            f"({ALLOW_NO_EDGE_FLAG}); paper evaluation needs an explicit --mode=paper"
        )


def admit_configured_strategies(
    positional_strategy: str,
    open_strategy: Optional[str],
    close_strategies: Optional[str | Iterable[str]],
    gate_mode: GateMode,
    acknowledgement: Acknowledgement,
    get_open_strategy: Callable[[str], object],
    get_close_strategy: Callable[[str], object],
    list_open_strategies: Optional[Callable[[], Iterable[str]]] = None,
    list_close_strategies: Optional[Callable[[], Iterable[str]]] = None,
    research_route: bool = False,
) -> list[StrategyReference]:
    references = resolve_strategy_references(
        positional_strategy,
        open_strategy,
        close_strategies,
        get_open_strategy,
        get_close_strategy,
        list_open_strategies,
        list_close_strategies,
    )
    positional = (positional_strategy or "").strip()
    extra = []
    if positional and all(ref.name != positional for ref in references):
        try:
            entry = get_open_strategy(positional)
        except ValueError:
            entry = _canonical_production_refused_entry(positional)
        if isinstance(entry, dict) and entry.get("production_refused"):
            extra.append(StrategyReference("open", positional))
    open_name = (open_strategy or positional_strategy or "").strip()
    admit_strategy_references(extra + references, gate_mode, acknowledgement, get_open_strategy, open_name=open_name,
                              research_route=research_route)
    return references


def check_fixed_interval_timeframe(default_params: Optional[dict], params: Optional[dict], timeframe: str) -> None:
    from closed_bar import FIXED_DURATION_MS, FIXED_INTERVAL_PARAM
    if FIXED_INTERVAL_PARAM not in (default_params or {}):
        return
    key = str(timeframe or "").strip()
    want = FIXED_DURATION_MS.get(key)
    if not want:
        raise ValueError(
            f"{FIXED_INTERVAL_PARAM} needs a fixed-duration timeframe, got {key!r} "
            f"(supported: {', '.join(FIXED_DURATION_MS)})")
    explicit = FIXED_INTERVAL_PARAM in (params or {})
    value = (params or {})[FIXED_INTERVAL_PARAM] if explicit else default_params[FIXED_INTERVAL_PARAM]
    source = "" if explicit else "registry default "
    if isinstance(value, bool) or not isinstance(value, (int, float)) or float(value) != float(want):
        raise ValueError(
            f"{source}{FIXED_INTERVAL_PARAM}={value!r} does not match timeframe {key!r} ({want} ms); "
            f"every entry would hold on a cadence gap")


def preflight_reference_params(
    references: Iterable[StrategyReference],
    open_params: Optional[dict],
    close_params_by_name: Optional[dict[str, dict]],
    get_strategy: Callable[[str], object],
    validate_params: Callable[[str, Optional[dict]], None],
    timeframe: Optional[str] = None,
) -> None:
    open_name = next((ref.name for ref in references if ref.role == "open"), "")
    for ref in references:
        entry = get_strategy(ref.name)
        if not isinstance(entry, dict):
            continue
        has_interval = timeframe is not None and "expected_interval_ms" in (entry.get("default_params") or {})
        if entry.get("param_validator") is None and not has_interval:
            continue
        if ref.role == "open":
            params = open_params
        elif close_params_by_name and ref.name in close_params_by_name:
            params = close_params_by_name[ref.name]
        elif ref.name == open_name:
            params = open_params
        else:
            params = None
        try:
            if entry.get("param_validator") is not None:
                validate_params(ref.name, dict(params or {}))
            if has_interval:
                check_fixed_interval_timeframe(entry.get("default_params"), params, timeframe)
        except ValueError as exc:
            raise ValueError(f"{ref.role} strategy '{ref.name}' has invalid parameters: {exc}") from exc


def _last_signal(result_df: pd.DataFrame) -> int:
    if result_df.empty:
        return 0
    return normalize_signal(result_df.iloc[-1].get("signal", 0))


def _last_close_fraction(result_df: pd.DataFrame, signal: int, position_side: str) -> float:
    if not result_df.empty and "close_fraction" in result_df.columns:
        return clamp_close_fraction(result_df.iloc[-1].get("close_fraction", 0))
    return legacy_close_fraction_from_signal(signal, position_side)


def _cache_key_params(params: Optional[dict]) -> str:
    if params is None:
        return ""
    try:
        return json.dumps(params, sort_keys=True, default=str)
    except TypeError:
        return repr(sorted((str(k), repr(v)) for k, v in params.items()))


def _merge_close_params(base: Optional[dict], position_ctx: Optional[dict]) -> Optional[dict]:
    if not position_ctx:
        return base
    merged = dict(base or {})
    merged.update(position_ctx)
    return merged


def _default_market_ctx(df: pd.DataFrame) -> dict:
    if df.empty or "close" not in df.columns:
        return {}
    try:
        return {"mark_price": float(df["close"].iloc[-1])}
    except (TypeError, ValueError):
        return {}


def _is_unknown_close_strategy_error(exc: ValueError) -> bool:
    return str(exc).startswith("Unknown close strategy:")


def strip_unsupported_position_context(fn, params: dict) -> dict:
    if not params:
        return params
    sig = inspect.signature(fn)
    accepted = {
        name for name, p in sig.parameters.items()
        if name != "df" and p.kind in (
            inspect.Parameter.POSITIONAL_OR_KEYWORD,
            inspect.Parameter.KEYWORD_ONLY,
        )
    }
    return {
        key: value for key, value in params.items()
        if key in accepted or key not in POSITION_CONTEXT_PARAM_KEYS
    }


def evaluate_open_close(
    apply_strategy: Callable[[str, pd.DataFrame, Optional[dict]], pd.DataFrame],
    get_strategy: Callable[[str], object],
    df: Optional[pd.DataFrame],
    positional_strategy: str,
    open_strategy: Optional[str],
    close_strategies: Optional[Iterable[str]],
    position_side: str,
    params: Optional[dict] = None,
    position_ctx: Optional[dict] = None,
    close_evaluate: Optional[Callable[[str, dict, dict, Optional[dict]], dict]] = None,
    market_ctx: Optional[dict] = None,
    close_params_by_name: Optional[dict[str, dict]] = None,
    close_owner: Optional[str] = None,
    invert_open_signal: bool = False,
    protection_df: Optional[pd.DataFrame] = None,
    protection_params: Optional[dict] = None,
) -> OpenCloseEvaluation:
    import pandas as pd

    open_name = (open_strategy or positional_strategy).strip()
    close_names = effective_close_strategies(
        positional_strategy, open_name, close_strategies, close_owner
    )
    decision_available = df is not None
    if not decision_available and protection_df is None:
        raise ValueError("evaluate_open_close needs a decision frame or a protection frame")
    cache: dict[tuple[str, str], pd.DataFrame] = {}

    def run(name: str, run_params: Optional[dict]) -> pd.DataFrame:
        if not name:
            raise ValueError("strategy name must not be empty")
        key = (name, _cache_key_params(run_params))
        if key not in cache:
            get_strategy(name)
            cache[key] = apply_strategy(name, df, run_params)
        return cache[key]

    if decision_available:
        open_result = run(open_name, params)
        open_signal = _last_signal(open_result)
    else:
        get_strategy(open_name)
        open_result = pd.DataFrame()
        open_signal = 0
    close_evals: list[CloseEvaluation] = []
    if market_ctx is not None:
        market = market_ctx
    else:
        market = _default_market_ctx(protection_df if protection_df is not None else df)
    avwap_source = open_result
    if protection_df is not None and close_names:
        get_strategy(open_name)
        avwap_source = apply_strategy(
            open_name, protection_df, protection_params if protection_params is not None else params)
    avwap_injected = False
    if not avwap_source.empty and "avwap" in avwap_source.columns:
        try:
            avwap_value = float(avwap_source["avwap"].iloc[-1])
        except (TypeError, ValueError):
            avwap_value = float("nan")
        if avwap_value == avwap_value and avwap_value > 0:
            market = {**market, "avwap": avwap_value}
            avwap_injected = True
    if not avwap_injected and close_names_include_avwap_stop(close_names):
        warn_avwap_stop_missing_context()
    for name in close_names:
        resolved, _ = rewrite_deprecated_close_ref(name, None)
        if close_params_by_name and name in close_params_by_name:
            base_close_params = close_params_by_name[name]
        elif close_params_by_name and resolved in close_params_by_name:
            base_close_params = close_params_by_name[resolved]
        elif name == open_name or resolved == open_name:
            base_close_params = params
        else:
            base_close_params = None
        resolved, base_close_params = rewrite_deprecated_close_ref(name, base_close_params)
        if close_evaluate is not None:
            try:
                result = close_evaluate(resolved, position_ctx or {}, market, base_close_params)
                close_evals.append(CloseEvaluation(
                    strategy=resolved,
                    close_fraction=result.get("close_fraction", 0.0),
                    tier_fill_price=_positive_price(result.get("tier_fill_price")),
                    resting_fill=result["resting_fill"] if isinstance(result.get("resting_fill"), dict) else None,
                ))
                continue
            except ValueError as exc:
                if not _is_unknown_close_strategy_error(exc):
                    raise
        if not decision_available:
            close_evals.append(CloseEvaluation(strategy=resolved, close_fraction=0.0))
            continue
        close_params = _merge_close_params(base_close_params, position_ctx)
        result = run(resolved, close_params)
        signal = _last_signal(result)
        if invert_open_signal and resolved == open_name and signal:
            signal = -signal
        close_evals.append(CloseEvaluation(
            strategy=resolved,
            close_fraction=_last_close_fraction(result, signal, position_side),
        ))

    return OpenCloseEvaluation(
        open_strategy=open_name,
        close_strategies=close_names,
        open_result_df=open_result,
        open_signal=open_signal,
        close_evaluations=close_evals,
        close_owner=close_owner,
    )


def finalize_decision(
    evaluation: OpenCloseEvaluation,
    position_side: str,
    open_signal: Optional[int] = None,
    invert_open_signal: bool = False,
) -> dict:
    signal = evaluation.open_signal if open_signal is None else normalize_signal(open_signal)
    if invert_open_signal and signal:
        signal = -signal
    open_action = open_action_from_signal(signal)
    close_fraction, close_strategy = max_close_fraction(evaluation.close_evaluations)
    decision = {
        "open_strategy": evaluation.open_strategy,
        "close_strategies": evaluation.close_strategies,
        "open_action": open_action,
        "close_fraction": close_fraction,
        "close_strategy": close_strategy,
        "signal": compose_signal(open_action, close_fraction, position_side),
    }
    if invert_open_signal:
        decision["open_signal_inverted"] = True
    if evaluation.close_owner:
        decision["close_owner"] = evaluation.close_owner
    best = best_close_evaluation(evaluation.close_evaluations)
    if best is not None and best.tier_fill_price > 0:
        decision["close_tier_fill_price"] = best.tier_fill_price
    resting_fill = best.resting_fill if best is not None and best.resting_fill is not None else None
    if resting_fill is None:
        resting_fill = next((e.resting_fill for e in evaluation.close_evaluations if e.resting_fill is not None), None)
    if resting_fill is not None:
        decision["close_resting_fill"] = resting_fill
    return decision
