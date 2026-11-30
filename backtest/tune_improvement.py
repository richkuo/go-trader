#!/usr/bin/env python3
from __future__ import annotations

import copy
import glob
import json
import math
import os
import sys

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.abspath(os.path.join(_THIS_DIR, ".."))
for _p in (_THIS_DIR, os.path.join(_REPO, "shared_tools")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

ALLOWLIST_SCHEMA = "tune_live_improvement_allowlist/v1"
RANK_SCHEMA = "tune_live_improvement_rank/v1"
NORMALIZED_SCHEMA = "tune_live_improvement_overrides/v1"
SURFACES = ("open", "exit", "stop", "regime")
SURFACE_DIMENSION = {"open": "open", "exit": "exit", "stop": "exit", "regime": "gate"}
MAX_VALUES = 16
MAX_EXIT_LEAVES = 48


def _is_number(v) -> bool:
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(float(v))


def _iso_day(value) -> str | None:
    if value is None:
        return None
    s = str(value)
    if len(s) == 10:
        return s + "T00:00:00Z"
    return s


def scoring_windows(windows: list) -> dict:
    from eval_windows import WINDOWS
    out = {}
    for w in windows:
        start, end = WINDOWS[w]
        out[w] = [_iso_day(start), _iso_day(end)]
    return out


def evidence_cutoff(windows: list) -> str:
    import tune_live as tl
    from eval_windows import WINDOWS
    return _iso_day(tl.earliest_stage2_start(windows, WINDOWS))


def _numeric_leaves(node, path=()):
    if isinstance(node, dict):
        for k in sorted(node):
            yield from _numeric_leaves(node[k], path + (str(k),))
    elif isinstance(node, list):
        for i, v in enumerate(node):
            yield from _numeric_leaves(v, path + (i,))
    elif _is_number(node) and float(node) > 0:
        yield path, node


def _path_text(path) -> str:
    return ".".join(str(p) for p in path)


def _parse_path(text: str) -> tuple:
    out = []
    for part in str(text).split("."):
        if part.isdigit():
            out.append(int(part))
        else:
            out.append(part)
    return tuple(out)


def _set_leaf(node, path, value):
    cur = node
    for p in path[:-1]:
        cur = cur[p]
    cur[path[-1]] = value


def _registry(reg_key: str, cache: dict):
    from registry_loader import load_registry
    if reg_key not in cache:
        cache[reg_key] = load_registry(reg_key)
    return cache[reg_key]


def _open_context(snapshot, strategy_id: str, cache: dict) -> dict:
    import tune_live as tl
    entries = tl.config_strategy_entries(snapshot, strategy_id)
    _, _, _, reg_key = entries[0]
    reg_mod = _registry(reg_key, cache)
    adm = tl.admit(snapshot, strategy_id, "open", reg_mod=reg_mod)
    out = {"admission": adm, "reg_mod": reg_mod}
    if not adm["ok"]:
        return out
    resolution = adm["resolution"]
    open_name = resolution["open_strategy"]["name"]
    default_params = dict(reg_mod.STRATEGY_REGISTRY[open_name]["default_params"])
    eff = tl.effective_params(dict(resolution["open_strategy"]["params"]), default_params)
    out.update(open_name=open_name, default_params=default_params, effective=eff)
    return out


def _open_tunables(ctx: dict) -> list:
    from optimizer import DEFAULT_PARAM_RANGES
    row = dict(DEFAULT_PARAM_RANGES.get(ctx["open_name"]) or {})
    out = []
    for p in sorted(ctx["default_params"]):
        d = ctx["default_params"][p]
        v = ctx["effective"].get(p)
        if isinstance(d, bool):
            if not isinstance(v, bool):
                continue
            out.append({"surface": "open", "param": p, "type": "bool", "incumbent": v, "choices": [False, True]})
            continue
        if isinstance(d, int):
            typ = "int"
        elif isinstance(d, float):
            typ = "float"
        else:
            continue
        if not _is_number(v):
            continue
        t = {"surface": "open", "param": p, "type": typ, "incumbent": v}
        vals = [x for x in (row.get(p) or []) if _is_number(x)]
        if vals:
            t["research_range"] = [min(vals), max(vals)]
        out.append(t)
    return out


def _exit_context(snapshot, strategy_id: str) -> dict:
    import tune_live as tl
    import tune_live_exit as tx
    adm = tl.admit(snapshot, strategy_id, "exit")
    out = {"admission": adm}
    if not adm["ok"]:
        return out
    resolution = adm["resolution"]
    ref = (resolution.get("close_strategies") or [None])[0]
    try:
        close = tx.materialize_close(ref)
    except (ValueError, AttributeError) as exc:
        adm.update(ok=False, status="unsupported", reason=f"unsupported_exit_family:{(ref or {}).get('name')}",
                   error=str(exc))
        return out
    key, value = tx.incumbent_owner(resolution)
    out.update(close=close, stop_key=key, stop_value=value,
               incumbent=tx.make_stack(close, key, value, source="incumbent", ladder_factor=1.0, stop_factor=1.0))
    return out


def _exit_tunables(ctx: dict) -> list:
    out = [{"surface": "stop", "param": ctx["stop_key"], "type": "float", "incumbent": ctx["stop_value"],
            "min_exclusive": 0}]
    leaves = list(_numeric_leaves(ctx["close"].get("params") or {}))[:MAX_EXIT_LEAVES]
    for path, v in leaves:
        typ = "int" if isinstance(v, int) else "float"
        out.append({"surface": "exit", "param": _path_text(path), "type": typ, "incumbent": v, "min_exclusive": 0})
    return out


def _gate_context(snapshot, strategy_id: str) -> dict:
    import tune_live as tl
    import tune_live_gate as tg
    adm = tl.admit(snapshot, strategy_id, "gate")
    out = {"admission": adm}
    if not adm["ok"]:
        return out
    resolution = adm["resolution"]
    try:
        vocabulary = tg.gate_vocabulary(resolution)
    except ValueError as exc:
        adm.update(ok=False, status="unsupported", reason="unsupported_gate_vocabulary", error=str(exc))
        return out
    authored = list(resolution.get("allowed_regimes") or [])
    out.update(vocabulary=vocabulary, authored=authored, canonical=tg.canonical_set(authored),
               on_failure=resolution.get("regime_gate_on_failure") or "open")
    return out


def _gate_tunables(ctx: dict) -> list:
    return [{"surface": "regime", "param": label, "type": "membership", "member": label in ctx["canonical"],
             "choices": ["remove"] if label in ctx["canonical"] else ["add"]}
            for label in ctx["vocabulary"]]


def _dimension_row(adm: dict, tunables: list | None) -> dict:
    if adm["ok"] and tunables:
        return {"supported": True, "status": "supported", "reason": "", "tunables": tunables}
    if adm["ok"]:
        return {"supported": False, "status": "unsupported", "reason": "no_tunable_field", "tunables": []}
    return {"supported": False, "status": adm.get("status") or "unsupported",
            "reason": str(adm.get("reason") or adm.get("error") or ""), "tunables": []}


def allowlist(snapshot, strategy_ids: list) -> dict:
    import tune_live as tl
    cache = {}
    windows = list(tl.DEFAULT_STAGE2_WINDOWS)
    out = {"schema": ALLOWLIST_SCHEMA, "config_sha256": snapshot.digest,
           "scoring_windows": scoring_windows(windows), "stage2_windows": windows,
           "evidence_cutoff": evidence_cutoff(windows), "max_values": MAX_VALUES,
           "max_candidates": tl.DEFAULT_MAX_CANDIDATES, "strategies": {}}
    for sid in strategy_ids:
        row = {}
        try:
            octx = _open_context(snapshot, sid, cache)
            row["open"] = _dimension_row(octx["admission"], _open_tunables(octx) if octx["admission"]["ok"] else None)
            ectx = _exit_context(snapshot, sid)
            row["exit"] = _dimension_row(ectx["admission"], _exit_tunables(ectx) if ectx["admission"]["ok"] else None)
            gctx = _gate_context(snapshot, sid)
            row["gate"] = _dimension_row(gctx["admission"], _gate_tunables(gctx) if gctx["admission"]["ok"] else None)
            out["strategies"][sid] = {"ok": True, "dimensions": row}
        except Exception as exc:
            out["strategies"][sid] = {"ok": False, "error": snapshot.redact(f"{type(exc).__name__}: {exc}")[:500],
                                      "dimensions": {}}
    return out


class ProposalError(ValueError):
    pass


def _scalar_ok(v) -> bool:
    return isinstance(v, bool) or isinstance(v, str) or _is_number(v)


def _distinct(values: list) -> list:
    seen = []
    keys = set()
    for v in values:
        k = json.dumps(v, sort_keys=True)
        if k not in keys:
            keys.add(k)
            seen.append(v)
    return seen


def _coerce_number(typ: str, v):
    if typ == "int":
        if isinstance(v, bool) or not _is_number(v) or float(v) != int(float(v)):
            raise ProposalError(f"value {v!r} must be a whole number")
        return int(v)
    if typ == "float":
        if isinstance(v, bool) or not _is_number(v):
            raise ProposalError(f"value {v!r} must be a finite number")
        return float(v)
    if typ == "bool":
        if not isinstance(v, bool):
            raise ProposalError(f"value {v!r} must be true or false")
        return v
    raise ProposalError(f"unsupported value type {typ}")


def normalize_proposal(snapshot, strategy_id: str, change: dict, max_candidates: int, cache: dict | None = None) -> dict:
    cache = {} if cache is None else cache
    surface = change.get("surface")
    param = change.get("param")
    values = change.get("values")
    if surface not in SURFACES:
        raise ProposalError(f"unknown surface {surface!r}")
    if not isinstance(param, str) or not param:
        raise ProposalError("param must be a non-empty string")
    if not isinstance(values, list) or not values or len(values) > MAX_VALUES:
        raise ProposalError(f"values must hold 1 to {MAX_VALUES} scalars")
    if not all(_scalar_ok(v) for v in values):
        raise ProposalError("values must be finite scalars")
    if len(_distinct(values)) != len(values):
        raise ProposalError("values repeat a value")
    if surface == "open":
        return _normalize_open(snapshot, strategy_id, param, values, max_candidates, cache)
    if surface in ("exit", "stop"):
        return _normalize_exit(snapshot, strategy_id, surface, param, values, max_candidates)
    return _normalize_gate(snapshot, strategy_id, param, values)


def _normalize_open(snapshot, strategy_id, param, values, max_candidates, cache) -> dict:
    ctx = _open_context(snapshot, strategy_id, cache)
    adm = ctx["admission"]
    if not adm["ok"]:
        raise ProposalError(f"open research is unsupported: {adm.get('reason') or adm.get('error') or adm.get('status')}")
    tun = {t["param"]: t for t in _open_tunables(ctx)}
    if param not in tun:
        raise ProposalError(f"open parameter {param!r} is not an allowed tunable")
    typ = tun[param]["type"]
    incumbent = tun[param]["incumbent"]
    reg_mod, open_name = ctx["reg_mod"], ctx["open_name"]
    coerced = []
    for v in values:
        c = _coerce_number(typ, v)
        try:
            reg_mod.validate_param_value(open_name, param, c)
            reg_mod.validate_params(open_name, {**ctx["effective"], param: c}, ctx["default_params"])
        except ValueError as exc:
            raise ProposalError(f"{param}={v!r} is rejected: {str(exc)[:300]}")
        coerced.append(c)
    coerced = _distinct(coerced)
    alternatives = [c for c in coerced if c != incumbent]
    if not alternatives:
        raise ProposalError("the proposal holds only the incumbent value")
    grid = list(coerced)
    family = len(_distinct(alternatives)) + 1
    if family > max_candidates:
        raise ProposalError(f"the candidate family has {family} members, above the cap of {max_candidates}")
    freeze = sorted(p for p in ctx["default_params"] if p != param)
    return {"dimension": "open", "override": {"params": {param: grid}, "freeze": freeze},
            "candidates": family, "incumbent": incumbent, "type": typ}


def _normalize_exit(snapshot, strategy_id, surface, param, values, max_candidates) -> dict:
    import tune_live_exit as tx
    ctx = _exit_context(snapshot, strategy_id)
    adm = ctx["admission"]
    if not adm["ok"]:
        raise ProposalError(f"exit research is unsupported: {adm.get('reason') or adm.get('error') or adm.get('status')}")
    tun = {(t["surface"], t["param"]): t for t in _exit_tunables(ctx)}
    if (surface, param) not in tun:
        raise ProposalError(f"{surface} field {param!r} is not an allowed tunable")
    t = tun[(surface, param)]
    incumbent = ctx["incumbent"]
    entries = []
    identities = {tx.stack_identity(incumbent)}
    for v in values:
        c = _coerce_number(t["type"], v)
        if not (float(c) > 0):
            raise ProposalError(f"{param}={v!r} must be positive")
        close = copy.deepcopy(ctx["close"])
        stop_value = ctx["stop_value"]
        if surface == "stop":
            stop_value = float(c)
        else:
            _set_leaf(close["params"], _parse_path(param), c)
        entry = {"close_strategy": close, ctx["stop_key"]: stop_value}
        try:
            items = tx.parse_exit_grid([entry], incumbent)
            stack = tx.normalize_grid_entry(items[0], incumbent)
        except ValueError as exc:
            raise ProposalError(f"{param}={v!r} is rejected: {str(exc)[:300]}")
        ident = tx.stack_identity(stack)
        if ident in identities:
            continue
        identities.add(ident)
        entries.append(entry)
    if not entries:
        raise ProposalError("the proposal holds only the incumbent value")
    family = len(entries) + 1
    if family > max_candidates:
        raise ProposalError(f"the candidate family has {family} members, above the cap of {max_candidates}")
    return {"dimension": "exit", "override": {"dimension": "exit", "exit_grid": entries},
            "candidates": family, "incumbent": t["incumbent"], "type": t["type"]}


def _normalize_gate(snapshot, strategy_id, param, values) -> dict:
    import tune_live_gate as tg
    ctx = _gate_context(snapshot, strategy_id)
    adm = ctx["admission"]
    if not adm["ok"]:
        raise ProposalError(f"gate research is unsupported: {adm.get('reason') or adm.get('error') or adm.get('status')}")
    if param not in ctx["vocabulary"]:
        raise ProposalError(f"regime label {param!r} is not in the gate vocabulary")
    if len(values) != 1 or values[0] not in ("add", "remove"):
        raise ProposalError("a regime proposal changes one label: values must be [\"add\"] or [\"remove\"]")
    member = param in ctx["canonical"]
    if values[0] == "add" and member:
        raise ProposalError(f"label {param!r} is already allowed; the proposal holds only the incumbent")
    if values[0] == "remove" and not member:
        raise ProposalError(f"label {param!r} is not allowed now; the proposal holds only the incumbent")
    labels = [v for v in ctx["canonical"] if v != param] if member else ctx["canonical"] + [param]
    labels = tg.canonical_set(labels)
    if not labels:
        raise ProposalError("removing the last allowed label turns the gate off, which gate research does not test")
    try:
        grid = tg.parse_gate_grid([labels], ctx["vocabulary"])
        rows = tg.grid_candidates(grid, ctx["authored"], ctx["vocabulary"], ctx["on_failure"])
    except ValueError as exc:
        raise ProposalError(f"the gate change is rejected: {str(exc)[:300]}")
    if not rows or rows[0].get("reasons") or rows[0].get("status") != "pending":
        reasons = ", ".join(rows[0].get("reasons") or [rows[0].get("status") or ""]) if rows else "no candidate"
        raise ProposalError(f"the gate change is rejected: {reasons}")
    return {"dimension": "gate", "override": {"dimension": "gate", "gate_grid": [labels]},
            "candidates": 2, "incumbent": member, "type": "membership"}


def _finite(v) -> bool:
    return _is_number(v)


def _rank_from_cells(cells: list, expected: int) -> dict:
    problems = sorted({p for c in cells for p in c.get("problems", [])})
    if len(cells) != expected:
        problems.append("missing_cells")
    diffs = [c["diff"] for c in cells if c.get("diff") is not None]
    complete = not problems and len(diffs) == expected and expected > 0
    out = {"schema": RANK_SCHEMA, "unit": "percentage_points", "aggregation": "equal_weight_mean",
           "basis": "candidate_minus_incumbent_net_return", "cells": cells, "complete": complete,
           "value": None, "problems": sorted(set(problems))}
    if complete:
        value = sum(diffs) / len(diffs)
        if math.isfinite(value):
            out["value"] = round(value, 10)
        else:
            out["complete"] = False
            out["problems"].append("non_finite")
    return out


def _read_json(path: str):
    try:
        with open(path) as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return None


def _m1_returns(payload) -> dict:
    out = {}
    if not isinstance(payload, dict):
        return out
    for score in payload.get("window_scores") or []:
        w = score.get("window")
        for row in score.get("rows") or []:
            leg = row.get("leg")
            ds = row.get("dataset")
            if not isinstance(leg, dict):
                out[(w, ds)] = None
                continue
            out[(w, ds)] = {"ret": leg.get("return_pct"), "funding_incomplete": bool(leg.get("funding_incomplete"))}
    return out


def attach_open_rank(result: dict, runs: str, windows: list, datasets: list) -> None:
    from eval_windows import dataset_key
    keys = []
    for d in datasets:
        sym, _, tf = str(d).rpartition(":")
        keys.append(dataset_key(sym, tf))
    ranked = result.get("ranked") or []
    returns_by_key = {
        row["key"]: _m1_returns(_read_json(os.path.join(runs, f"{row['key']}.m1.json")))
        for row in ranked
        if ((row.get("evidence") or {}).get("m1") or {}).get("status") == "ok"
    }
    base = returns_by_key.get("baseline", {})
    for row in ranked:
        if row.get("key") == "baseline":
            continue
        cand = returns_by_key.get(row.get("key"), {})
        cells = []
        for w in windows:
            for ds in keys:
                cell = {"window": w, "dataset": ds, "diff": None, "problems": []}
                c, b = cand.get((w, ds)), base.get((w, ds))
                if c is None or b is None:
                    cell["problems"].append("missing_cell")
                elif c["funding_incomplete"] or b["funding_incomplete"]:
                    cell["problems"].append("funding_incomplete")
                elif not (_finite(c["ret"]) and _finite(b["ret"])):
                    cell["problems"].append("non_finite")
                else:
                    cell["candidate_return_pct"] = float(c["ret"])
                    cell["incumbent_return_pct"] = float(b["ret"])
                    cell["diff"] = float(c["ret"]) - float(b["ret"])
                cells.append(cell)
        row["improvement_rank"] = _rank_from_cells(cells, len(windows) * len(keys))


def attach_exit_rank(result: dict, private_dir: str, windows: list, dataset_keys: list) -> None:
    runs = os.path.join(private_dir, "harness_runs")
    for row in result.get("ranked") or []:
        if row.get("key") == "baseline":
            continue
        matches = sorted(glob.glob(os.path.join(runs, f"m6.{glob.escape(str(row.get('key')))}.m6.json")))
        payload = _read_json(matches[0]) if len(matches) == 1 else None
        results = (payload or {}).get("results") or {}
        cells = []
        for w in windows:
            by_ds = {d.get("dataset"): d for d in (results.get(w) or []) if isinstance(d, dict)}
            for ds in dataset_keys:
                cell = {"window": w, "dataset": ds, "diff": None, "problems": []}
                d = by_ds.get(ds)
                if d is None:
                    cell["problems"].append("missing_cell")
                else:
                    c = (d.get("candidate_arm") or {}).get("total_return_pct")
                    b = (d.get("control_arm") or {}).get("total_return_pct")
                    if d.get("funding_incomplete"):
                        cell["problems"].append("funding_incomplete")
                    elif not (_finite(c) and _finite(b)):
                        cell["problems"].append("non_finite")
                    else:
                        cell["candidate_return_pct"] = float(c)
                        cell["incumbent_return_pct"] = float(b)
                        cell["diff"] = float(c) - float(b)
                cells.append(cell)
        row["improvement_rank"] = _rank_from_cells(cells, len(windows) * len(dataset_keys))


def attach_gate_rank(result: dict, windows: list, dataset_keys: list) -> None:
    for row in result.get("ranked") or []:
        if row.get("key") == "baseline":
            continue
        data = (((row.get("evidence") or {}).get("gate_ab") or {}).get("data")) or {}
        cells = []
        for w in windows:
            by_ds = {c.get("dataset"): c for c in ((data.get(w) or {}).get("cells") or []) if isinstance(c, dict)}
            for ds in dataset_keys:
                cell = {"window": w, "dataset": ds, "diff": None, "problems": []}
                c = by_ds.get(ds)
                if c is None:
                    cell["problems"].append("missing_cell")
                else:
                    arms = c.get("arms") or {}
                    rc = (arms.get("candidate") or {}).get("return")
                    ri = (arms.get("incumbent") or {}).get("return")
                    rec = c.get("reconciliation") or {}
                    if c.get("funding_incomplete"):
                        cell["problems"].append("funding_incomplete")
                    elif not rec.get("ok"):
                        cell["problems"].append("unreconciled")
                    elif not (_finite(rc) and _finite(ri)):
                        cell["problems"].append("non_finite")
                    else:
                        cell["candidate_return_pct"] = float(rc) * 100.0
                        cell["incumbent_return_pct"] = float(ri) * 100.0
                        cell["diff"] = (float(rc) - float(ri)) * 100.0
                cells.append(cell)
        row["improvement_rank"] = _rank_from_cells(cells, len(windows) * len(dataset_keys))
