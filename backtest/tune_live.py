#!/usr/bin/env python3
from __future__ import annotations

import argparse
import copy
import hashlib
import itertools
import json
import os
import re
import shlex
import shutil
import sys
import tempfile
import time
import uuid
from typing import Optional

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.abspath(os.path.join(_THIS_DIR, ".."))
for _p in (_THIS_DIR, os.path.join(_REPO, "shared_tools")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

import auto_suggest
import tune_evidence as te
import tune_live_exit as tx
import tune_live_gate as tg
import tune_improvement as ti
from data_fetcher import load_cached_data
from eval_windows import WINDOWS as M1_WINDOWS, PLATFORM as DATA_PLATFORM, FEE_PLATFORM, dataset_key
from backtester import CloseCapabilityError
from optimizer import DEFAULT_PARAM_RANGES, generate_param_grid, walk_forward_optimize
from registry_loader import load_registry, registry_for_strategy_type
from strategy_engine import EngineUnavailable, MixedEngines, add_engine_arguments, engine_identity, engines_for, go_engine, use_engine
from run_backtest import (
    FUNDING_COLUMN_STRATEGIES,
    _attach_funding_if_needed,
    live_stop_kwargs,
    load_strategy_config_data,
    stop_context_to_json,
)

SCHEMA_VERSION = 4
ISSUE = 1338
EXIT_ISSUE = 2188
GATE_ISSUE = tg.GATE_ISSUE

DIMENSIONS = ("open", "exit", "gate")
RESERVED_DIMENSIONS = ()
OVERRIDE_KEYS = ("params", "freeze", "dimension", "exit_grid", "gate", "gate_grid")
SAFE_ARTIFACT_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}")

DEFAULT_SINCE = "2019-01-01"
DEFAULT_STAGE2_WINDOWS = ["is", "oos"]
DEFAULT_ALPHA = 0.05
DEFAULT_SPLITS = 5
DEFAULT_CAPITAL = 1000.0
DEFAULT_METRIC = "sharpe_ratio"
MIN_STAGE1_BARS = 50 * DEFAULT_SPLITS
DEFAULT_MAX_CANDIDATES = 64
EXECUTION_CONTEXT_FILE = "execution_context.json"

STAGE2_HARNESSES = ["m1_noise", "m1", "m3", "m5"]

FOOTER = ("Suggest-only. tune_live never wrote a config, a live default, or a "
          "PR — every ranked patch is a proposal a human must promote.")

_PRODUCTIVE_STATUSES = frozenset({"ranked", "dry_run"})
_BENIGN_SKIP_STATUSES = frozenset({"unsupported", "no_viable_alternatives"})

_UNSUPPORTED_STOP_OWNERS = (
    "stop_loss_atr_mult_regime", "trailing_stop_atr_mult_regime",
    "stop_loss_pct", "trailing_stop_pct", "stop_loss_margin_pct",
)


def _is_number(v) -> bool:
    return isinstance(v, (int, float)) and not isinstance(v, bool)


def coerce_scalar(raw: str):
    s = str(raw).strip()
    try:
        return int(s)
    except ValueError:
        pass
    try:
        return float(s)
    except ValueError:
        pass
    low = s.lower()
    if low in ("true", "false"):
        return low == "true"
    return s


def perturb_numeric(value, step_frac: float, n_steps: int) -> list:
    if not _is_number(value) or value == 0 or n_steps <= 0 or step_frac <= 0:
        return []
    out = []
    if isinstance(value, int):
        step = max(1, round(abs(value) * step_frac))
        for k in range(1, n_steps + 1):
            out.append(value - k * step)
            out.append(value + k * step)
    else:
        for k in range(1, n_steps + 1):
            out.append(round(value * (1 - k * step_frac), 6))
            out.append(round(value * (1 + k * step_frac), 6))
    return out


def param_neighborhood(live_value, default_range, step_frac: float,
                       n_steps: int) -> list:
    vals = [live_value]
    if default_range:
        vals.extend(default_range)
    vals.extend(perturb_numeric(live_value, step_frac, n_steps))
    uniq = list(dict.fromkeys(vals))
    if all(_is_number(v) for v in uniq):
        uniq = sorted(uniq)
    return uniq


def effective_params(config_params: dict, default_params: dict) -> dict:
    return {p: config_params.get(p, dv) for p, dv in default_params.items()}


def build_search_grid(eff_params: dict, default_row: dict, override_grids: dict,
                      frozen: set, step_frac: float, n_steps: int,
                      value_ok) -> dict:
    searched = (set(default_row) | set(override_grids)) - set(frozen)
    grid = {}
    for param, eff_val in eff_params.items():
        if param in override_grids:
            grid[param] = list(override_grids[param])
        elif param in searched:
            vals = param_neighborhood(eff_val, default_row.get(param),
                                      step_frac, n_steps)
            kept = [v for v in vals if v == eff_val or value_ok(param, v)]
            grid[param] = kept or [eff_val]
        else:
            grid[param] = [eff_val]
    return grid


def grid_size(grid: dict) -> int:
    n = 1
    for values in grid.values():
        n *= max(1, len(values))
    return n


def parse_cli_param_grids(param_args: list) -> dict:
    out = {}
    for raw in param_args or []:
        if "=" not in raw:
            raise ValueError(
                f"--param must be name=v1,v2,... (got {raw!r})")
        name, _, csv = raw.partition("=")
        name = name.strip()
        values = [coerce_scalar(v) for v in csv.split(",") if v.strip() != ""]
        if not name or not values:
            raise ValueError(
                f"--param {raw!r} needs a name and at least one value")
        out[name] = values
    return out


def resolve_overrides(strategy_id: str, cli_param_grids: dict,
                      overrides_map: dict, known_params: set,
                      check_value) -> tuple:
    entry = dict((overrides_map or {}).get(strategy_id) or {})
    file_params = dict(entry.get("params") or {})
    frozen = set(entry.get("freeze") or [])

    override_grids = {}
    for param, values in {**file_params, **cli_param_grids}.items():
        if param not in known_params:
            raise ValueError(
                f"{strategy_id}: override for unknown param {param!r} "
                f"(known: {sorted(known_params)})")
        if not isinstance(values, list) or not values:
            raise ValueError(
                f"{strategy_id}: override {param!r} must be a non-empty list "
                f"of values")
        for v in values:
            check_value(param, v)
        override_grids[param] = list(values)

    bad_frozen = frozen - known_params
    if bad_frozen:
        raise ValueError(
            f"{strategy_id}: freeze names unknown params {sorted(bad_frozen)} "
            f"(known: {sorted(known_params)})")
    both = frozen & set(override_grids)
    if both:
        raise ValueError(
            f"{strategy_id}: params {sorted(both)} are both overridden and "
            f"frozen — a frozen param is pinned to its live value and cannot "
            f"also carry an override grid")
    return override_grids, frozen


def earliest_stage2_start(stage2_windows: list, windows_table: dict) -> str:
    starts = []
    for w in stage2_windows:
        if w not in windows_table:
            raise ValueError(
                f"unknown stage-2 window {w!r}; known: {list(windows_table)}")
        starts.append(windows_table[w][0])
    if not starts:
        raise ValueError("no stage-2 windows configured")
    return min(starts)


def param_changes(candidate_params: dict, baseline_eff: dict) -> dict:
    return {p: v for p, v in candidate_params.items()
            if baseline_eff.get(p) != v}


def build_patch(strategy_id: str, open_name: str, candidate_params: dict,
                baseline_eff: dict) -> dict:
    return {
        "strategy_id": strategy_id,
        "open_strategy": {"name": open_name, "params": dict(candidate_params)},
        "param_changes": param_changes(candidate_params, baseline_eff),
    }


def build_candidate(open_name: str, params: dict, resolution: dict) -> dict:
    cand = {
        "name": open_name,
        "params": dict(params),
        "type": resolution.get("strategy_type") or "perps",
        "direction": resolution.get("direction") or "long",
    }
    if resolution.get("close_strategies"):
        cand["close_strategies"] = copy.deepcopy(resolution["close_strategies"])
    if resolution.get("stop_loss_atr_mult") is not None:
        cand["stop_loss_atr_mult"] = resolution["stop_loss_atr_mult"]
    if resolution.get("trailing_stop_atr_mult") is not None:
        cand["trailing_stop_atr_mult"] = resolution["trailing_stop_atr_mult"]
    if resolution.get("capability_context") is not None:
        cand["stop_context"] = stop_context_to_json(resolution)
    if resolution.get("regime_enabled"):
        cand["regime_enabled"] = True
        if resolution.get("allowed_regimes"):
            cand["allowed_regimes"] = list(resolution["allowed_regimes"])
        if not resolution.get("regime_windows_spec"):
            cand["regime_period"] = int(
                resolution.get("regime_period") or 14)
            cand["regime_adx_threshold"] = float(
                resolution.get("regime_adx_threshold") or 20.0)
        if resolution.get("regime_windows_spec"):
            cand["regime_windows_spec"] = copy.deepcopy(
                resolution["regime_windows_spec"])
        if resolution.get("regime_gate_on_failure"):
            cand["regime_gate_on_failure"] = resolution["regime_gate_on_failure"]
        plan = resolution.get("regime_label_windows")
        if plan:
            cand["regime_label_windows"] = copy.deepcopy(plan)
            cand["regime_vocabularies"] = {
                k: list(v) for k, v in sorted((plan.get("vocabularies") or {}).items())
            }
    return cand


def unsupported_reason(resolution: dict) -> str | None:
    for key in _UNSUPPORTED_STOP_OWNERS:
        if resolution.get(key) not in (None, 0, 0.0):
            return f"unsupported_stop:{key}"
    if resolution.get("regime_directional_policy"):
        return "unsupported_regime_directional_policy"
    if resolution.get("profile_allocation"):
        return "unsupported_profile_allocation"
    if resolution.get("invert_signal"):
        return "unsupported_invert_signal"
    if resolution.get("regime_side"):
        return "unsupported_regime_side"
    if resolution.get("risk_per_trade_pct") is not None:
        return "unsupported_risk_per_trade_pct"
    if resolution.get("allow_scale_in"):
        return "unsupported_allow_scale_in"
    if str(resolution.get("atr_method") or "simple").strip().lower() not in ("", "simple"):
        return f"unsupported_atr_method:{resolution.get('atr_method')}"
    return None


def research_unsupported_reason(resolution: dict, timeframe) -> str | None:
    reason = unsupported_reason(resolution)
    if reason:
        return reason
    regime_tf = str(resolution.get("regime_timeframe") or "").strip().lower()
    if (resolution.get("regime_enabled") and regime_tf
            and regime_tf != str(timeframe).strip().lower()):
        return f"unsupported_regime_timeframe_mismatch:{regime_tf}!={timeframe}"
    return None


def _reject_duplicate_keys(pairs):
    out = {}
    for key, value in pairs:
        if key in out:
            raise ValueError(f"duplicate JSON key {key!r}; the config is ambiguous")
        out[key] = value
    return out


class ConfigSnapshot:
    def __init__(self, path: str):
        self.path = os.path.abspath(path)
        self.realpath = os.path.realpath(self.path)
        with open(self.path, "rb") as fh:
            self.data = fh.read()
        self.digest = hashlib.sha256(self.data).hexdigest()
        st = os.stat(self.path)
        self.identity = (st.st_dev, st.st_ino)
        try:
            raw = json.loads(self.data.decode("utf-8"), object_pairs_hook=_reject_duplicate_keys)
        except UnicodeDecodeError as exc:
            raise ValueError(f"{self.path}: config is not UTF-8: {exc}") from None
        if not isinstance(raw, dict):
            raise ValueError(f"{self.path}: config root must be a JSON object")
        strategies = raw.get("strategies")
        if strategies is None:
            strategies = []
        if not isinstance(strategies, list) or not all(isinstance(sc, dict) for sc in strategies):
            raise ValueError(f"{self.path}: strategies must be a list of objects")
        ids = [sc.get("id") for sc in strategies]
        if any(not isinstance(i, str) or not i for i in ids):
            raise ValueError(f"{self.path}: every strategy needs a non-empty string id")
        dup = sorted({i for i in ids if ids.count(i) > 1})
        if dup:
            raise ValueError(f"{self.path}: duplicate strategy ids {dup}")
        self.raw = raw
        self.secrets = _credential_values(raw)

    def strategy(self, strategy_id: str) -> dict:
        for sc in self.raw.get("strategies") or []:
            if sc.get("id") == strategy_id:
                return sc
        raise ValueError(f"{self.path}: no strategy with id={strategy_id!r}")

    def redact(self, text) -> str:
        out = str(text)
        for secret in sorted(self.secrets, key=len, reverse=True):
            out = out.replace(secret, "[redacted]")
        return out


def read_config_snapshot(path: str) -> ConfigSnapshot:
    return ConfigSnapshot(path)


def as_snapshot(config) -> ConfigSnapshot:
    return config if isinstance(config, ConfigSnapshot) else read_config_snapshot(config)


_CREDENTIAL_KEY_PARTS = ("secret", "password", "passphrase", "api_key", "private_key", "webhook",
                         "mnemonic", "credential")
_CREDENTIAL_KEYS = ("token", "bot_token", "report_github_token", "status_token", "auth_token")


def _is_credential_key(key) -> bool:
    k = str(key).strip().lower()
    return k in _CREDENTIAL_KEYS or k.endswith("_token") or any(p in k for p in _CREDENTIAL_KEY_PARTS)


def _credential_values(node) -> set:
    found = set()
    if isinstance(node, dict):
        for k, v in node.items():
            if _is_credential_key(k) and isinstance(v, str) and len(v) >= 4:
                found.add(v)
            else:
                found |= _credential_values(v)
    elif isinstance(node, list):
        for v in node:
            found |= _credential_values(v)
    return found


def redact_credentials(node):
    if isinstance(node, dict):
        return {k: ("[redacted]" if _is_credential_key(k) and isinstance(v, str) and v
                    else redact_credentials(v)) for k, v in node.items()}
    if isinstance(node, list):
        return [redact_credentials(v) for v in node]
    return copy.deepcopy(node)


def resolve_strategy(snapshot: ConfigSnapshot, strategy_id: str, raw=None) -> dict:
    return load_strategy_config_data(
        snapshot.raw if raw is None else raw, snapshot.path, strategy_id,
        inject_user_defaults=True, include_promotion_baseline=True)


def admit(snapshot: ConfigSnapshot, strategy_id: str, dimension: str, *, reg_mod=None,
          datasets=None, funding_mode: str = "charge") -> dict:
    sid, symbol, timeframe, registry = config_strategy_entries(snapshot, strategy_id)[0]
    out = {"ok": False, "strategy_id": sid, "symbol": symbol, "timeframe": timeframe,
           "registry": registry, "dimension": dimension, "resolution": None}
    if dimension in RESERVED_DIMENSIONS:
        out.update(status="unsupported", reason=f"reserved_dimension:{dimension}")
        return out
    if dimension not in DIMENSIONS:
        out.update(status="override_error", error=f"unknown dimension {dimension!r}; known: {list(DIMENSIONS)}")
        return out
    sc = snapshot.strategy(sid)
    reason = tx.authored_refusal(sc)
    if reason is None and dimension in ("exit", "gate"):
        reason = tx.authored_exit_refusal(sc)
    if reason:
        out.update(status="unsupported", reason=reason)
        return out
    try:
        resolution = resolve_strategy(snapshot, sid)
    except CloseCapabilityError as exc:
        out.update(status="close_capability_refused", error=snapshot.redact(exc),
                   close_capability=exc.to_dict())
        return out
    except ValueError as exc:
        out.update(status="config_error", error=snapshot.redact(exc))
        return out
    out["resolution"] = resolution
    if not symbol or not timeframe:
        out.update(status="no_market",
                   error=f"strategy {sid!r} has no resolvable symbol/timeframe (args[1]/args[2])")
        return out
    reason = None
    if dimension in ("exit", "gate"):
        reason = tx.exit_refusal(sc, resolution, timeframe,
                                 datasets or [f"{symbol}:{timeframe}"], funding_mode)
    if reason is None:
        reason = research_unsupported_reason(resolution, timeframe)
    if reason:
        out.update(status="unsupported", reason=reason)
        return out
    open_name = resolution["open_strategy"]["name"]
    reg_mod = reg_mod or load_registry(registry)
    if open_name not in reg_mod.STRATEGY_REGISTRY:
        out.update(status="unknown_open_strategy",
                   error=f"open strategy {open_name!r} not in {registry} registry")
        return out
    if dimension == "gate":
        reason = tg.gate_refusal(resolution)
        if reason:
            out.update(status="unsupported", reason=reason)
            return out
    out.update(ok=True, status="supported", reason="")
    return out


def _support_row(adm: dict) -> dict:
    if adm["ok"]:
        row = {"supported": True, "status": "supported", "reason": "",
               "open_strategy": adm["resolution"]["open_strategy"]["name"]}
    else:
        row = {"supported": False, "status": adm["status"],
               "reason": adm.get("reason") or adm.get("error") or ""}
    row["dimension"] = adm["dimension"]
    return row


def research_support(config_path: str, strategy_id: str, dimension: str = "open",
                     include_dimensions: bool = False) -> dict:
    snapshot = read_config_snapshot(config_path)
    out = _support_row(admit(snapshot, strategy_id, dimension))
    if include_dimensions:
        out["dimensions"] = {d: (dict(out) if d == dimension else _support_row(admit(snapshot, strategy_id, d)))
                             for d in DIMENSIONS + RESERVED_DIMENSIONS}
    return out


def stage1_skip_reason(resolution: dict) -> str | None:
    if (resolution.get("direction") or "long") == "short":
        return "short_direction_long_only_seeder"
    return None


def config_strategy_entries(config,
                            only_id: str | list[str] | None) -> list:
    snapshot = as_snapshot(config)
    config_path = snapshot.path
    strategies = snapshot.raw.get("strategies") or []
    requested = ([only_id] if isinstance(only_id, str)
                 else list(only_id) if only_id is not None else None)
    if requested is not None and len(set(requested)) != len(requested):
        raise ValueError("duplicate strategy id in --strategy selection")
    by_id = {sc.get("id"): sc for sc in strategies}
    if requested is not None:
        missing = [sid for sid in requested if sid not in by_id]
        if missing:
            available = [s.get("id") for s in strategies]
            raise ValueError(
                f"{config_path}: no strategy with id={missing[0]!r}. "
                f"Available: {available}")
        selected = [by_id[sid] for sid in requested]
    else:
        selected = strategies
    out = []
    for sc in selected:
        sid = sc.get("id")
        args = sc.get("args") or []
        symbol = str(args[1]) if len(args) > 1 else None
        timeframe = str(args[2]) if len(args) > 2 else None
        registry = registry_for_strategy_type(sc.get("type"))
        out.append((sid, symbol, timeframe, registry))
    return out


def _trim_continuous_history(df, symbol: str, strategy_type: str, mode: str):
    """Drop a leading prefix so every right-closed hour through the end has a record."""
    if mode == "off":
        return df, None
    if str(FEE_PLATFORM).strip().lower() != "hyperliquid":
        return df, None
    if str(strategy_type or "perps").strip().lower() != "perps":
        return df, None
    import numpy as np
    from funding_fetcher import continuous_history_start, load_cached_funding
    coin = str(symbol).split("/")[0]
    source_box = {}
    try:
        loaded = load_cached_funding(coin, df.index[0], end_date=df.index[-1],
                                     source_box=source_box)
    except Exception as exc:
        raise ValueError(
            f"stage-1 funding fetch failed for {coin}: {exc}"
        ) from exc
    if loaded is None or getattr(loaded, "empty", True) or "timestamp" not in loaded.columns:
        event_ms = np.array([], dtype=np.int64)
    else:
        event_ms = loaded["timestamp"].to_numpy(dtype=np.int64)
    start = continuous_history_start(df, event_ms,
                                     absent_hours=source_box.get("venue_absent_hours") or ())
    if start is None:
        return df, None
    return df[df.index >= start], str(start)


def run_stage1(open_name: str, grid: dict, resolution: dict, symbol: str,
               timeframe: str, registry: str, stage2_start: str,
               n_splits: int, capital: float, metric: str,
               verbose: bool, funding_mode: str = "charge") -> dict:
    df = load_cached_data(symbol, timeframe, exchange_id=DATA_PLATFORM,
                          start_date=DEFAULT_SINCE)
    if df is None or df.empty:
        raise ValueError(
            f"no cached {symbol} {timeframe} data from {DEFAULT_SINCE} for "
            f"stage-1 search")
    import pandas as pd
    df = df[df.index < pd.Timestamp(stage2_start)]
    if len(df) < MIN_STAGE1_BARS:
        raise ValueError(
            f"stage-1 disjoint slice leaves only {len(df)} bars before the "
            f"earliest stage-2 window start {stage2_start} (need "
            f">= {MIN_STAGE1_BARS}); stage-1 search would overlap stage-2 "
            f"evidence or have no data. Narrow the stage-2 windows or extend "
            f"cached history.")
    df, trimmed_start = _trim_continuous_history(
        df, symbol, resolution.get("strategy_type") or "perps", funding_mode)
    if len(df) < MIN_STAGE1_BARS:
        raise ValueError(
            f"stage-1 continuous funding history leaves only {len(df)} bars "
            f"before {stage2_start} (need >= {MIN_STAGE1_BARS}); the kept "
            f"start is {trimmed_start}.")
    df = _attach_funding_if_needed(
        df, open_name, symbol, DEFAULT_SINCE,
        platform=FEE_PLATFORM,
        strategy_type=resolution.get("strategy_type") or "perps",
        mode=funding_mode, timeframe=timeframe,
    )
    plan = resolution.get("regime_label_windows") if resolution.get("regime_enabled") else None
    if plan:
        from regime_label_columns import attach_regime_label_columns
        df, _ = attach_regime_label_columns(df, plan)

    summary = walk_forward_optimize(
        df, open_name, grid,
        n_splits=n_splits, initial_capital=capital,
        symbol=symbol, timeframe=timeframe,
        registry=registry, platform=FEE_PLATFORM, verbose=verbose,
        regime_enabled=bool(resolution.get("regime_enabled")),
        regime_period=int(resolution.get("regime_period") or 14),
        regime_adx_threshold=float(resolution.get("regime_adx_threshold") or 20.0),
        allowed_regimes=resolution.get("allowed_regimes"),
        regime_windows_spec=resolution.get("regime_windows_spec"),
        regime_gate_on_failure=resolution.get("regime_gate_on_failure") or "open",
        regime_label_plan=plan,
        close_strategies=resolution.get("close_strategies") or None,
        stop_loss_atr_mult=resolution.get("stop_loss_atr_mult"),
        trailing_stop_atr_mult=resolution.get("trailing_stop_atr_mult"),
        stop_kwargs=dict(live_stop_kwargs(resolution),
                         strategy_type=resolution.get("strategy_type") or "perps"),
        optimize_metric=metric,
        direction=resolution.get("direction"),
        comparison_mode=resolution.get("comparison_mode"),
    )
    if summary.get("error"):
        return {"error": summary["error"], "n_bars": int(len(df)),
                "trimmed_start": trimmed_start, "funding_mode": funding_mode,
                "close_validation": summary.get("close_validation")}
    seen, survivors = set(), []
    for w in summary.get("window_results") or []:
        bp = w.get("best_params")
        if bp is None:
            continue
        key = json.dumps(bp, sort_keys=True, default=str)
        if key not in seen:
            seen.add(key)
            survivors.append(dict(bp))
    return {
        "survivors": survivors,
        "n_folds": int(summary.get("n_valid_folds") or 0),
        "n_bars": int(len(df)),
        "trimmed_start": trimmed_start,
        "funding_mode": funding_mode,
        "close_validation": summary.get("close_validation"),
    }


def write_stage2_spec(spec_path: str, study: str, registry: str,
                      stage2_windows: list, stage2_datasets: list, alpha: float,
                      family_size: int, candidates: list) -> None:
    spec = {
        "study": study,
        "registry": registry,
        "harnesses": STAGE2_HARNESSES,
        "windows": stage2_windows,
        "datasets": stage2_datasets,
        "correction": {"method": "benjamini_hochberg", "alpha": alpha,
                       "family_size": family_size},
        "candidates": candidates,
    }
    with open(spec_path, "w") as fh:
        json.dump(spec, fh, indent=2, default=str)


def run_stage2(spec_path: str, out_json: str, out_dir: str, jobs: int,
               funding_mode: str = "charge", *, harness_dir: Optional[str] = None) -> dict:
    rc = auto_suggest.main([
        "--spec", spec_path, "--json", out_json,
        "--out-dir", harness_dir or os.path.join(out_dir, "harness_runs"),
        "--jobs", str(jobs),
        "--funding", funding_mode,
    ])
    with open(out_json) as fh:
        report = json.load(fh)
    report["_exit_code"] = int(rc)
    return report


def _progress_path(out_dir: str) -> str:
    return os.path.join(out_dir, "tune_live.progress.json")


def write_json_atomic(path: str, payload: dict) -> None:
    directory = os.path.dirname(os.path.abspath(path))
    os.makedirs(directory, exist_ok=True)
    fd, tmp_path = tempfile.mkstemp(prefix=".tune-live-", suffix=".json",
                                    dir=directory)
    try:
        with os.fdopen(fd, "w") as fh:
            json.dump(payload, fh, indent=2, default=str)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_path, path)
    except BaseException:
        try:
            os.unlink(tmp_path)
        except FileNotFoundError:
            pass
        raise


def write_progress(out_dir: str, payload: dict) -> None:
    payload = {"schema_version": SCHEMA_VERSION, "tool": "tune_live", **payload}
    write_json_atomic(_progress_path(out_dir), payload)


def resolve_dimension(strategy_id: str, args, overrides_map: dict) -> tuple:
    entry = (overrides_map or {}).get(strategy_id)
    if entry is None:
        entry = {}
    if not isinstance(entry, dict):
        raise ValueError(f"{strategy_id}: overrides entry must be an object")
    unknown = sorted(set(entry) - set(OVERRIDE_KEYS))
    if unknown:
        raise ValueError(f"{strategy_id}: overrides entry has unknown keys {unknown}; "
                         f"known: {list(OVERRIDE_KEYS)}")
    if "gate" in entry:
        raise ValueError(f"{strategy_id}: the standalone 'gate' override key is not accepted; gate research "
                         f"takes dimension gate and an optional gate_grid")
    cli = getattr(args, "dimension", None)
    file_dim = entry.get("dimension")
    if file_dim is not None and not isinstance(file_dim, str):
        raise ValueError(f"{strategy_id}: overrides dimension must be a string")
    for dim in (cli, file_dim):
        if dim is not None and dim not in DIMENSIONS:
            raise ValueError(f"{strategy_id}: unknown dimension {dim!r}; known: {list(DIMENSIONS)}")
    if cli is not None and file_dim is not None and cli != file_dim:
        raise ValueError(f"{strategy_id}: --dimension {cli} conflicts with the overrides file "
                         f"dimension {file_dim}")
    dimension = cli or file_dim or "open"
    if dimension in ("exit", "gate"):
        mixed = [k for k in ("params", "freeze") if k in entry]
        if getattr(args, "param", None):
            mixed.append("--param")
        if mixed:
            raise ValueError(f"{strategy_id}: {dimension} research cannot take entry search fields {mixed}")
    if dimension == "exit":
        if "exit_grid" in entry and (not isinstance(entry["exit_grid"], list) or not entry["exit_grid"]):
            raise ValueError(f"{strategy_id}: exit_grid must be a non-empty list")
    elif "exit_grid" in entry:
        raise ValueError(f"{strategy_id}: exit_grid needs dimension exit")
    if dimension == "gate":
        grid = entry.get("gate_grid")
        if "gate_grid" in entry and (not isinstance(grid, list) or not grid or not all(
                isinstance(g, list) and g and all(isinstance(v, str) and v.strip() for v in g) for g in grid)):
            raise ValueError(f"{strategy_id}: gate_grid must be a non-empty list of non-empty label lists")
    elif "gate_grid" in entry:
        raise ValueError(f"{strategy_id}: gate_grid needs dimension gate")
    return dimension, entry


def _fill_resolution_fields(result: dict, resolution: dict) -> None:
    result["open_strategy"] = resolution["open_strategy"]["name"]
    result["direction"] = resolution.get("direction")
    result["baseline_params"] = dict(resolution["open_strategy"]["params"])
    result["promotion_baseline"] = copy.deepcopy(resolution.get("promotion_baseline"))
    result["close_strategies"] = copy.deepcopy(resolution.get("close_strategies") or [])
    context = resolution.get("capability_context")
    live_units = {}
    if context is not None:
        live_units = dict(context.to_dict()["input_evidence"]
                          .get("resolved_live_units", {}).get("value") or {})
    result["stop_owner"] = {
        k: live_units.get(k) for k in
        ("stop_loss_atr_mult", "trailing_stop_atr_mult",
         "stop_loss_atr_mult_regime", "trailing_stop_atr_mult_regime",
         "stop_loss_pct", "trailing_stop_pct", "stop_loss_margin_pct")
        if live_units.get(k) not in (None, 0, 0.0)
    }
    result["stop_owner_units"] = {
        "stop_loss_pct": "live_percent", "trailing_stop_pct": "live_percent",
        "stop_loss_margin_pct": "live_percent_of_margin",
        "stop_loss_atr_mult": "atr_multiple", "trailing_stop_atr_mult": "atr_multiple",
        "stop_loss_atr_mult_regime": "atr_multiple",
        "trailing_stop_atr_mult_regime": "atr_multiple",
    }


def tune_strategy(config_path, strategy_id: str, symbol: str,
                  timeframe: str, registry: str, reg_mod, args,
                  overrides_map: dict, out_dir: str) -> dict:
    snapshot = as_snapshot(config_path)
    result = {"strategy_id": strategy_id, "symbol": symbol,
              "timeframe": timeframe, "notes": []}
    try:
        dimension, file_entry = resolve_dimension(strategy_id, args, overrides_map)
    except ValueError as exc:
        result["dimension"] = getattr(args, "dimension", None) or "open"
        result["status"] = "override_error"
        result["error"] = str(exc)
        return result
    result["dimension"] = dimension
    datasets = getattr(args, "datasets", None) or [f"{symbol}:{timeframe}"]
    adm = admit(snapshot, strategy_id, dimension, reg_mod=reg_mod, datasets=datasets,
                funding_mode=getattr(args, "funding", "charge"))
    if adm["resolution"] is not None:
        _fill_resolution_fields(result, adm["resolution"])
    if not adm["ok"]:
        result["status"] = adm["status"]
        if adm.get("reason"):
            result["reason"] = adm["reason"]
        if adm.get("error"):
            result["error"] = adm["error"]
        if adm.get("close_capability") is not None:
            result["close_capability"] = adm["close_capability"]
        return result
    resolution = adm["resolution"]
    resolution.pop("promotion_baseline", None)
    if dimension in ("exit", "gate"):
        run = getattr(args, "run_context", None)
        owned = run is None
        if owned:
            run = RunContext(snapshot, out_dir, args)
        tune = tune_exit if dimension == "exit" else tune_gate
        try:
            res = tune(snapshot, strategy_id, symbol, timeframe, registry, reg_mod, args,
                       file_entry, out_dir, resolution, result, run)
            if getattr(args, "improvement_rank", False) and res.get("status") == "ranked":
                keys = [k for _, _, k, _ in _parse_dataset_keys(datasets)]
                if dimension == "exit":
                    ti.attach_exit_rank(res, run.strategy_dir(strategy_id), list(args.windows), keys)
                else:
                    ti.attach_gate_rank(res, list(args.windows), keys)
            return res
        finally:
            if owned:
                run.close()
    open_name = resolution["open_strategy"]["name"]
    baseline_params = dict(resolution["open_strategy"]["params"])
    default_params = dict(reg_mod.STRATEGY_REGISTRY[open_name]["default_params"])
    eff = effective_params(baseline_params, default_params)
    known = set(default_params)

    def _check_value(param, value):
        reg_mod.validate_param_value(open_name, param, value)

    def _value_ok(param, value):
        try:
            reg_mod.validate_param_value(open_name, param, value)
            return True
        except ValueError:
            return False

    try:
        cli_grids = parse_cli_param_grids(args.param) if args.param else {}
        override_grids, frozen = resolve_overrides(
            strategy_id, cli_grids, overrides_map, known, _check_value)
    except ValueError as exc:
        result["status"] = "override_error"
        result["error"] = str(exc)
        return result

    default_row = dict(DEFAULT_PARAM_RANGES.get(open_name) or {})
    grid = build_search_grid(eff, default_row, override_grids, frozen,
                             args.step_frac, args.neighborhood_steps, _value_ok)
    grid_combos = []
    n_invalid = 0
    for sp in generate_param_grid(grid):
        try:
            reg_mod.validate_params(open_name, {**eff, **sp}, default_params)
            grid_combos.append(sp)
        except ValueError:
            n_invalid += 1
    if n_invalid:
        result["notes"].append(
            f"{n_invalid} constraint-invalid grid combination(s) dropped "
            f"before search")
    baseline_in_grid = {p: eff.get(p) for p in grid} in grid_combos
    n_searched = len(grid_combos) + (0 if baseline_in_grid else 1)
    result["searched_family_size"] = n_searched
    result["neighborhood"] = {p: v for p, v in grid.items() if len(v) > 1}
    if not default_row and not override_grids:
        result["notes"].append(
            "no DEFAULT_PARAM_RANGES row and no overrides — only the live "
            "baseline is evaluated; pass --param/--overrides to search")

    stage2_start = earliest_stage2_start(args.windows, M1_WINDOWS)
    skip_reason = "dry_run" if args.dry_run else stage1_skip_reason(resolution)
    if skip_reason:
        result["stage1"] = {"ran": False, "skipped_reason": skip_reason}
        if skip_reason != "dry_run":
            result["notes"].append(f"stage-1 skipped ({skip_reason}); full "
                                   f"neighborhood sent to stage 2")
        survivor_params = grid_combos
    else:
        try:
            s1 = run_stage1(open_name, grid, resolution, symbol, timeframe,
                            registry, stage2_start, args.splits, args.capital,
                            args.optimize_metric, args.verbose,
                            getattr(args, "funding", "charge"))
        except ValueError as exc:
            result["status"] = "stage1_error"
            result["error"] = str(exc)
            return result
        if s1.get("error"):
            result["status"] = "stage1_failed"
            result["error"] = s1["error"]
            result["stage1"] = {"ran": True, **{k: s1[k] for k in s1 if k != "error"}}
            return result
        result["stage1"] = {"ran": True, "n_folds": s1["n_folds"],
                            "n_bars": s1["n_bars"],
                            "n_survivors": len(s1["survivors"]),
                            "trimmed_start": s1.get("trimmed_start"),
                            "funding_mode": s1.get("funding_mode"),
                            "close_validation": s1.get("close_validation")}
        survivor_params = s1["survivors"]

    baseline_cand = build_candidate(open_name, baseline_params, resolution)
    candidates = [{"key": "baseline", "candidate": baseline_cand,
                   "hypothesis": "live incumbent"}]
    baseline_key = json.dumps({p: eff[p] for p in eff}, sort_keys=True, default=str)
    seen_keys = {baseline_key}
    for i, sp in enumerate(survivor_params):
        full = {**eff, **sp}
        key = json.dumps(full, sort_keys=True, default=str)
        if key in seen_keys:
            continue
        seen_keys.add(key)
        candidates.append({
            "key": f"cand_{i}",
            "candidate": build_candidate(open_name, full, resolution),
        })

    if len(candidates) > args.max_candidates:
        result["status"] = "too_many_candidates"
        result["error"] = (
            f"{len(candidates)} stage-2 candidates exceeds --max-candidates="
            f"{args.max_candidates}; narrow the search with --param/--overrides "
            f"or raise the cap")
        return result
    result["n_candidates"] = len(candidates)

    stage2_datasets = args.datasets or [f"{symbol}:{timeframe}"]
    spec_path = os.path.join(out_dir, f"suggest.{strategy_id}.json")
    stage2_json = os.path.join(out_dir, f"stage2.{strategy_id}.json")
    write_stage2_spec(spec_path, f"tune_live_{strategy_id}", registry,
                      args.windows, stage2_datasets, args.alpha, n_searched,
                      candidates)
    result["stage2_spec"] = os.path.relpath(spec_path, _REPO)
    if args.dry_run:
        result["status"] = "dry_run"
        return result
    rank_improvement = getattr(args, "improvement_rank", False)
    harness_dir = None
    try:
        if rank_improvement:
            harness_root = os.path.join(out_dir, "harness_runs")
            os.makedirs(harness_root, exist_ok=True)
            harness_dir = tempfile.mkdtemp(prefix="open-", dir=harness_root)
            private_report = os.path.join(harness_dir, "stage2.json")
            report = run_stage2(spec_path, private_report, out_dir, args.jobs,
                                getattr(args, "funding", "charge"), harness_dir=harness_dir)
            write_json_atomic(stage2_json, {k: v for k, v in report.items() if k != "_exit_code"})
        else:
            report = run_stage2(spec_path, stage2_json, out_dir, args.jobs,
                                getattr(args, "funding", "charge"))
    except Exception as exc:
        result["status"] = "stage2_failed"
        result["error"] = f"{type(exc).__name__}: {exc}"
        return result

    result["status"] = "ranked"
    result["correction"] = report.get("correction")
    result["stage2_exit_code"] = report.get("_exit_code")
    ranked = []
    for entry in report.get("ranked") or []:
        cand_params = (entry.get("candidate") or {}).get("params") or {}
        row = {
            "key": entry.get("key"),
            "verdict": entry.get("verdict"),
            "params": cand_params,
            "evidence": entry.get("evidence"),
            "limitations": entry.get("limitations"),
        }
        if entry.get("key") != "baseline" and entry.get("verdict") == "survivor":
            row["patch"] = build_patch(strategy_id, open_name, cand_params, eff)
        ranked.append(row)
    result["ranked"] = ranked
    result["survivors"] = [r for r in ranked if r.get("verdict") == "survivor"
                           and r["key"] != "baseline"]
    if harness_dir is not None:
        ti.attach_open_rank(result, harness_dir, list(args.windows), list(stage2_datasets))
    return result


class RunContext:
    def __init__(self, snapshot: ConfigSnapshot, out_dir: str, args):
        self.snapshot = snapshot
        self.out_dir = os.path.abspath(out_dir)
        self.run_id = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime()) + "-" + uuid.uuid4().hex[:8]
        self.args = args
        self._private = None
        self._projection = None
        self._validator = None
        self._validator_error = None
        self._validator_resolved = False
        self._gate_validator = None
        self._published = []

    @property
    def private_dir(self) -> str:
        if self._private is None:
            os.makedirs(self.out_dir, exist_ok=True)
            self._private = tempfile.mkdtemp(prefix=f".tune_live_private-{self.run_id}-", dir=self.out_dir)
            os.chmod(self._private, 0o700)
        return self._private

    def projection(self) -> tuple:
        if self._projection is None:
            raw = redact_credentials(self.snapshot.raw)
            path = os.path.join(self.private_dir, "config.projection.json")
            data = json.dumps(raw, indent=2, sort_keys=True).encode("utf-8")
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, "wb") as fh:
                fh.write(data)
            self._projection = (raw, path, hashlib.sha256(data).hexdigest())
        return self._projection

    def validator(self) -> tuple:
        if not self._validator_resolved:
            self._validator, self._validator_error = tx.resolve_validator(
                getattr(self.args, "scheduler_bin", None))
            self._validator_resolved = True
        return self._validator, self._validator_error

    def gate_validator(self) -> tuple:
        if self._gate_validator is None:
            self._gate_validator = tx.resolve_validator(getattr(self.args, "scheduler_bin", None),
                                                        capability=tg.GATE_VALIDATOR_CAPABILITY)
        return self._gate_validator

    def strategy_dir(self, strategy_id: str) -> str:
        path = os.path.join(self.private_dir, strategy_id)
        os.makedirs(path, mode=0o700, exist_ok=True)
        return path

    def publish_evidence(self, strategy_id: str, src_dir: str) -> str:
        dest = os.path.join(self.out_dir, f"evidence.{strategy_id}.{self.run_id}")
        shutil.copytree(src_dir, dest)
        self._published.append(dest)
        return dest

    def close(self) -> None:
        if self._private is not None:
            shutil.rmtree(self._private, ignore_errors=True)
            self._private = None


def _resolution_fingerprint(resolution: dict) -> str:
    from exit_policy_ab import _stops_from_kwargs
    return tx.canonical({
        "open": resolution.get("open_strategy"),
        "close": resolution.get("close_strategies"),
        "stops": stop_context_to_json(_stops_from_kwargs(resolution)),
        "sizing": resolution.get("perps_sizing"),
        "direction": resolution.get("direction"),
        "regime": [resolution.get(k) for k in ("regime_enabled", "regime_period", "regime_adx_threshold",
                                               "regime_windows_spec", "regime_label_windows",
                                               "allowed_regimes", "regime_gate_on_failure")],
        "comparison_mode": resolution.get("comparison_mode"),
    })


def _parse_dataset_keys(datasets: list) -> list:
    from eval_windows import parse_dataset_arg
    out = []
    for raw in datasets:
        symbol, timeframe = parse_dataset_arg(raw)
        out.append((symbol, timeframe, dataset_key(symbol, timeframe), f"{symbol}:{timeframe}"))
    keys = [k for _, _, k, _ in out]
    if len(set(keys)) != len(keys):
        raise ValueError(f"duplicate evidence dataset in {datasets}")
    return out


def _exit_lookback(resolution: dict, eff: dict) -> int:
    ints = [v for v in eff.values() if isinstance(v, int) and not isinstance(v, bool)]
    from optimizer import ATR_CLOSE_WARMUP
    return max([ATR_CLOSE_WARMUP, tx.regime_lookback(resolution)] + ints)


def _execution_context(strategy_id: str, resolution: dict, capital: float, warmup: int,
                       pinned_digest: Optional[str], run_id: str) -> dict:
    from exit_policy_ab import _stops_from_kwargs
    enabled = bool(resolution.get("regime_enabled"))
    return {
        "schema": tx.EXECUTION_CONTEXT_SCHEMA,
        "run_id": run_id,
        "strategy_id": strategy_id,
        "open": {"name": resolution["open_strategy"]["name"],
                 "params": dict(resolution["open_strategy"]["params"])},
        "direction": resolution.get("direction"),
        "capital": float(capital),
        "fee_platform": FEE_PLATFORM,
        "control_stops": stop_context_to_json(_stops_from_kwargs(resolution)),
        "perps_sizing": copy.deepcopy(resolution.get("perps_sizing")),
        "regime": {
            "enabled": enabled,
            "allowed_regimes": list(resolution.get("allowed_regimes") or []) if enabled else [],
            "period": int(resolution.get("regime_period") or 14),
            "adx_threshold": float(resolution.get("regime_adx_threshold") or 20.0),
            "windows_spec": copy.deepcopy(resolution.get("regime_windows_spec")),
            "gate_on_failure": resolution.get("regime_gate_on_failure") or "open",
            "label_plan": copy.deepcopy(resolution.get("regime_label_windows")),
        },
        "warmup_bars": int(warmup),
        "funding_mode": "charge",
        "comparison_mode": resolution.get("comparison_mode"),
        "pinned_digest": pinned_digest,
    }


def _write_private_json(path: str, payload: dict) -> str:
    data = json.dumps(payload, indent=2, sort_keys=True, default=str).encode("utf-8")
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as fh:
        fh.write(data)
    return hashlib.sha256(data).hexdigest()


def live_atr_stop_promotion_reason(resolution, carried: bool) -> str:
    raw = (resolution or {}).get("live_atr_stop")
    if raw is None:
        return ""
    policy = str((raw or {}).get("policy") or "tighten_only").strip().lower() if isinstance(raw, dict) else ""
    if policy == "frozen":
        return ""
    if not carried:
        return ("live_atr_stop_unsupported: this tuning path does not carry the strategy's live_atr_stop "
                "policy, so its evidence would omit the active stop policy")
    if policy == "bounded_widen":
        return ("live_atr_stop_unverified: bounded_widen widening depends on live-only liquidation and "
                "venue gates the backtest does not model")
    return ""


def preflight_exit_stacks(snapshot, strategy_id, resolution, incumbent, stacks, run) -> tuple:
    from exit_policy_ab import _stops_from_kwargs
    raw, _, _ = run.projection()
    incumbent_stops = _stops_from_kwargs(resolution)
    inc_ctx, inc_owner, inc_err = tx.engine_context(incumbent, incumbent_stops, resolution)
    candidates, valid = [], []
    global_reasons = []
    if inc_err:
        global_reasons.append(f"incumbent_{inc_err}")
    latr_reason = live_atr_stop_promotion_reason(resolution, carried=False)
    if latr_reason:
        global_reasons.append(latr_reason)
    validator, validator_error = run.validator()
    if validator_error:
        global_reasons.append(validator_error)
    elif not global_reasons:
        rep = tx.go_validate(validator, raw, strategy_id, run.private_dir, "incumbent")
        if not rep["ok"]:
            global_reasons.append(("validator_inconclusive:" if rep.get("inconclusive") else "validator_incumbent_refused:")
                                  + snapshot.redact(rep.get("error")))
        else:
            mismatch = tx.go_matches_incumbent(rep["report"], incumbent)
            if mismatch:
                global_reasons.append(mismatch)
    seen = {tx.stack_identity(incumbent): "baseline"}
    for i, stack in enumerate(stacks):
        key = f"x{i}"
        row = {"key": key, "label": tx.stack_label(stack), "identity": tx.stack_identity(stack),
               "spec": tx.stack_spec(stack), "source": stack["source"],
               "ladder_factor": stack.get("ladder_factor"), "stop_factor": stack.get("stop_factor"),
               "reasons": [], "promotion_eligible": False}
        if row["identity"] in seen:
            row["status"] = "incumbent_equivalent" if seen[row["identity"]] == "baseline" else "duplicate"
            row["duplicate_of"] = seen[row["identity"]]
            candidates.append(row)
            continue
        seen[row["identity"]] = key
        reasons = list(global_reasons)
        ctx = None
        if not reasons:
            ctx, owner, err = tx.engine_context(stack, incumbent_stops, resolution)
            if err:
                reasons.append(err)
            elif owner != inc_owner:
                reasons.append(f"effective_owner_changed:{inc_owner}->{owner}")
        if not reasons:
            err = tx.python_patch_check(raw, snapshot.path, strategy_id, stack)
            if err:
                reasons.append(snapshot.redact(err))
        if not reasons:
            rep = tx.go_validate(validator, tx.apply_patch(raw, strategy_id, stack), strategy_id,
                                 run.private_dir, key)
            if not rep["ok"]:
                reasons.append(("validator_inconclusive:" if rep.get("inconclusive") else "config_rule:")
                               + snapshot.redact(rep.get("error")))
            else:
                mismatch = tx.go_matches_stack(rep["report"], stack)
                if mismatch:
                    reasons.append(mismatch)
        row["reasons"] = reasons
        row["status"] = "invalid" if reasons else "valid"
        row["promotion_eligible"] = not reasons
        candidates.append(row)
        if not reasons:
            valid.append((row, stack, ctx))
    return candidates, valid, inc_ctx, global_reasons


def pin_exit_evidence(run, strategy_id, symbol, timeframe, datasets, args, warmup,
                      selection: bool = True) -> tuple:
    evidence_dir = os.path.join(run.strategy_dir(strategy_id), "evidence")
    os.makedirs(evidence_dir, mode=0o700, exist_ok=True)
    tfs = sorted({tf for _, tf, _, _ in datasets} | {timeframe})
    if getattr(args, "cutoff", None):
        cutoff = te.to_ms(args.cutoff)
    else:
        cutoff = te.closed_cutoff_ms(int(time.time() * 1000), tfs)
    windows = te.resolve_windows(args.windows, M1_WINDOWS, cutoff, tfs)
    selection_end = min(w["start_ms"] for w in windows.values())
    targets = list(datasets)
    own_key = dataset_key(symbol, timeframe)
    if selection and own_key not in [k for _, _, k, _ in targets]:
        targets.append((symbol, timeframe, own_key, f"{symbol}:{timeframe}"))
    pinned = {}
    since_by_key = {}
    for sym, tf, key, _ in targets:
        step = te.timeframe_ms(tf)
        spans = [(w["start_ms"] - (warmup + 1) * step, w["end_ms"] + step) for w in windows.values()]
        since = DEFAULT_SINCE
        if selection and key == own_key:
            spans.append((te.to_ms(DEFAULT_SINCE), selection_end + step))
        elif not selection:
            since = te.iso_ms(min(lo for lo, _ in spans))
        since_by_key[key] = since
        pinned[key] = te.pin_dataset(sym, tf, since, cutoff, evidence_dir, key,
                                     DATA_PLATFORM, price_funding=True, funding_spans=spans)
    manifest = {
        "schema": te.PINNED_SCHEMA,
        "run_id": run.run_id,
        "strategy_id": strategy_id,
        "cutoff": te.iso_ms(cutoff),
        "cutoff_ms": cutoff,
        "since": DEFAULT_SINCE if selection else since_by_key,
        "candle_source": {"kind": "proxy", "exchange": DATA_PLATFORM,
                          "note": "the research candle cache the open stages read; pinned and hashed here"},
        "funding_source": {"kind": "venue", "venue": "hyperliquid", "settlement": "right-closed hourly"},
        "fee_platform": FEE_PLATFORM,
        "warmup_bars": int(warmup),
        "windows": windows,
        "selection": ({"end": te.iso_ms(selection_end), "end_ms": selection_end,
                       "dataset": own_key, "half_open": True} if selection else None),
        "datasets": pinned,
    }
    path = os.path.join(evidence_dir, "pinned.json")
    digest = te.write_manifest(path, manifest)
    loaded = te.load_pinned(path, digest)
    checks = {}
    for _, _, key, _ in datasets:
        for wname, win in windows.items():
            checks[f"{wname}:{key}"] = te.require_window_evidence(
                loaded, key, win["start_ms"], win["end_ms"], warmup, priced=True)
    return loaded, path, digest, evidence_dir, checks


def run_exit_stage1(pinned, resolution, stacks, contexts, symbol, timeframe, registry, args, eff):
    from funding_fetcher import continuous_history_start
    ds = te.dataset(pinned, dataset_key(symbol, timeframe))
    candles = te.load_candles(ds)
    end_ms = int(pinned["selection"]["end_ms"])
    ts = (candles.index.as_unit("ns").asi8 // 1_000_000)
    df = candles[ts < end_ms]
    if len(df) < MIN_STAGE1_BARS:
        raise ValueError(f"stage-1 selection slice before {pinned['selection']['end']} has only "
                         f"{len(df)} bars (need >= {MIN_STAGE1_BARS})")
    ev_t, _ = te.load_events(ds)
    start = continuous_history_start(df, ev_t, absent_hours=tuple(ds.get("venue_absent_hours") or ()))
    trimmed = None
    if start is not None and start != df.index[0]:
        df = df[df.index >= start]
        trimmed = str(start)
    if len(df) < MIN_STAGE1_BARS:
        raise ValueError(f"stage-1 continuous funding history leaves only {len(df)} bars before "
                         f"{pinned['selection']['end']} (need >= {MIN_STAGE1_BARS}); the kept start is {trimmed}.")
    df, info = te.attach_pinned_funding(df, ds, df.index, "charge")
    if not info["complete"]:
        raise ValueError("stage-1 pinned funding is incomplete over the selection slice")
    enabled = bool(resolution.get("regime_enabled"))
    plan = resolution.get("regime_label_windows") if enabled else None
    if plan:
        from regime_label_columns import attach_regime_label_columns
        df, _ = attach_regime_label_columns(df, plan)
    summary = walk_forward_optimize(
        df, resolution["open_strategy"]["name"], {p: [v] for p, v in eff.items()},
        n_splits=args.splits, initial_capital=args.capital,
        symbol=symbol, timeframe=timeframe, registry=registry, platform=FEE_PLATFORM,
        verbose=args.verbose, regime_enabled=enabled,
        regime_period=int(resolution.get("regime_period") or 14),
        regime_adx_threshold=float(resolution.get("regime_adx_threshold") or 20.0),
        allowed_regimes=(resolution.get("allowed_regimes") if enabled else None),
        regime_windows_spec=resolution.get("regime_windows_spec"),
        regime_gate_on_failure=resolution.get("regime_gate_on_failure") or "open",
        regime_label_plan=plan,
        close_stack_grid=[tx.engine_stack(s) for s in stacks],
        stack_contexts=contexts, flat_start=True,
        terminal_funding_accrual=info["terminal_accrual"],
        optimize_metric=args.optimize_metric, direction=resolution.get("direction"),
        comparison_mode=resolution.get("comparison_mode"),
    )
    meta = {"n_bars": int(len(df)), "trimmed_start": trimmed, "first": str(df.index[0]),
            "last": str(df.index[-1]), "selection_end": pinned["selection"]["end"],
            "funding_settled_through": info["settled_through"],
            "close_validation": summary.get("close_validation")}
    if summary.get("error"):
        return {"error": summary["error"], **meta}
    winners = []
    for w in summary.get("window_results") or []:
        idx = w.get("best_close_stack_index")
        if isinstance(idx, int) and idx not in winners:
            winners.append(idx)
    return {"winners": winners, "n_folds": int(summary.get("n_valid_folds") or 0), **meta}


def tune_exit(snapshot, strategy_id, symbol, timeframe, registry, reg_mod, args,
              file_entry, out_dir, resolution, result, run) -> dict:
    result["schema"] = {"dimension": "exit", "issue": EXIT_ISSUE}
    missing = [w for w in te.PROTOCOL_WINDOWS if w not in (args.windows or [])]
    if missing:
        result["status"] = "override_error"
        result["error"] = f"exit evidence needs the {list(te.PROTOCOL_WINDOWS)} windows (missing {missing})"
        return result
    ref = (resolution.get("close_strategies") or [None])[0]
    try:
        incumbent_close = tx.materialize_close(ref)
    except ValueError as exc:
        result["status"] = "unsupported"
        result["reason"] = f"unsupported_exit_family:{ref.get('name')}"
        result["error"] = str(exc)
        return result
    key, value = tx.incumbent_owner(resolution)
    incumbent = tx.make_stack(incumbent_close, key, value, source="incumbent",
                              ladder_factor=1.0, stop_factor=1.0)
    provenance = {"ladder": tx.ladder_provenance(snapshot.raw, strategy_id, snapshot.path),
                  "stop": tx.stop_provenance(snapshot.raw, strategy_id, key)}
    result["evidence_baseline"] = tx.capture_evidence_baseline(snapshot.raw, strategy_id, args.capital)
    result["incumbent"] = {"label": tx.stack_label(incumbent), "identity": tx.stack_identity(incumbent),
                           "spec": tx.stack_spec(incumbent), "provenance": provenance}
    try:
        datasets = _parse_dataset_keys(getattr(args, "datasets", None) or [f"{symbol}:{timeframe}"])
        if "exit_grid" in file_entry:
            items = tx.parse_exit_grid(file_entry["exit_grid"], incumbent)
            stacks, invalid_items = [], []
            for item in items:
                try:
                    stacks.append(tx.normalize_grid_entry(item, incumbent))
                except ValueError as exc:
                    invalid_items.append({"source": item["source"], "status": "invalid", "reasons": [str(exc)]})
            result["grid"] = "exit_grid"
        else:
            stacks, invalid_items = tx.default_grid(incumbent), []
            result["grid"] = "default"
        fingerprint = _resolution_fingerprint(resolution)
        raw, _, projection_digest = run.projection()
        if _resolution_fingerprint(resolve_strategy(snapshot, strategy_id, raw)) != fingerprint:
            raise ValueError("the credential-free worker projection changes this strategy's resolution")
    except (ValueError, CloseCapabilityError) as exc:
        result["status"] = "override_error"
        result["error"] = snapshot.redact(exc)
        return result

    candidates, valid, inc_ctx, global_reasons = preflight_exit_stacks(
        snapshot, strategy_id, resolution, incumbent, stacks, run)
    result["candidates"] = candidates + invalid_items
    result["rejections"] = [c for c in result["candidates"] if c["status"] != "valid"]
    if global_reasons:
        result["notes"].append("every alternative failed preflight: " + "; ".join(global_reasons))
    n_valid = len(valid)
    family = {"distinct_valid_alternatives": n_valid, "windows": len(args.windows),
              "datasets": len(datasets), "size": n_valid * len(args.windows) * len(datasets)}
    result["family"] = family
    result["searched_family_size"] = family["size"]
    result["n_alternatives"] = n_valid
    result["limitations"] = ["venue_lot_rounding_not_modeled"]
    if n_valid == 0:
        if global_reasons:
            result["status"] = "preflight_failed"
            result["error"] = snapshot.redact("every alternative failed preflight: " + "; ".join(global_reasons))
        else:
            result["status"] = "no_viable_alternatives"
        return result

    default_params = dict(reg_mod.STRATEGY_REGISTRY[resolution["open_strategy"]["name"]]["default_params"])
    eff = effective_params(dict(resolution["open_strategy"]["params"]), default_params)
    warmup = te.warmup_bars_for(_exit_lookback(resolution, eff))
    skip = "dry_run" if args.dry_run else stage1_skip_reason(resolution)
    if skip is not None and n_valid > args.max_candidates:
        result["status"] = "too_many_candidates"
        result["error"] = (f"{n_valid} exit alternatives exceeds --max-candidates={args.max_candidates}; "
                           f"narrow the exit_grid or raise the cap")
        return result

    spec_path = os.path.join(out_dir, f"suggest.{strategy_id}.json")
    if args.dry_run:
        _write_exit_spec(spec_path, strategy_id, registry, args, datasets, family["size"],
                         [(row, stack) for row, stack, _ in valid], resolution, run,
                         baseline=snapshot.path, pinned=None)
        result["stage1"] = {"ran": False, "skipped_reason": "dry_run"}
        result["stage2_spec"] = os.path.relpath(spec_path, _REPO)
        result["n_candidates"] = n_valid
        result["status"] = "dry_run"
        return result

    try:
        pinned, pinned_path, pinned_digest, evidence_dir, checks = pin_exit_evidence(
            run, strategy_id, symbol, timeframe, datasets, args, warmup)
    except (te.EvidenceError, ValueError, OSError) as exc:
        result["status"] = "evidence_incomplete"
        result["error"] = snapshot.redact(exc)
        return result
    result["evidence"] = {"pinned_digest": pinned_digest, "cutoff": pinned["cutoff"],
                          "windows": {w: {k: v for k, v in b.items() if k in ("start", "end", "open_ended")}
                                      for w, b in pinned["windows"].items()},
                          "selection": pinned["selection"], "warmup_bars": warmup, "checks": checks,
                          "candle_source": pinned["candle_source"], "funding_source": pinned["funding_source"]}

    if skip is None:
        try:
            s1 = run_exit_stage1(pinned, resolution, [incumbent] + [s for _, s, _ in valid],
                                 [inc_ctx] + [c for _, _, c in valid], symbol, timeframe, registry, args, eff)
        except (ValueError, te.EvidenceError) as exc:
            result["status"] = "stage1_error"
            result["error"] = snapshot.redact(exc)
            return result
        if s1.get("error"):
            result["status"] = "stage1_failed"
            result["error"] = s1["error"]
            result["stage1"] = {"ran": True, **{k: v for k, v in s1.items() if k != "error"}}
            return result
        chosen = [valid[i - 1] for i in s1["winners"] if i > 0]
        result["stage1"] = {"ran": True, "n_folds": s1["n_folds"], "n_bars": s1["n_bars"],
                            "trimmed_start": s1["trimmed_start"], "first": s1["first"], "last": s1["last"],
                            "selection_end": s1["selection_end"],
                            "funding_settled_through": s1["funding_settled_through"],
                            "selected": [row["key"] for row, _, _ in chosen],
                            "incumbent_won_folds": 0 in s1["winners"],
                            "close_validation": s1.get("close_validation")}
    else:
        result["stage1"] = {"ran": False, "skipped_reason": skip}
        result["notes"].append(f"stage-1 skipped ({skip}); every valid alternative sent to stage 2")
        chosen = list(valid)
    if len(chosen) > args.max_candidates:
        result["status"] = "too_many_candidates"
        result["error"] = f"{len(chosen)} stage-2 exit variants exceeds --max-candidates={args.max_candidates}"
        return result
    result["n_candidates"] = len(chosen)
    if not chosen:
        result["status"] = "ranked"
        result["ranked"] = [_exit_baseline_row(incumbent)]
        result["survivors"] = []
        result["notes"].append("stage 1 selected no alternative over the incumbent; no M6 evidence ran")
        result["evidence_dir"] = os.path.relpath(run.publish_evidence(strategy_id, evidence_dir), _REPO)
        return result

    _, projection_path, projection_digest = run.projection()
    context = _execution_context(strategy_id, resolution, args.capital, warmup, pinned_digest, run.run_id)
    context_path = os.path.join(evidence_dir, EXECUTION_CONTEXT_FILE)
    context_digest = _write_private_json(context_path, context)
    m6_extra = {"baseline_digest": projection_digest, "pinned_inputs": pinned_path,
                "pinned_digest": pinned_digest, "execution_context": context_path,
                "execution_context_digest": context_digest}
    chosen_stacks = [(row, stack) for row, stack, _ in chosen]
    private_spec = os.path.join(run.strategy_dir(strategy_id), "suggest.json")
    _write_exit_spec(private_spec, strategy_id, registry, args, datasets, family["size"],
                     chosen_stacks, resolution, run, baseline=projection_path, pinned=m6_extra)
    private_json = os.path.join(run.strategy_dir(strategy_id), "stage2.json")
    try:
        report = run_exit_stage2(private_spec, private_json, run.strategy_dir(strategy_id), args.jobs)
    except Exception as exc:
        result["status"] = "stage2_failed"
        result["error"] = snapshot.redact(f"{type(exc).__name__}: {exc}")
        return result
    published = run.publish_evidence(strategy_id, evidence_dir)
    published_rel = os.path.relpath(published, os.path.dirname(spec_path))
    baseline_input = {"published": False, "kind": "credential_redacted_projection",
                      "sha256": projection_digest, "source_config": snapshot.path,
                      "supply": "baseline_config named the run-private credential-redacted projection of "
                                "source_config, removed after the run; supply a file with this sha256 "
                                "as baseline_config to re-run"}
    public_extra = dict(m6_extra, pinned_inputs=os.path.join(published_rel, "pinned.json"),
                        execution_context=os.path.join(published_rel, EXECUTION_CONTEXT_FILE),
                        baseline_input=baseline_input)
    _write_exit_spec(spec_path, strategy_id, registry, args, datasets, family["size"],
                     chosen_stacks, resolution, run, baseline=projection_path, pinned=public_extra)
    result["stage2_spec"] = os.path.relpath(spec_path, _REPO)
    spec_arg = os.path.relpath(spec_path, _REPO)
    if spec_arg.startswith(os.pardir + os.sep):
        spec_arg = os.path.abspath(spec_path)
    for entry in report.get("ranked") or []:
        if entry.get("key"):
            entry["reproduce"] = [" ".join(shlex.quote(a) for a in (
                "uv", "run", "--no-sync", "python", "backtest/auto_suggest.py", "--spec", spec_arg,
                "--only", str(entry["key"]), "--funding", "charge"))]
    report["baseline_input"] = baseline_input
    stage2_json = os.path.join(out_dir, f"stage2.{strategy_id}.json")
    write_json_atomic(stage2_json, report)
    result["evidence_dir"] = os.path.relpath(published, _REPO)
    result["status"] = "ranked"
    result["correction"] = report.get("correction")
    result["stage2_exit_code"] = report.get("_exit_code")
    window_keys = list(args.windows)
    dataset_keys = [k for _, _, k, _ in datasets]
    by_key = {f"m6.{row['key']}": (row, stack) for row, stack, _ in chosen}
    ranked = [_exit_baseline_row(incumbent)]
    seen = set()
    for entry in report.get("ranked") or []:
        hit = by_key.get(entry.get("key"))
        if hit is None:
            continue
        row, stack = hit
        seen.add(entry["key"])
        identity = {
            "run_id": run.run_id, "baseline_digest": projection_digest, "baseline_defaults": "user",
            "pinned_digest": pinned_digest, "execution_context_digest": context_digest,
            "capital": float(args.capital), "regime_enabled": bool(resolution.get("regime_enabled")),
            "windows": {w: [pinned["windows"][w]["start"], pinned["windows"][w]["end"]] for w in window_keys},
            "datasets": dataset_keys, "funding_mode": "charge",
            "candidate_close": [stack["close_strategy"]],
            "candidate_stops_selection": {stack["stop_key"]: stack["stop_value"]},
        }
        reasons = tx.completeness(entry, window_keys, dataset_keys, identity)
        out = {"key": row["key"], "verdict": entry.get("verdict"), "label": row["label"],
               "identity": row["identity"], "spec": row["spec"], "evidence": entry.get("evidence"),
               "limitations": list(entry.get("limitations") or []) + result["limitations"],
               "completeness": {"complete": not reasons, "reasons": reasons}}
        if reasons:
            out["stage2_verdict"] = out["verdict"]
            out["verdict"] = "incomplete_evidence"
        elif out["verdict"] == "survivor" and row["promotion_eligible"]:
            out["patch"] = tx.build_exit_patch(strategy_id, snapshot.raw, incumbent, stack, provenance)
        ranked.append(out)
    for key_, (row, _) in by_key.items():
        if key_ not in seen:
            ranked.append({"key": row["key"], "verdict": "incomplete_evidence", "label": row["label"],
                           "identity": row["identity"], "spec": row["spec"], "evidence": None,
                           "limitations": list(result["limitations"]),
                           "completeness": {"complete": False, "reasons": ["missing_stage2_entry"]}})
    result["ranked"] = ranked
    result["survivors"] = [r for r in ranked if r.get("verdict") == "survivor" and r.get("patch")]
    return result


def preflight_gate_candidates(snapshot, strategy_id, resolution, rows, vocabulary, run) -> tuple:
    raw, _, _ = run.projection()
    global_reasons = []
    inc_report = None
    latr_reason = live_atr_stop_promotion_reason(resolution, carried=True)
    if latr_reason:
        global_reasons.append(latr_reason)
    validator, validator_error = run.gate_validator()
    if validator_error:
        global_reasons.append(validator_error)
    else:
        rep = tx.go_validate(validator, raw, strategy_id, run.private_dir, "incumbent")
        if not rep["ok"]:
            global_reasons.append(("validator_inconclusive:" if rep.get("inconclusive") else "validator_incumbent_refused:")
                                  + snapshot.redact(rep.get("error")))
        else:
            inc_report = rep["report"]
            mismatch = tg.go_matches_incumbent(inc_report, resolution, vocabulary)
            if mismatch:
                global_reasons.append(mismatch)
    valid = []
    for row in rows:
        if row["status"] != "pending":
            continue
        reasons = list(global_reasons)
        if not reasons:
            err = tg.python_gate_patch_check(raw, snapshot.path, strategy_id, row["allowed_regimes"],
                                             resolution, _resolution_fingerprint)
            if err:
                reasons.append(snapshot.redact(err))
        if not reasons:
            rep = tx.go_validate(validator, tg.apply_gate_patch(raw, strategy_id, row["allowed_regimes"]),
                                 strategy_id, run.private_dir, row["key"])
            if not rep["ok"]:
                reasons.append(("validator_inconclusive:" if rep.get("inconclusive") else "config_rule:")
                               + snapshot.redact(rep.get("error")))
            else:
                mismatch = tg.go_matches_candidate(rep["report"], inc_report, row["allowed_regimes"])
                if mismatch:
                    reasons.append(mismatch)
        row["reasons"] = reasons
        row["status"] = "invalid" if reasons else "valid"
        row["promotion_eligible"] = not reasons
        if not reasons:
            valid.append(row)
    return rows, valid, global_reasons


def _gate_label(row: dict) -> str:
    parts = [f"+{v}" for v in row.get("added") or []] + [f"-{v}" for v in row.get("removed") or []]
    return "allowed_regimes=" + ",".join(row["allowed_regimes"]) + (" (" + " ".join(parts) + ")" if parts else "")


def _write_gate_spec(spec_path, strategy_id, registry, args, datasets, family_size, chosen, resolution, run,
                     inference, *, baseline, pinned) -> None:
    block = {"baseline_config": baseline, "strategy_id": strategy_id, "baseline_defaults": "user",
             "run_id": run.run_id, "capital": float(args.capital),
             "incumbent_allowed_regimes": list(resolution.get("allowed_regimes") or []),
             "inference": inference,
             "candidates": [{"key": row["key"], "allowed_regimes": list(row["allowed_regimes"]),
                             "added": list(row["added"]), "removed": list(row["removed"]),
                             "toggle": row.get("toggle"), "hypothesis": _gate_label(row)}
                            for row in chosen]}
    if resolution.get("comparison_mode") is not None:
        block["comparison_mode"] = resolution["comparison_mode"]
    if pinned:
        block.update(pinned)
    else:
        block["dry_run"] = True
    spec = {
        "study": f"tune_live_{strategy_id}_gate",
        "registry": registry,
        "harnesses": [tg.GATE_HARNESS],
        "windows": list(args.windows),
        "datasets": [cli for _, _, _, cli in datasets],
        "correction": {"method": "benjamini_hochberg", "alpha": args.alpha,
                       "family_size": int(family_size)},
        "candidates": [],
        "gate_ab": block,
    }
    write_json_atomic(spec_path, spec)


def _gate_baseline_row(incumbent: dict) -> dict:
    return {"key": "baseline", "verdict": "incumbent", "allowed_regimes": incumbent["allowed_regimes"],
            "effective": incumbent["effective"], "spec": {"allowed_regimes": incumbent["allowed_regimes"]}}


def tune_gate(snapshot, strategy_id, symbol, timeframe, registry, reg_mod, args,
              file_entry, out_dir, resolution, result, run) -> dict:
    import gate_policy_ab as gp
    result["schema"] = {"dimension": "gate", "issue": GATE_ISSUE}
    missing = [w for w in te.PROTOCOL_WINDOWS if w not in (args.windows or [])]
    if missing:
        result["status"] = "override_error"
        result["error"] = f"gate evidence needs the {list(te.PROTOCOL_WINDOWS)} windows (missing {missing})"
        return result
    try:
        vocabulary = tg.gate_vocabulary(resolution)
        on_failure = resolution.get("regime_gate_on_failure") or "open"
        authored = list(resolution.get("allowed_regimes") or [])
        canonical = tg.canonical_set(authored)
        plan = resolution.get("regime_label_windows") or {}
        incumbent = {"allowed_regimes": authored, "canonical": canonical,
                     "effective": tg.effective_set(canonical, vocabulary, on_failure),
                     "vocabulary": vocabulary, "gate_on_failure": on_failure,
                     "gate_window": (plan.get("windows") or {}).get("gate"),
                     "gate_classifier": (plan.get("classifiers") or {}).get("gate")}
        datasets = _parse_dataset_keys(getattr(args, "datasets", None) or [f"{symbol}:{timeframe}"])
        if "gate_grid" in file_entry:
            grid = tg.parse_gate_grid(file_entry["gate_grid"], vocabulary)
            rows = tg.grid_candidates(grid, authored, vocabulary, on_failure)
            result["grid"] = "gate_grid"
        else:
            rows = tg.default_candidates(authored, vocabulary, on_failure)
            result["grid"] = "default"
        fingerprint = _resolution_fingerprint(resolution)
        raw, _, projection_digest = run.projection()
        if _resolution_fingerprint(resolve_strategy(snapshot, strategy_id, raw)) != fingerprint:
            raise ValueError("the credential-free worker projection changes this strategy's resolution")
    except (ValueError, CloseCapabilityError) as exc:
        result["status"] = "override_error"
        result["error"] = snapshot.redact(exc)
        return result
    result["incumbent"] = incumbent
    result["evidence_baseline"] = tx.capture_evidence_baseline(snapshot.raw, strategy_id, args.capital,
                                                               schema=tg.GATE_BASELINE_SCHEMA)
    rows, valid, global_reasons = preflight_gate_candidates(snapshot, strategy_id, resolution, rows,
                                                            vocabulary, run)
    result["candidates"] = rows
    result["rejections"] = [c for c in rows if c["status"] != "valid"]
    if global_reasons:
        result["notes"].append("every alternative failed preflight: " + "; ".join(global_reasons))
    n_valid = len(valid)
    family = {"distinct_valid_alternatives": n_valid, "windows": len(args.windows),
              "datasets": len(datasets), "size": n_valid * len(args.windows) * len(datasets)}
    result["family"] = family
    result["searched_family_size"] = family["size"]
    result["n_alternatives"] = n_valid
    result["limitations"] = ["venue_lot_rounding_not_modeled"]
    result["stage1"] = {"ran": False, "skipped_reason": "gate_paired_full_policy"}
    if n_valid == 0:
        if global_reasons:
            result["status"] = "preflight_failed"
            result["error"] = snapshot.redact("every alternative failed preflight: " + "; ".join(global_reasons))
        else:
            result["status"] = "no_viable_alternatives"
        return result
    if n_valid > args.max_candidates:
        result["status"] = "too_many_candidates"
        result["error"] = (f"{n_valid} gate alternatives exceeds --max-candidates={args.max_candidates}; "
                           f"narrow the gate_grid or raise the cap")
        return result
    try:
        inference = gp.inference_settings(family["size"], args.alpha)
    except ValueError as exc:
        result["status"] = "override_error"
        result["error"] = str(exc)
        return result
    result["inference"] = inference
    result["n_candidates"] = n_valid
    default_params = dict(reg_mod.STRATEGY_REGISTRY[resolution["open_strategy"]["name"]]["default_params"])
    eff = effective_params(dict(resolution["open_strategy"]["params"]), default_params)
    warmup = te.warmup_bars_for(_exit_lookback(resolution, eff))
    spec_path = os.path.join(out_dir, f"suggest.{strategy_id}.json")
    if args.dry_run:
        _write_gate_spec(spec_path, strategy_id, registry, args, datasets, family["size"], valid, resolution,
                         run, inference, baseline=snapshot.path, pinned=None)
        result["stage2_spec"] = os.path.relpath(spec_path, _REPO)
        result["status"] = "dry_run"
        return result

    try:
        pinned, pinned_path, pinned_digest, evidence_dir, checks = pin_exit_evidence(
            run, strategy_id, symbol, timeframe, datasets, args, warmup, selection=False)
    except (te.EvidenceError, ValueError, OSError) as exc:
        result["status"] = "evidence_incomplete"
        result["error"] = snapshot.redact(exc)
        return result
    result["evidence"] = {"pinned_digest": pinned_digest, "cutoff": pinned["cutoff"],
                          "windows": {w: {k: v for k, v in b.items() if k in ("start", "end", "open_ended")}
                                      for w, b in pinned["windows"].items()},
                          "since": pinned["since"], "warmup_bars": warmup, "checks": checks,
                          "candle_source": pinned["candle_source"], "funding_source": pinned["funding_source"]}

    _, projection_path, projection_digest = run.projection()
    context = _execution_context(strategy_id, resolution, args.capital, warmup, pinned_digest, run.run_id)
    context_path = os.path.join(evidence_dir, EXECUTION_CONTEXT_FILE)
    context_digest = _write_private_json(context_path, context)
    extra = {"baseline_digest": projection_digest, "pinned_inputs": pinned_path,
             "pinned_digest": pinned_digest, "execution_context": context_path,
             "execution_context_digest": context_digest}
    private_spec = os.path.join(run.strategy_dir(strategy_id), "suggest.json")
    _write_gate_spec(private_spec, strategy_id, registry, args, datasets, family["size"], valid, resolution,
                     run, inference, baseline=projection_path, pinned=extra)
    private_json = os.path.join(run.strategy_dir(strategy_id), "stage2.json")
    try:
        report = run_gate_stage2(private_spec, private_json, run.strategy_dir(strategy_id), args.jobs)
    except Exception as exc:
        result["status"] = "stage2_failed"
        result["error"] = snapshot.redact(f"{type(exc).__name__}: {exc}")
        return result
    published = run.publish_evidence(strategy_id, evidence_dir)
    published_rel = os.path.relpath(published, os.path.dirname(spec_path))
    baseline_input = {"published": False, "kind": "credential_redacted_projection",
                      "sha256": projection_digest, "source_config": snapshot.path,
                      "supply": "baseline_config named the run-private credential-redacted projection of "
                                "source_config, removed after the run; supply a file with this sha256 "
                                "as baseline_config to re-run"}
    public_extra = dict(extra, pinned_inputs=os.path.join(published_rel, "pinned.json"),
                        execution_context=os.path.join(published_rel, EXECUTION_CONTEXT_FILE),
                        baseline_input=baseline_input)
    _write_gate_spec(spec_path, strategy_id, registry, args, datasets, family["size"], valid, resolution,
                     run, inference, baseline=projection_path, pinned=public_extra)
    result["stage2_spec"] = os.path.relpath(spec_path, _REPO)
    spec_arg = os.path.relpath(spec_path, _REPO)
    if spec_arg.startswith(os.pardir + os.sep):
        spec_arg = os.path.abspath(spec_path)
    for entry in report.get("ranked") or []:
        if entry.get("key"):
            entry["reproduce"] = [" ".join(shlex.quote(a) for a in (
                "uv", "run", "--no-sync", "python", "backtest/auto_suggest.py", "--spec", spec_arg,
                "--only", str(entry["key"]), "--funding", "charge"))]
    report["baseline_input"] = baseline_input
    write_json_atomic(os.path.join(out_dir, f"stage2.{strategy_id}.json"), report)
    result["evidence_dir"] = os.path.relpath(published, _REPO)
    result["status"] = "ranked"
    result["correction"] = report.get("correction")
    result["stage2_exit_code"] = report.get("_exit_code")
    window_keys = list(args.windows)
    dataset_keys = [k for _, _, k, _ in datasets]
    by_key = {f"gate.{row['key']}": row for row in valid}
    ranked = [_gate_baseline_row(incumbent)]
    seen = set()
    for entry in report.get("ranked") or []:
        row = by_key.get(entry.get("key"))
        if row is None or entry["key"] in seen:
            continue
        seen.add(entry["key"])
        identity = {
            "run_id": run.run_id, "strategy_id": strategy_id, "baseline_digest": projection_digest,
            "baseline_defaults": "user", "pinned_digest": pinned_digest,
            "execution_context_digest": context_digest, "capital": float(args.capital),
            "windows": {w: [pinned["windows"][w]["start"], pinned["windows"][w]["end"]] for w in window_keys},
            "datasets": dataset_keys, "funding_mode": "charge",
            "incumbent_allowed_regimes": authored, "candidate_allowed_regimes": row["allowed_regimes"],
            "candidate_key": row["key"], "inference_digest": gp.inference_digest(inference),
        }
        reasons = tg.completeness(entry, window_keys, dataset_keys, identity)
        out = {"key": row["key"], "verdict": entry.get("verdict"), "label": _gate_label(row),
               "allowed_regimes": row["allowed_regimes"], "effective": row["effective"],
               "added": row["added"], "removed": row["removed"], "toggle": row.get("toggle"),
               "spec": {"allowed_regimes": row["allowed_regimes"]}, "evidence": entry.get("evidence"),
               "limitations": list(entry.get("limitations") or []) + result["limitations"],
               "completeness": {"complete": not reasons, "reasons": reasons}}
        if reasons:
            out["stage2_verdict"] = out["verdict"]
            out["verdict"] = "inconclusive"
        elif out["verdict"] == "survivor" and row["promotion_eligible"]:
            out["patch"] = tg.build_gate_patch(strategy_id, snapshot.raw, row)
        ranked.append(out)
    for key_, row in by_key.items():
        if key_ not in seen:
            ranked.append({"key": row["key"], "verdict": "inconclusive", "label": _gate_label(row),
                           "allowed_regimes": row["allowed_regimes"], "effective": row["effective"],
                           "added": row["added"], "removed": row["removed"],
                           "spec": {"allowed_regimes": row["allowed_regimes"]}, "evidence": None,
                           "limitations": list(result["limitations"]),
                           "completeness": {"complete": False, "reasons": ["missing_stage2_entry"]}})
    result["ranked"] = ranked
    result["survivors"] = [r for r in ranked if r.get("verdict") == "survivor" and r.get("patch")]
    return result


def _exit_baseline_row(incumbent: dict) -> dict:
    return {"key": "baseline", "verdict": "incumbent", "label": tx.stack_label(incumbent),
            "identity": tx.stack_identity(incumbent), "spec": tx.stack_spec(incumbent)}


def _write_exit_spec(spec_path, strategy_id, registry, args, datasets, family_size, chosen,
                     resolution, run, *, baseline, pinned) -> None:
    m6 = {"baseline_config": baseline, "strategy_id": strategy_id, "baseline_defaults": "user",
          "run_id": run.run_id, "capital": float(args.capital),
          "candidate_close_variants": [
              {"key": row["key"], "candidate_close": [stack["close_strategy"]],
               "candidate_stops": {stack["stop_key"]: stack["stop_value"]},
               "hypothesis": row["label"]}
              for row, stack in chosen]}
    if resolution.get("comparison_mode") is not None:
        m6["comparison_mode"] = resolution["comparison_mode"]
    if pinned:
        m6.update(pinned)
    else:
        m6["dry_run"] = True
    spec = {
        "study": f"tune_live_{strategy_id}_exit",
        "registry": registry,
        "harnesses": ["m6"],
        "windows": list(args.windows),
        "datasets": [cli for _, _, _, cli in datasets],
        "correction": {"method": "benjamini_hochberg", "alpha": args.alpha,
                       "family_size": int(family_size)},
        "candidates": [],
        "m6": m6,
    }
    write_json_atomic(spec_path, spec)


def run_exit_stage2(spec_path: str, out_json: str, private_dir: str, jobs: int) -> dict:
    return _run_private_stage2(spec_path, out_json, private_dir, jobs)


def run_gate_stage2(spec_path: str, out_json: str, private_dir: str, jobs: int) -> dict:
    return _run_private_stage2(spec_path, out_json, private_dir, jobs)


def _run_private_stage2(spec_path: str, out_json: str, private_dir: str, jobs: int) -> dict:
    previous = auto_suggest.HARNESS_ENV
    auto_suggest.HARNESS_ENV = tx.worker_env()
    try:
        rc = auto_suggest.main([
            "--spec", spec_path, "--json", out_json,
            "--out-dir", os.path.join(private_dir, "harness_runs"),
            "--jobs", str(jobs), "--funding", "charge",
        ])
    finally:
        auto_suggest.HARNESS_ENV = previous
    with open(out_json) as fh:
        report = json.load(fh)
    report["_exit_code"] = int(rc)
    return report


def check_destinations(snapshot: ConfigSnapshot, out_dir: str, json_out: Optional[str],
                       strategy_ids: list) -> list:
    errors = []
    out_real = os.path.realpath(out_dir)
    cfg_real = snapshot.realpath

    def aliases_config(path: str) -> bool:
        if os.path.realpath(path) == cfg_real:
            return True
        try:
            st = os.stat(path)
        except FileNotFoundError:
            return False
        return (st.st_dev, st.st_ino) == snapshot.identity

    if out_real == cfg_real or aliases_config(out_dir):
        errors.append(f"--out-dir {out_dir} is the input config")
    lowered = {}
    for sid in strategy_ids:
        if not SAFE_ARTIFACT_NAME.fullmatch(sid) or ".." in sid:
            errors.append(f"strategy id {sid!r} is not a safe artifact file name")
            continue
        prev = lowered.setdefault(sid.lower(), sid)
        if prev != sid:
            errors.append(f"strategy ids {prev!r} and {sid!r} map to the same artifact file names")
    managed = [os.path.join(out_dir, "tune_live.progress.json"), os.path.join(out_dir, "harness_runs")]
    if json_out is None:
        managed.append(os.path.join(out_dir, "tune_live.artifact.json"))
    for sid in strategy_ids:
        if SAFE_ARTIFACT_NAME.fullmatch(sid) and ".." not in sid:
            managed += [os.path.join(out_dir, f"suggest.{sid}.json"),
                        os.path.join(out_dir, f"stage2.{sid}.json")]
    for path in managed:
        real = os.path.realpath(path)
        if not real.startswith(out_real + os.sep):
            errors.append(f"managed artifact {path} resolves outside the run directory")
        if os.path.islink(path):
            errors.append(f"managed artifact {path} is a symlink")
        if aliases_config(path):
            errors.append(f"managed artifact {path} aliases the input config")
    if json_out is not None:
        if aliases_config(json_out):
            errors.append(f"--json {json_out} aliases the input config")
        if os.path.realpath(json_out) in {os.path.realpath(p) for p in managed}:
            errors.append(f"--json {json_out} collides with a managed artifact")
        if os.path.isdir(json_out):
            errors.append(f"--json {json_out} is a directory")
    return errors


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser()
    add_engine_arguments(p)
    p.add_argument("--config", required=True, help="Path to a live go-trader config.json")
    p.add_argument("--strategy", action="append", default=None,
                   help="Strategy id to tune; repeat for a subset (default: every strategy in the config)")
    p.add_argument("--registry", choices=["auto", "spot", "futures"],
                   default="auto",
                   help="Registry selection (default: auto from each strategy "
                        "type); spot/futures overrides the whole run")
    p.add_argument("--datasets", default=None,
                   help="Stage-2 datasets, comma list SYMBOL:TIMEFRAME "
                        "(default: the strategy's own market)")
    p.add_argument("--windows", default=None,
                   help=f"Stage-2 evidence windows, comma list "
                        f"(default: {','.join(DEFAULT_STAGE2_WINDOWS)})")
    p.add_argument("--param", action="append", default=None, metavar="NAME=V1,V2",
                   help="Override one param's search values (single-strategy runs "
                        "only). Repeatable. Replaces the auto neighborhood.")
    p.add_argument("--overrides", default=None,
                   help="Path to a JSON overrides file: {strategy_id: {params: "
                        "{name: [values]}, freeze: [names]}} (fleet runs).")
    p.add_argument("--neighborhood-steps", type=int, default=0, dest="neighborhood_steps",
                   help="Perturbation steps each side of the live value added to "
                        "the DEFAULT_PARAM_RANGES neighborhood (0 = range + live "
                        "value only).")
    p.add_argument("--step-frac", type=float, default=0.25, dest="step_frac",
                   help="Relative perturbation step size (default 0.25).")
    p.add_argument("--splits", type=int, default=DEFAULT_SPLITS,
                   help="Walk-forward splits for stage 1")
    p.add_argument("--capital", type=float, default=DEFAULT_CAPITAL)
    p.add_argument("--optimize-metric", default=DEFAULT_METRIC, dest="optimize_metric",
                   help="Stage-1 walk-forward selection metric")
    p.add_argument("--alpha", type=float, default=DEFAULT_ALPHA,
                   help="Stage-2 BH correction alpha")
    p.add_argument("--max-candidates", type=int, default=DEFAULT_MAX_CANDIDATES,
                   dest="max_candidates",
                   help="Refuse a strategy whose stage-2 candidate count exceeds "
                        "this (guards the stage-1-skipped full-neighborhood path)")
    p.add_argument("--jobs", type=int, default=4, help="Stage-2 harness parallelism")
    p.add_argument("--funding", choices=["charge", "partial", "off"],
                   default="charge",
                   help="Same funding mode for stage 1 and stage 2")
    p.add_argument("--out-dir", default=None, dest="out_dir",
                   help="Artifact directory (default: <config dir>/tune_live_runs)")
    p.add_argument("--json", default=None, dest="json_out",
                   help="Write the tuning artifact to this path")
    p.add_argument("--dry-run", action="store_true", dest="dry_run",
                   help="Resolve baselines + emit specs, run no harnesses")
    p.add_argument("--verbose", action="store_true", help="Verbose walk-forward output")
    p.add_argument("--dimension", choices=list(DIMENSIONS), default=None,
                   help="Single-strategy research dimension: open (entry params, the default), "
                        "exit (close ladder and scalar ATR stop) or gate (allowed_regimes one-label "
                        "toggles against the incumbent gate)")
    p.add_argument("--scheduler-bin", default=None, dest="scheduler_bin",
                   help=f"go-trader binary whose tuning-validate command checks exit and gate patches "
                        f"(default: ${tx.VALIDATOR_ENV}, else <repo>/go-trader)")
    p.add_argument("--cutoff", default=None,
                   help="Closed-candle cutoff (ISO UTC) that bounds open-ended exit and gate evidence "
                        "windows (default: the last closed grid boundary at least one hour old)")
    p.add_argument("--expected-config-sha256", default=None, dest="expected_config_sha256",
                   help="Refuse to research unless the config file bytes hash to this sha256")
    p.add_argument("--evidence-before", default=None, dest="evidence_before",
                   help="Refuse to research when the earliest scoring window starts before this "
                        "evidence cutoff (ISO UTC)")
    p.add_argument("--improvement-rank", action="store_true", dest="improvement_rank",
                   help="Add the comparable improvement_rank measure to each ranked candidate")
    p.add_argument("--probe-only", action="store_true", dest="probe_only",
                   help="Scheduler compatibility probe: validate the argv shape and the imports and exit 0 "
                        "without reading --config")
    return p


def main(argv=None) -> int:
    args = build_parser().parse_args(argv)
    if args.probe_only:
        print(json.dumps({"contract": "tune_live_v1", "probe": True}))
        return 0
    args.windows = ([w.strip() for w in args.windows.split(",") if w.strip()]
                    if args.windows else list(DEFAULT_STAGE2_WINDOWS))
    args.datasets = ([d.strip() for d in args.datasets.split(",") if d.strip()]
                     if args.datasets else None)

    config_path = os.path.abspath(args.config)
    try:
        snapshot = read_config_snapshot(config_path)
        entries = config_strategy_entries(snapshot, args.strategy)
    except (OSError, ValueError) as exc:
        raise SystemExit(str(exc))
    if args.expected_config_sha256 is not None and snapshot.digest != args.expected_config_sha256:
        raise SystemExit("config changed since the run was admitted: its sha256 is "
                         f"{snapshot.digest}, the admitted config was {args.expected_config_sha256}; "
                         "no research ran")
    try:
        engines = engines_for(args, config_path, snapshot.raw, [entry[0] for entry in entries])
        if "go" in engines.values():
            go_engine()
    except (EngineUnavailable, MixedEngines) as exc:
        raise SystemExit(f"strategy engine: {exc}; no research ran")
    if args.param and len(entries) > 1:
        raise SystemExit("--param applies to a single strategy; use --strategy "
                         "<id>, or --overrides <file> for a fleet run")
    if args.dimension is not None and len(entries) > 1:
        raise SystemExit("--dimension applies to a single strategy; use --strategy <id>, or "
                         "the overrides file's per-strategy dimension for a fleet run")
    stage2_start = earliest_stage2_start(args.windows, M1_WINDOWS)
    if args.evidence_before is not None:
        bound = ti.evidence_cutoff(args.windows)
        if te.to_ms(bound) < te.to_ms(args.evidence_before):
            raise SystemExit(f"the earliest scoring window starts {stage2_start}, before the evidence "
                             f"cutoff {args.evidence_before}; the held-out window would overlap the "
                             "evidence; no research ran")
    if args.datasets:
        try:
            _parse_dataset_keys(args.datasets)
        except ValueError as exc:
            raise SystemExit(str(exc))

    overrides_map = {}
    if args.overrides:
        with open(args.overrides) as fh:
            overrides_map = json.load(fh)
        if not isinstance(overrides_map, dict):
            raise SystemExit("--overrides file must be a JSON object "
                             "{strategy_id: {...}}")
        all_ids = {sid for sid, _, _, _ in config_strategy_entries(snapshot, None)}
        unknown_ids = set(overrides_map) - all_ids
        if unknown_ids:
            raise SystemExit(
                f"--overrides references unknown strategy ids "
                f"{sorted(unknown_ids)}; the config defines {sorted(all_ids)}")

    out_dir = os.path.abspath(args.out_dir or os.path.join(os.path.dirname(config_path),
                                                           "tune_live_runs"))
    problems = check_destinations(snapshot, out_dir, args.json_out,
                                  [sid for sid, _, _, _ in entries])
    if problems:
        raise SystemExit("refusing to write: " + "; ".join(problems))
    os.makedirs(out_dir, exist_ok=True)
    run = RunContext(snapshot, out_dir, args)
    args.run_context = run
    try:
        return _main_run(args, snapshot, config_path, entries, overrides_map, out_dir,
                         engines, run)
    finally:
        run.close()


def _main_run(args, snapshot, config_path, entries, overrides_map, out_dir,
              engines, run) -> int:

    n = len(entries)
    write_progress(out_dir, {"phase": "start", "n_strategies": n,
                             "strategy_index": 0})
    results = []
    for i, (sid, symbol, timeframe, auto_registry) in enumerate(entries):
        write_progress(out_dir, {
            "phase": "tuning", "strategy": sid, "strategy_index": i,
            "n_strategies": n})
        registry = auto_registry if args.registry == "auto" else args.registry
        use_engine(engines[sid])
        res = tune_strategy(snapshot, sid, symbol, timeframe, registry,
                            load_registry(registry), args, overrides_map, out_dir)
        res["strategy_engine"] = engine_identity()
        results.append(res)
        write_progress(out_dir, {
            "phase": "tuned", "strategy": sid, "strategy_index": i + 1,
            "n_strategies": n, "status": res.get("status"),
            "candidates": res.get("n_candidates"),
            "survivors": len(res.get("survivors") or [])})

    artifact = {
        "schema_version": SCHEMA_VERSION,
        "tool": "tune_live",
        "strategy_engine": engine_identity() if len(set(engines.values())) == 1 else {"engine": "per_strategy"},
        "issue": ISSUE,
        "config": config_path,
        "exit_issue": EXIT_ISSUE,
        "gate_issue": GATE_ISSUE,
        "config_digest": snapshot.digest,
        "run_id": run.run_id,
        "dimensions": sorted({r.get("dimension") or "open" for r in results}),
        "registry": args.registry,
        "stage2_windows": args.windows,
        "correction_alpha": args.alpha,
        "footer": FOOTER,
        "close_capability_refusals": sorted(
            r["strategy_id"] for r in results
            if r.get("status") == "close_capability_refused"),
        "strategies": results,
    }
    artifact["requested_set_complete"] = not artifact["close_capability_refusals"]
    write_progress(out_dir, {"phase": "done", "n_strategies": n,
                             "strategy_index": n})

    print(format_summary(artifact))
    json_out = args.json_out or os.path.join(out_dir, "tune_live.artifact.json")
    write_json_atomic(json_out, artifact)
    print(f"\nwrote {json_out}")
    print(FOOTER)
    productive = sum(1 for r in results if r.get("status") in _PRODUCTIVE_STATUSES)
    benign = sum(1 for r in results if r.get("status") in _BENIGN_SKIP_STATUSES)
    failed = len(results) - productive - benign
    return 1 if (results and productive == 0 and failed > 0) else 0


def format_summary(artifact: dict) -> str:
    lines = [f"== tune_live: {os.path.basename(artifact['config'])} "
             f"(schema v{artifact['schema_version']}) =="]
    for r in artifact["strategies"]:
        head = f"  {r['strategy_id']:<28} {r.get('dimension') or 'open':<5} {r.get('status', '?'):<20}"
        if r.get("status") == "ranked":
            nsurv = len(r.get("survivors") or [])
            head += (f" N={r.get('searched_family_size')} "
                     f"cands={r.get('n_candidates')} survivors={nsurv}")
            corr = r.get("correction") or {}
            if corr:
                head += f" [BH m={corr.get('m')} thr={corr.get('effective_threshold')}]"
        elif r.get("error"):
            head += f" {str(r['error'])[:80]}"
        elif r.get("reason"):
            head += f" {r['reason']}"
        lines.append(head)
        for s in r.get("survivors") or []:
            patch = s.get("patch") or {}
            if "open_strategy" in patch:
                change = patch.get("param_changes")
            elif "gate" in patch:
                change = patch.get("gate")
            else:
                change = patch.get("field_changes")
            lines.append(f"      SURVIVOR {s['key']}: {change}")
    if artifact.get("close_capability_refusals"):
        lines.append("")
        lines.append("*** INCOMPLETE — close capability refused: "
                     + ", ".join(artifact["close_capability_refusals"])
                     + "; the surviving set is not a complete tuning of this config ***")
    lines.append("")
    lines.append(FOOTER)
    return "\n".join(lines)


if __name__ == "__main__":
    raise SystemExit(main())
