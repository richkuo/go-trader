#!/usr/bin/env python3
from __future__ import annotations

import copy
import math
import os
import sys
from typing import Optional

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.abspath(os.path.join(_THIS_DIR, ".."))
for _p in (_THIS_DIR, os.path.join(_REPO, "shared_tools")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

import tune_live_exit as tx

GATE_ISSUE = 2189
GATE_BASELINE_SCHEMA = "tune_live_gate_baseline/v1"
GATE_VALIDATOR_CAPABILITY = "go-trader-capability:tuning-validate-gate-v1"
GATE_HARNESS = "gate_ab"


def _allows(allowed, label: str, on_failure: str) -> bool:
    from regime import regime_label_allows_entry
    return regime_label_allows_entry(allowed, label, on_failure)


def gate_vocabulary(resolution: dict) -> list:
    plan = resolution.get("regime_label_windows") or {}
    vocab = (plan.get("vocabularies") or {}).get("gate")
    if not vocab:
        raise ValueError("the resolved regime plan has no gate vocabulary")
    return sorted(str(v) for v in vocab)


def canonical_set(labels) -> list:
    from regime import RANGING_DIRECTIONAL_BARE, RANGING_DIRECTIONAL_SUBS
    out = sorted({str(v) for v in labels or []})
    if RANGING_DIRECTIONAL_BARE in out:
        out = [v for v in out if v not in RANGING_DIRECTIONAL_SUBS]
    return out


def effective_set(labels, vocabulary: list, on_failure: str = "open") -> list:
    allowed = list(labels or [])
    if not allowed:
        return list(vocabulary)
    return [v for v in vocabulary if _allows(allowed, v, on_failure)]


def gate_refusal(resolution: dict) -> Optional[str]:
    if not resolution.get("regime_enabled") or not resolution.get("allowed_regimes"):
        return "unsupported_gate_off"
    return None


def _row(key: str, labels: list, vocabulary: list, incumbent_effective: list, on_failure: str,
         source: str, toggle: Optional[dict]) -> dict:
    eff = effective_set(labels, vocabulary, on_failure)
    return {"key": key, "allowed_regimes": list(labels), "effective": eff,
            "added": sorted(set(eff) - set(incumbent_effective)),
            "removed": sorted(set(incumbent_effective) - set(eff)),
            "source": source, "toggle": toggle, "reasons": [], "promotion_eligible": False}


def one_toggle_neighbors(incumbent: list, vocabulary: list, on_failure: str = "open") -> list:
    base = canonical_set(incumbent)
    inc_eff = effective_set(base, vocabulary, on_failure)
    out = []
    for label in vocabulary:
        if label in base:
            labels = canonical_set([v for v in base if v != label])
            toggle = {"remove": label}
        else:
            labels = canonical_set(base + [label])
            toggle = {"add": label}
        out.append((labels, toggle, inc_eff))
    return out


def default_candidates(incumbent: list, vocabulary: list, on_failure: str = "open") -> list:
    rows = []
    for i, (labels, toggle, inc_eff) in enumerate(one_toggle_neighbors(incumbent, vocabulary, on_failure)):
        rows.append(_row(f"g{i}", labels, vocabulary, inc_eff, on_failure, "default_grid", toggle))
    return _classify(rows, effective_set(canonical_set(incumbent), vocabulary, on_failure))


def parse_gate_grid(grid, vocabulary: list) -> list:
    if not isinstance(grid, list) or not grid:
        raise ValueError("gate_grid must be a non-empty list of non-empty label lists")
    known = set(vocabulary)
    out = []
    for i, entry in enumerate(grid):
        ctx = f"gate_grid[{i}]"
        if not isinstance(entry, list) or not entry:
            raise ValueError(f"{ctx} must be a non-empty list of regime labels")
        for label in entry:
            if not isinstance(label, str) or not label.strip():
                raise ValueError(f"{ctx} labels must be non-empty strings")
            if label not in known:
                raise ValueError(f"{ctx} label {label!r} is not in the gate vocabulary {sorted(known)}")
        if len(set(entry)) != len(entry):
            raise ValueError(f"{ctx} repeats a label")
        out.append(list(entry))
    return out


def grid_candidates(grid: list, incumbent: list, vocabulary: list, on_failure: str = "open") -> list:
    neighbors = {}
    for labels, toggle, _ in one_toggle_neighbors(incumbent, vocabulary, on_failure):
        if labels:
            neighbors.setdefault(tuple(effective_set(labels, vocabulary, on_failure)), toggle)
    inc_eff = effective_set(canonical_set(incumbent), vocabulary, on_failure)
    rows = []
    for i, entry in enumerate(grid):
        labels = canonical_set(entry)
        eff = tuple(effective_set(labels, vocabulary, on_failure))
        row = _row(f"g{i}", labels, vocabulary, inc_eff, on_failure, f"gate_grid[{i}]", neighbors.get(eff))
        row["authored"] = list(entry)
        if eff not in neighbors and list(eff) != inc_eff:
            row["reasons"].append("not_one_toggle_neighbor")
        rows.append(row)
    return _classify(rows, inc_eff)


def _classify(rows: list, incumbent_effective: list) -> list:
    seen = {tuple(incumbent_effective): "baseline"}
    for row in rows:
        if not row["allowed_regimes"]:
            row["status"] = "invalid"
            row["reasons"].append("empty_allowed_set")
            continue
        if row["reasons"]:
            row["status"] = "invalid"
            continue
        eff = tuple(row["effective"])
        if eff in seen:
            row["status"] = "incumbent_equivalent" if seen[eff] == "baseline" else "duplicate"
            row["duplicate_of"] = seen[eff]
            continue
        seen[eff] = row["key"]
        row["status"] = "pending"
    return rows


def apply_gate_patch(raw_cfg: dict, strategy_id: str, labels: list) -> dict:
    out = copy.deepcopy(raw_cfg)
    for sc in out.get("strategies") or []:
        if isinstance(sc, dict) and sc.get("id") == strategy_id:
            sc["allowed_regimes"] = list(labels)
            return out
    raise ValueError(f"no strategy with id={strategy_id!r}")


def python_gate_patch_check(raw_cfg: dict, label: str, strategy_id: str, labels: list,
                            incumbent: dict, fingerprint) -> Optional[str]:
    from backtester import CloseCapabilityError
    from run_backtest import load_strategy_config_data
    try:
        res = load_strategy_config_data(apply_gate_patch(raw_cfg, strategy_id, labels), label, strategy_id,
                                        inject_user_defaults=True)
    except (CloseCapabilityError, ValueError) as exc:
        return f"config_rule:{exc}"
    if list(res.get("allowed_regimes") or []) != list(labels):
        return "effective_gate_mismatch"
    restored = dict(res, allowed_regimes=incumbent.get("allowed_regimes"))
    if fingerprint(restored) != fingerprint(incumbent):
        return "gate_patch_side_change"
    return None


def go_gate(report: dict) -> dict:
    return dict(report.get("gate") or {})


def go_matches_incumbent(report: dict, resolution: dict, vocabulary: list) -> Optional[str]:
    gate = go_gate(report)
    if not gate:
        return "go_incumbent_gate_mismatch:no_gate_report"
    if not gate.get("regime_enabled"):
        return "go_incumbent_gate_mismatch:regime_disabled"
    if list(gate.get("allowed_regimes") or []) != list(resolution.get("allowed_regimes") or []):
        return "go_incumbent_gate_mismatch:allowed_regimes"
    if sorted(gate.get("gate_vocabulary") or []) != list(vocabulary):
        return "go_incumbent_gate_mismatch:vocabulary"
    if (gate.get("gate_on_failure") or "open") != (resolution.get("regime_gate_on_failure") or "open"):
        return "go_incumbent_gate_mismatch:gate_on_failure"
    return None


def go_matches_candidate(report: dict, incumbent_report: dict, labels: list) -> Optional[str]:
    gate, base = go_gate(report), go_gate(incumbent_report)
    if list(gate.get("allowed_regimes") or []) != list(labels):
        return "go_effective_gate_mismatch:allowed_regimes"
    for key in ("regime_enabled", "gate_window", "gate_classifier", "gate_vocabulary", "gate_on_failure"):
        if tx.canonical(gate.get(key)) != tx.canonical(base.get(key)):
            return f"go_gate_side_change:{key}"
    for key in ("close_strategy", "close_profile", "stop", "type", "platform"):
        if tx.canonical(report.get(key)) != tx.canonical(incumbent_report.get(key)):
            return f"go_gate_side_change:{key}"
    return None


def build_gate_patch(strategy_id: str, raw_cfg: dict, row: dict) -> dict:
    sc = next(s for s in raw_cfg.get("strategies") or [] if isinstance(s, dict) and s.get("id") == strategy_id)
    authored = copy.deepcopy(sc["allowed_regimes"]) if "allowed_regimes" in sc else "<absent>"
    return {
        "strategy_id": strategy_id,
        "gate": {"allowed_regimes": sorted(row["allowed_regimes"])},
        "field_changes": {"allowed_regimes": {"from": authored, "to": sorted(row["allowed_regimes"])}},
        "effective_change": {"added": list(row["added"]), "removed": list(row["removed"])},
    }


def _finite(v) -> bool:
    return isinstance(v, (int, float)) and not isinstance(v, bool) and math.isfinite(float(v))


def completeness(entry: dict, windows: list, datasets: list, identity: dict) -> list:
    evidence = (entry.get("evidence") or {}).get(GATE_HARNESS) or {}
    if evidence.get("status") != "ok":
        return [f"worker_status:{evidence.get('status')}"]
    reasons = []
    got = evidence.get("identity") or {}
    for key, want in identity.items():
        if tx.canonical(got.get(key)) != tx.canonical(want):
            reasons.append(f"identity_mismatch:{key}")
    data = evidence.get("data") or {}
    extra = sorted(set(data) - set(windows))
    if extra:
        reasons.append(f"unexpected_windows:{extra}")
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
            if cell.get("status") != "ok":
                reasons.append(f"cell_{cell.get('status')}:{w}:{ds}")
                continue
            if not _finite(cell.get("p")):
                reasons.append(f"missing_p_value:{w}:{ds}")
            if not _finite(cell.get("effect")):
                reasons.append(f"missing_effect:{w}:{ds}")
            if not (isinstance(cell.get("n"), int) and cell["n"] > 0):
                reasons.append(f"no_paired_sample:{w}:{ds}")
            ev = cell.get("evidence") or {}
            if cell.get("funding_incomplete") or ev.get("source") != "pinned" \
                    or not (ev.get("funding") or {}).get("complete"):
                reasons.append(f"funding_unproven:{w}:{ds}")
            if not (ev.get("gate_readiness") or {}).get("complete"):
                reasons.append(f"gate_readiness_unproven:{w}:{ds}")
            if not (cell.get("reconciliation") or {}).get("ok"):
                reasons.append(f"unreconciled:{w}:{ds}")
    return reasons
