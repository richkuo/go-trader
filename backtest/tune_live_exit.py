#!/usr/bin/env python3
from __future__ import annotations

import copy
import json
import math
import os
import subprocess
import sys
from typing import Optional

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.abspath(os.path.join(_THIS_DIR, ".."))
for _p in (_THIS_DIR, os.path.join(_REPO, "shared_tools"),
           os.path.join(_REPO, "shared_strategies", "close")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

EXIT_FAMILIES = ("tiered_tp_atr", "tiered_tp_atr_live", "tiered_tp_atr_regime", "trailing_tp_ratchet")
EXIT_OWNER_KEYS = ("stop_loss_atr_mult", "trailing_stop_atr_mult")
EXIT_SCALE_FACTORS = (0.75, 1.0, 1.25, 1.5)
EXIT_GRID_KEYS = {"close_strategy"} | set(EXIT_OWNER_KEYS)
EXECUTION_CONTEXT_SCHEMA = "tune_live_execution_context/v1"
EVIDENCE_BASELINE_SCHEMA = "tune_live_exit_baseline/v1"
VALIDATOR_CAPABILITY = "go-trader-capability:tuning-validate-v1"
VALIDATOR_ENV = "GO_TRADER_SCHEDULER_BIN"
VALIDATOR_TIMEOUT_S = 180

BASELINE_STRATEGY_FIELDS = (
    "id", "type", "platform", "symbol", "timeframe", "args", "open_strategy", "close_strategy",
    "close_strategies", "direction", "allow_shorts", "invert_signal", "allowed_regimes",
    "regime_gate_on_failure", "regime_gate_window", "regime_atr_window", "regime_directional_window",
    "regime_directional_policy", "regime_window_divergence", "regime_profile_allocation",
    "regime_side", "allow_uncertified_regime_side", "hurst_gate", "htf_filter",
    "closed_bar_decisions", "resting_tp_trade_through", "atr_method", "leverage", "sizing_leverage",
    "margin_per_trade_usd", "margin_mode", "risk_per_trade_pct", "capital", "capital_pct",
    "initial_capital", "max_drawdown_pct", "stop_loss_atr_mult", "trailing_stop_atr_mult",
    "stop_loss_pct", "stop_loss_margin_pct", "trailing_stop_pct", "stop_loss_atr_mult_regime",
    "trailing_stop_atr_mult_regime", "atr_regime_stop_loss", "atr_regime_trailing_stop",
    "trailing_stop_min_move_pct", "allow_scale_in", "scale_in", "hedge",
)
BASELINE_PEER_FIELDS = (
    "id", "type", "platform", "args", "open_strategy", "close_strategy", "close_strategies",
    "capital", "capital_pct", "initial_capital", "margin_per_trade_usd", "risk_per_trade_pct",
    "stop_loss_atr_mult", "trailing_stop_atr_mult", "stop_loss_pct", "stop_loss_margin_pct",
    "trailing_stop_pct", "stop_loss_atr_mult_regime", "trailing_stop_atr_mult_regime",
)
BASELINE_ROOT_FIELDS = ("regime", "atr_method", "default_stop_loss_atr_mult", "user_close_defaults",
                        "config_version")
BASELINE_USER_DEFAULT_FIELDS = ("close", "regime_atr", "close_profiles")


def _finite_positive(value) -> bool:
    return (isinstance(value, (int, float)) and not isinstance(value, bool)
            and math.isfinite(float(value)) and float(value) > 0)


def _numbers_as_float(value):
    if isinstance(value, bool) or value is None or isinstance(value, str):
        return value
    if isinstance(value, (int, float)):
        return float(value)
    if isinstance(value, dict):
        return {str(k): _numbers_as_float(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [_numbers_as_float(v) for v in value]
    return value


def canonical(value) -> str:
    return json.dumps(_numbers_as_float(value), sort_keys=True, separators=(",", ":"), default=str)


def _field(container: dict, key: str) -> dict:
    present = isinstance(container, dict) and key in container
    return {"present": present, "value": copy.deepcopy(container[key]) if present else None}


def capture_evidence_baseline(raw_cfg: dict, strategy_id: str, capital: Optional[float],
                              schema: str = EVIDENCE_BASELINE_SCHEMA) -> dict:
    strategies = [s for s in (raw_cfg.get("strategies") or []) if isinstance(s, dict)]
    sc = next(s for s in strategies if s.get("id") == strategy_id)
    user_defaults = raw_cfg.get("user_defaults")
    platforms = raw_cfg.get("platforms") if isinstance(raw_cfg.get("platforms"), dict) else {}
    platform_risk = {}
    for name in sorted(platforms):
        block = platforms.get(name)
        risk = block.get("risk") if isinstance(block, dict) else None
        platform_risk[name] = _field(risk if isinstance(risk, dict) else {}, "max_drawdown_pct")
    return {
        "schema": schema,
        "comparison": {
            "presence": "every field carries present; an absent field and an explicit null differ",
            "arrays": "ordered",
            "objects": "key order is immaterial",
            "excluded": ["paused", "credential-bearing fields"],
        },
        "captured": "raw config bytes before key normalization, regime span conversion and default injection",
        "strategy_id": strategy_id,
        "strategy": {k: _field(sc, k) for k in BASELINE_STRATEGY_FIELDS},
        "root": {k: _field(raw_cfg, k) for k in BASELINE_ROOT_FIELDS},
        "user_defaults": {
            "present": isinstance(raw_cfg, dict) and "user_defaults" in raw_cfg,
            "fields": {k: _field(user_defaults if isinstance(user_defaults, dict) else {}, k)
                       for k in BASELINE_USER_DEFAULT_FIELDS},
        },
        "platform_risk": platform_risk,
        "peers": [{k: _field(p, k) for k in BASELINE_PEER_FIELDS}
                  for p in strategies if p.get("id") != strategy_id],
        "run_capital": capital,
    }


def authored_refusal(sc: dict) -> Optional[str]:
    if sc.get("htf_filter") not in (None, False):
        return "unsupported_htf_filter"
    hurst = sc.get("hurst_gate")
    if hurst is not None and not (isinstance(hurst, dict) and not hurst.get("enabled")):
        return "unsupported_hurst_gate"
    hedge = sc.get("hedge")
    if hedge is not None and not (isinstance(hedge, dict) and not hedge.get("enabled")):
        return "unsupported_hedge"
    single = sc.get("close_strategy")
    named = isinstance(single, dict) and bool(single.get("name"))
    legacy = sc.get("close_strategies")
    if not named and isinstance(legacy, list) and len(legacy) > 1:
        return "unsupported_multi_close"
    return None


def authored_exit_refusal(sc: dict) -> Optional[str]:
    ref = sc.get("close_strategy")
    if not (isinstance(ref, dict) and ref.get("name")):
        legacy = sc.get("close_strategies")
        ref = legacy[0] if isinstance(legacy, list) and len(legacy) == 1 and isinstance(legacy[0], dict) else None
    if ref is None:
        return None
    name = str(ref.get("name") or "").strip().lower()
    if name and name not in EXIT_FAMILIES:
        return f"unsupported_exit_family:{name}"
    if name == "trailing_tp_ratchet" and _finite_positive(sc.get("stop_loss_atr_mult")):
        return "unsupported_stop:stop_loss_atr_mult"
    return None


OTHER_STOP_OWNER_KEYS = ("stop_loss_pct", "stop_loss_margin_pct", "trailing_stop_pct",
                         "stop_loss_atr_mult_regime", "trailing_stop_atr_mult_regime")


def incumbent_owner(resolution: dict) -> tuple:
    owners = [(k, resolution.get(k)) for k in EXIT_OWNER_KEYS if resolution.get(k) not in (None, 0, 0.0)]
    if len(owners) != 1:
        return None, None
    key, value = owners[0]
    if not _finite_positive(value):
        return key, None
    return key, float(value)


def _unified_regime_close(ref: dict) -> bool:
    params = ref.get("params") if isinstance(ref.get("params"), dict) else {}
    return "trend_regime" in params


def exit_refusal(sc: dict, resolution: dict, timeframe: str, datasets: list,
                 funding_mode: str) -> Optional[str]:
    from run_backtest import live_strategy_platform
    platform = live_strategy_platform(sc)
    stype = str(sc.get("type") or "")
    if platform != "hyperliquid" or stype != "perps":
        return f"unsupported_exit_venue:{platform}/{stype or 'unknown'}"
    if funding_mode != "charge":
        return f"unsupported_funding_mode:{funding_mode}"
    refs = resolution.get("close_strategies") or []
    if len(refs) != 1:
        return "unsupported_multi_close" if len(refs) > 1 else "unsupported_exit_family:none"
    ref = refs[0]
    name = str(ref.get("name") or "").strip().lower()
    if name not in EXIT_FAMILIES:
        return f"unsupported_exit_family:{name}"
    if _unified_regime_close(ref):
        return f"unsupported_exit_family:{name}_unified_regime"
    params = ref.get("params") if isinstance(ref.get("params"), dict) else {}
    if name == "tiered_tp_atr_regime" and params.get("tp_tiers") is None:
        return "unsupported_exit_family:tiered_tp_atr_regime_defaults"
    for other in OTHER_STOP_OWNER_KEYS:
        if resolution.get(other) not in (None, 0, 0.0, {}):
            return f"unsupported_stop:{other}"
    key, value = incumbent_owner(resolution)
    if key is None:
        present = [k for k in EXIT_OWNER_KEYS if resolution.get(k) not in (None, 0, 0.0)]
        return "unsupported_stop:" + ("+".join(present) if present else "none")
    if value is None:
        return f"unsupported_stop:{key}"
    if name == "trailing_tp_ratchet" and key != "trailing_stop_atr_mult":
        return f"unsupported_stop:{key}"
    if sc.get("resting_tp_trade_through") is True:
        return "unsupported_resting_tp_trade_through"
    if sc.get("closed_bar_decisions") is True and resolution.get("regime_enabled"):
        return "unsupported_closed_bar_decisions"
    sizing = resolution.get("perps_sizing") or {}
    if sizing.get("budget_source") == "shared_wallet_pool" or sizing.get("pool_evidence") == "unverified":
        return "unsupported_pool_sizing"
    if resolution.get("regime_enabled"):
        for ds in datasets or []:
            tf = str(ds).rsplit(":", 1)[-1].strip().lower()
            if tf != str(timeframe).strip().lower():
                return f"unsupported_dataset_timeframe:{ds}"
    return None


def family_default_tiers(name: str):
    if name in ("tiered_tp_atr", "tiered_tp_atr_live"):
        from tiered_tp_atr import DEFAULT_TIERS
        return [dict(t) for t in DEFAULT_TIERS]
    if name == "trailing_tp_ratchet":
        from trailing_tp_ratchet import DEFAULT_RATCHET_TIERS
        return [dict(t) for t in DEFAULT_RATCHET_TIERS]
    return None


def materialize_close(ref: dict) -> dict:
    name = str(ref.get("name") or "").strip()
    params = copy.deepcopy(ref.get("params") if isinstance(ref.get("params"), dict) else {})
    params.pop("use_defaults", None)
    if params.get("tp_tiers") is None:
        tiers = family_default_tiers(name)
        if tiers is None:
            raise ValueError(f"{name}: the resolved ladder has no explicit tiers to materialize")
        params["tp_tiers"] = tiers
    return {"name": name, "params": params}


def scale_atr_multiples(node, factor: float):
    if isinstance(node, dict):
        out = {}
        for k, v in node.items():
            if k == "atr_multiple" and isinstance(v, (int, float)) and not isinstance(v, bool):
                out[k] = round(float(v) * factor, 10)
            else:
                out[k] = scale_atr_multiples(v, factor)
        return out
    if isinstance(node, list):
        return [scale_atr_multiples(v, factor) for v in node]
    return copy.deepcopy(node)


def make_stack(close: dict, key: str, value: float, *, source: str,
               ladder_factor=None, stop_factor=None) -> dict:
    return {"close_strategy": close, "stop_key": key, "stop_value": float(value),
            "source": source, "ladder_factor": ladder_factor, "stop_factor": stop_factor}


def stack_spec(stack: dict) -> dict:
    return {"close_strategy": stack["close_strategy"], stack["stop_key"]: stack["stop_value"]}


def stack_identity(stack: dict) -> str:
    return canonical(stack_spec(stack))


def stack_label(stack: dict) -> str:
    from optimizer import close_stack_label
    try:
        return close_stack_label({"close_strategies": [stack["close_strategy"]],
                                  stack["stop_key"]: stack["stop_value"]})
    except (TypeError, ValueError):
        tiers = (stack["close_strategy"].get("params") or {}).get("tp_tiers") or []
        short = "sl_atr" if stack["stop_key"] == "stop_loss_atr_mult" else "trail_atr"
        scale = f" x{stack['ladder_factor']:g}" if stack.get("ladder_factor") is not None else ""
        return (f"{stack['close_strategy']['name']}[{len(tiers)} regime-keyed tiers{scale}] "
                f"{short}={stack['stop_value']:g}")


def engine_stack(stack: dict) -> dict:
    out = {"close_strategies": [stack["close_strategy"]],
           "stop_loss_atr_mult": None, "trailing_stop_atr_mult": None}
    out[stack["stop_key"]] = stack["stop_value"]
    out["label"] = stack_label(stack)
    return out


def default_grid(incumbent: dict) -> list:
    out = []
    for lf in EXIT_SCALE_FACTORS:
        close = copy.deepcopy(incumbent["close_strategy"])
        close["params"]["tp_tiers"] = scale_atr_multiples(close["params"]["tp_tiers"], lf)
        for sf in EXIT_SCALE_FACTORS:
            value = round(incumbent["stop_value"] * sf, 10)
            out.append(make_stack(copy.deepcopy(close), incumbent["stop_key"], value,
                                  source="default_grid", ladder_factor=lf, stop_factor=sf))
    return out


def parse_exit_grid(entries, incumbent: dict) -> list:
    if not isinstance(entries, list) or not entries:
        raise ValueError("exit_grid must be a non-empty list of {close_strategy, <stop key>} objects")
    out = []
    for i, entry in enumerate(entries):
        ctx = f"exit_grid[{i}]"
        if not isinstance(entry, dict):
            raise ValueError(f"{ctx} must be an object")
        unknown = sorted(set(entry) - EXIT_GRID_KEYS)
        if unknown:
            raise ValueError(f"{ctx} has unknown keys {unknown}; allowed: {sorted(EXIT_GRID_KEYS)}")
        close = entry.get("close_strategy")
        if not isinstance(close, dict) or not str(close.get("name") or "").strip():
            raise ValueError(f"{ctx}.close_strategy needs a name")
        if close.get("params") is not None and not isinstance(close.get("params"), dict):
            raise ValueError(f"{ctx}.close_strategy.params must be an object")
        stops = [k for k in EXIT_OWNER_KEYS if k in entry]
        if stops != [incumbent["stop_key"]]:
            raise ValueError(f"{ctx} must set exactly the incumbent stop owner "
                             f"{incumbent['stop_key']!r} (got {stops})")
        value = entry[incumbent["stop_key"]]
        if not _finite_positive(value):
            raise ValueError(f"{ctx}.{incumbent['stop_key']} must be a finite positive number")
        out.append({"entry": {"close_strategy": copy.deepcopy(close), "value": float(value)},
                    "source": ctx})
    return out


def normalize_grid_entry(item: dict, incumbent: dict) -> dict:
    close = item["entry"]["close_strategy"]
    name = str(close.get("name") or "").strip().lower()
    if name not in EXIT_FAMILIES:
        raise ValueError(f"unsupported_exit_family:{name}")
    if name == "trailing_tp_ratchet" and incumbent["stop_key"] != "trailing_stop_atr_mult":
        raise ValueError(f"unsupported_stop:{incumbent['stop_key']}")
    if _unified_regime_close(close):
        raise ValueError(f"unsupported_exit_family:{name}_unified_regime")
    materialized = materialize_close({"name": name, "params": close.get("params") or {}})
    return make_stack(materialized, incumbent["stop_key"], item["entry"]["value"], source=item["source"])


def apply_patch(raw_cfg: dict, strategy_id: str, stack: dict) -> dict:
    out = copy.deepcopy(raw_cfg)
    for sc in out.get("strategies") or []:
        if isinstance(sc, dict) and sc.get("id") == strategy_id:
            sc.pop("close_strategies", None)
            sc["close_strategy"] = copy.deepcopy(stack["close_strategy"])
            for key in EXIT_OWNER_KEYS:
                sc.pop(key, None)
            sc[stack["stop_key"]] = stack["stop_value"]
            return out
    raise ValueError(f"no strategy with id={strategy_id!r}")


def python_patch_check(raw_cfg: dict, label: str, strategy_id: str, stack: dict) -> Optional[str]:
    from backtester import CloseCapabilityError
    from run_backtest import load_strategy_config_data
    try:
        patched = apply_patch(raw_cfg, strategy_id, stack)
        res = load_strategy_config_data(patched, label, strategy_id, inject_user_defaults=True)
    except CloseCapabilityError as exc:
        return f"config_rule:{exc}"
    except ValueError as exc:
        return f"config_rule:{exc}"
    if canonical(res.get("close_strategies")) != canonical([stack["close_strategy"]]):
        return "effective_close_mismatch"
    key, value = incumbent_owner(res)
    if key != stack["stop_key"] or value != stack["stop_value"]:
        return "effective_stop_mismatch"
    return None


def engine_context(stack: dict, incumbent_stops: dict, resolution: dict) -> tuple:
    from backtester import CloseCapabilityError
    from exit_policy_ab import replay_capability, resolve_candidate_stop_policy
    selection = {stack["stop_key"]: stack["stop_value"]}
    refs = [stack["close_strategy"]]
    mode = resolution.get("comparison_mode")
    try:
        stops, owner = resolve_candidate_stop_policy(refs, selection, incumbent_stops, mode,
                                                     resolution.get("regime_windows_spec"))
    except CloseCapabilityError as exc:
        return None, None, f"engine_capability:{exc}"
    replay = replay_capability(refs, mode, selection)
    if replay["refusal"] is not None:
        return None, None, f"replay_capability:{replay['refusal'].get('reason_code')}"
    if not replay["replayable"]:
        return None, None, "replay_capability:not_replayable"
    ctx = {k: v for k, v in stops.items()}
    ctx["stop_loss_atr_mult"] = stack["stop_value"] if stack["stop_key"] == "stop_loss_atr_mult" else None
    ctx["trailing_stop_atr_mult"] = stack["stop_value"] if stack["stop_key"] == "trailing_stop_atr_mult" else None
    if resolution.get("perps_sizing") is not None:
        ctx["perps_sizing"] = copy.deepcopy(resolution["perps_sizing"])
    return ctx, owner, None


def resolve_validator(explicit: Optional[str], capability: str = VALIDATOR_CAPABILITY) -> tuple:
    path = explicit or os.environ.get(VALIDATOR_ENV) or os.path.join(_REPO, "go-trader")
    path = os.path.abspath(path)
    if not os.path.isfile(path) or not os.access(path, os.X_OK):
        return None, f"validator_unavailable:no executable scheduler binary at {path}"
    try:
        proc = subprocess.run([path, "version", "--json"], capture_output=True, text=True,
                              timeout=60, cwd=_REPO, env=worker_env())
        doc = json.loads(proc.stdout or "{}")
    except (OSError, subprocess.TimeoutExpired, ValueError) as exc:
        return None, f"validator_unavailable:{type(exc).__name__}"
    if proc.returncode != 0 or capability not in (doc.get("capabilities") or []):
        return None, f"validator_unavailable:{path} does not report {capability}"
    return {"path": path, "version": doc.get("version"), "source_commit": doc.get("source_commit")}, None


_CREDENTIAL_ENV_MARKERS = ("TOKEN", "SECRET", "PASSWORD", "PASSPHRASE", "PRIVATE", "API_KEY",
                           "WEBHOOK", "CREDENTIAL", "MNEMONIC", "SESSION")


def worker_env() -> dict:
    return {k: v for k, v in os.environ.items()
            if not any(m in k.upper() for m in _CREDENTIAL_ENV_MARKERS)}


def go_validate(validator: dict, raw_cfg: dict, strategy_id: str, private_dir: str,
                name: str) -> dict:
    import tempfile
    fd, path = tempfile.mkstemp(prefix=f"validate-{name}-", suffix=".json", dir=private_dir)
    try:
        with os.fdopen(fd, "w") as fh:
            json.dump(raw_cfg, fh)
        try:
            proc = subprocess.run([validator["path"], "tuning-validate", "--config", path,
                                   "--strategy", strategy_id],
                                  capture_output=True, text=True, timeout=VALIDATOR_TIMEOUT_S,
                                  cwd=_REPO, env=worker_env())
        except (OSError, subprocess.TimeoutExpired) as exc:
            return {"ok": False, "inconclusive": True, "error": f"{type(exc).__name__}"}
    finally:
        try:
            os.unlink(path)
        except FileNotFoundError:
            pass
    lines = [ln for ln in (proc.stdout or "").splitlines() if ln.strip()]
    try:
        doc = json.loads(lines[-1]) if lines else None
    except ValueError:
        doc = None
    if not isinstance(doc, dict) or doc.get("schema") != "tuning_validate/v1":
        return {"ok": False, "inconclusive": True, "error": f"no validator report (exit {proc.returncode})"}
    if proc.returncode != 0 or not doc.get("ok"):
        return {"ok": False, "inconclusive": False, "error": str(doc.get("error") or f"exit {proc.returncode}")}
    return {"ok": True, "report": doc}


def go_effective(report: dict) -> tuple:
    stop = report.get("stop") or {}
    owners = {k: stop.get(k) for k in ("stop_loss_atr_mult", "trailing_stop_atr_mult", "stop_loss_pct",
                                       "stop_loss_margin_pct", "trailing_stop_pct")
              if stop.get(k) not in (None, 0, 0.0)}
    regime = bool(stop.get("stop_loss_atr_mult_regime") or stop.get("trailing_stop_atr_mult_regime")
                  or stop.get("unified_regime_close"))
    return report.get("close_strategy"), owners, regime


def go_matches_stack(report: dict, stack: dict) -> Optional[str]:
    close, owners, regime = go_effective(report)
    if regime:
        return "go_effective_owner_mismatch:regime"
    if canonical(owners) != canonical({stack["stop_key"]: stack["stop_value"]}):
        return f"go_effective_owner_mismatch:{sorted(owners)}"
    if close is None or canonical(close) != canonical(stack["close_strategy"]):
        return "go_effective_close_mismatch"
    return None


def go_matches_incumbent(report: dict, incumbent: dict) -> Optional[str]:
    close, owners, regime = go_effective(report)
    if regime:
        return "go_incumbent_owner_mismatch:regime"
    if canonical(owners) != canonical({incumbent["stop_key"]: incumbent["stop_value"]}):
        return f"go_incumbent_owner_mismatch:{sorted(owners)}"
    if close is None:
        return "go_incumbent_close_mismatch:none"
    try:
        materialized = materialize_close(close)
    except ValueError as exc:
        return f"go_incumbent_close_mismatch:{exc}"
    if canonical(materialized) != canonical(incumbent["close_strategy"]):
        return "go_incumbent_close_mismatch"
    return None


def ladder_provenance(raw_cfg: dict, strategy_id: str, label: str) -> dict:
    from run_backtest import resolve_raw_config_stops, _effective_user_close_defaults, _user_close_default_entry
    sc = next(s for s in raw_cfg.get("strategies") or [] if isinstance(s, dict) and s.get("id") == strategy_id)
    ref = sc.get("close_strategy") if isinstance(sc.get("close_strategy"), dict) else None
    if ref is None and isinstance(sc.get("close_strategies"), list) and sc["close_strategies"]:
        ref = sc["close_strategies"][0]
    params = (ref or {}).get("params") if isinstance((ref or {}).get("params"), dict) else {}
    if "tp_tiers" in params:
        return {"source": "explicit"}
    try:
        stops = resolve_raw_config_stops(raw_cfg, strategy_id, label)
    except ValueError:
        stops = {}
    profile = stops.get("close_profile") or {}
    field = (profile.get("fields") or {}).get("tp_tiers") or {}
    if field.get("source") == "close_profile":
        return {"source": "close_profile", "profile": field.get("profile")}
    entry = _user_close_default_entry(_effective_user_close_defaults(copy.deepcopy(raw_cfg)),
                                      str((ref or {}).get("name") or ""))
    if isinstance(entry, dict) and entry.get("tp_tiers"):
        return {"source": "user_defaults.close"}
    return {"source": "system_default"}


def stop_provenance(raw_cfg: dict, strategy_id: str, key: str) -> dict:
    sc = next(s for s in raw_cfg.get("strategies") or [] if isinstance(s, dict) and s.get("id") == strategy_id)
    if key in sc:
        return {"source": "explicit"}
    if "default_stop_loss_atr_mult" in raw_cfg:
        return {"source": "default_stop_loss_atr_mult"}
    return {"source": "system_default"}


def build_exit_patch(strategy_id: str, raw_cfg: dict, incumbent: dict, stack: dict,
                     provenance: dict) -> dict:
    sc = next(s for s in raw_cfg.get("strategies") or [] if isinstance(s, dict) and s.get("id") == strategy_id)
    changes = {}
    authored_close = sc.get("close_strategy") if "close_strategy" in sc else None
    if canonical(authored_close) != canonical(stack["close_strategy"]):
        changes["close_strategy"] = {"from": copy.deepcopy(authored_close), "to": copy.deepcopy(stack["close_strategy"]),
                                     "effective_from": copy.deepcopy(incumbent["close_strategy"])}
    if "close_strategies" in sc:
        changes["close_strategies"] = {"from": copy.deepcopy(sc["close_strategies"]), "to": "<removed>"}
    key = stack["stop_key"]
    if sc.get(key) != stack["stop_value"] or key not in sc:
        changes[key] = {"from": sc.get(key) if key in sc else "<absent>", "to": stack["stop_value"],
                        "effective_from": incumbent["stop_value"]}
    made_explicit = []
    if provenance["ladder"]["source"] != "explicit":
        made_explicit.append({"field": "close_strategy.params.tp_tiers",
                              "inherited_from": provenance["ladder"]})
    authored_params = (authored_close or {}).get("params") if isinstance(authored_close, dict) else None
    if isinstance(authored_params, dict) and authored_params.get("use_defaults") is True:
        made_explicit.append({"field": "close_strategy.params.use_defaults", "inherited_from": "removed"})
    if provenance["stop"]["source"] != "explicit":
        made_explicit.append({"field": key, "inherited_from": provenance["stop"]})
    return {
        "strategy_id": strategy_id,
        "exit": stack_spec(copy.deepcopy(stack)),
        "field_changes": changes,
        "provenance": copy.deepcopy(provenance),
        "made_explicit": made_explicit,
    }


def regime_lookback(resolution: dict) -> int:
    best = int(resolution.get("regime_period") or 0) if resolution.get("regime_enabled") else 0
    spec = resolution.get("regime_windows_spec") or {}
    if resolution.get("regime_enabled") and isinstance(spec, dict):
        for value in spec.values():
            if isinstance(value, dict) and isinstance(value.get("period"), int):
                best = max(best, int(value["period"]))
    return best


def completeness(entry: dict, windows: list, datasets: list, identity: dict) -> list:
    reasons = []
    evidence = (entry.get("evidence") or {}).get("m6") or {}
    if evidence.get("status") != "ok":
        return [f"worker_status:{evidence.get('status')}"]
    got = evidence.get("identity") or {}
    for key, want in identity.items():
        if canonical(got.get(key)) != canonical(want):
            reasons.append(f"identity_mismatch:{key}")
    data = evidence.get("data") or {}
    extra_windows = sorted(set(data) - set(windows))
    if extra_windows:
        reasons.append(f"unexpected_windows:{extra_windows}")
    for w in windows:
        cells = (data.get(w) or {}).get("cells")
        if cells is None:
            reasons.append(f"missing_window:{w}")
            continue
        seen = {}
        for cell in cells:
            seen.setdefault(cell.get("dataset"), []).append(cell)
        for ds in sorted(set(seen) - set(datasets)):
            reasons.append(f"unexpected_cell:{w}:{ds}")
        for ds in datasets:
            rows = seen.get(ds) or []
            if not rows:
                reasons.append(f"missing_cell:{w}:{ds}")
                continue
            if len(rows) > 1:
                reasons.append(f"duplicate_cell:{w}:{ds}")
                continue
            cell = rows[0]
            p = cell.get("p")
            if not (isinstance(p, (int, float)) and not isinstance(p, bool) and math.isfinite(float(p))):
                reasons.append(f"missing_p_value:{w}:{ds}")
            if not (isinstance(cell.get("n"), int) and cell["n"] > 0):
                reasons.append(f"no_paired_sample:{w}:{ds}")
            ev = cell.get("evidence") or {}
            if cell.get("funding_incomplete") or ev.get("source") != "pinned" \
                    or not (ev.get("funding") or {}).get("complete"):
                reasons.append(f"funding_unproven:{w}:{ds}")
    return reasons
