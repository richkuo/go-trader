#!/usr/bin/env python3
from __future__ import annotations

import argparse
import copy
import json
import os
import shlex
import subprocess
import sys
import uuid
from concurrent.futures import ThreadPoolExecutor

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.abspath(os.path.join(_THIS_DIR, ".."))
if _THIS_DIR not in sys.path:
    sys.path.insert(0, _THIS_DIR)

from eval_windows import (
    DATASETS as M1_DATASETS,
    WINDOWS as M1_WINDOWS,
    expand_sweep,
    validate_candidate,
)
from exit_policy_ab import (
    STOP_OWNER_SELECTOR_KEYS,
    candidate_stops_mode,
    is_stop_only_candidate,
    parse_candidate_stops,
    replay_capability,
    resolve_candidate_stop_policy,
    resolve_from_baseline,
)
from regime_stats import benjamini_hochberg
from strategy_engine import add_engine_arguments, engine_identity, evidence_engine, require_same_engine, select_engine

HARNESS_REL = {
    "m1_noise": "backtest/gross_edge_noise.py",
    "m1": "backtest/eval_windows.py",
    "m3": "backtest/exit_diagnostics.py",
    "m5": "backtest/fee_audit.py",
    "m6": "backtest/exit_policy_ab.py",
    "mc": "backtest/monte_carlo.py",
    "gate_ab": "backtest/gate_policy_ab.py",
}
HARNESS_ABS = {k: os.path.join(_REPO, v) for k, v in HARNESS_REL.items()}

KNOWN_HARNESSES = set(HARNESS_REL)
OPEN_HARNESSES = ("m1_noise", "m1", "m3", "m5", "mc")
DEFAULT_HARNESSES = ["m1_noise", "m1", "m3", "m5"]
KNOWN_REGISTRIES = ("spot", "futures")

ADVISORY_HARNESSES = ("mc",)

MC_DEFAULT_N_PATHS = 10000
MC_SCHEME_FOR_COLUMNS = "permute"

VERDICT_ORDER = [
    "survivor",
    "positive_uncorrected_only",
    "positive_but_not_significant",
    "incumbent_stands",
    "inconclusive",
    "noise_gate_blocked",
    "excluded_not_replayable",
    "excluded_close_capability",
    "run_failed",
]

CLOSE_CAPABILITY_ERROR_PREFIX = "close_capability_refused:"

GATE_AB_KEYS = ("baseline_config", "strategy_id", "baseline_defaults", "baseline_digest", "pinned_inputs",
                "pinned_digest", "execution_context", "execution_context_digest", "run_id", "capital",
                "incumbent_allowed_regimes", "inference", "candidates", "dry_run", "comparison_mode",
                "baseline_input")
GATE_AB_REQUIRED = ("baseline_digest", "pinned_inputs", "pinned_digest", "execution_context",
                    "execution_context_digest", "run_id", "capital")
GATE_AB_PATH_KEYS = ("baseline_config", "pinned_inputs", "execution_context")
GATE_WORKER_TIMEOUT_S = 6 * 3600

FOOTER = ("Suggest-only. No config was modified and no live default was written. "
          "Promotion is a human decision.")


def _resolve_ref(ref, spec_dir: str) -> dict:
    if isinstance(ref, dict):
        return copy.deepcopy(ref)
    if isinstance(ref, str):
        path = ref if os.path.isabs(ref) else os.path.join(spec_dir, ref)
        with open(path) as fh:
            return json.load(fh)
    raise ValueError(f"expected an inline object or a filename, got {ref!r}")


def _reject_stop_field_close_refs(close_refs, where: str) -> None:
    for ref in close_refs or []:
        name = ref.get("name") if isinstance(ref, dict) else None
        if name in STOP_OWNER_SELECTOR_KEYS:
            raise ValueError(
                f"{where} uses the stop field {name!r} as a close ref; stop fields are not "
                "close strategies. Set the candidate stop through candidate_stops (an "
                "object with exactly one of stop_loss_atr_mult or trailing_stop_atr_mult, "
                'e.g. {"trailing_stop_atr_mult": 3.0}) or, in close_stack_specs, the '
                "stack-level stop_loss_atr_mult/trailing_stop_atr_mult lists.")


def _validate_m6_variants(m6: dict) -> None:
    variants = []
    for v in m6.get("candidate_close_variants") or []:
        v = dict(v)
        label = "m6 candidate_close_variant " + repr(v.get("key") or "<unkeyed>")
        _reject_stop_field_close_refs(v.get("candidate_close"), label)
        if "candidate_stops" in v:
            try:
                v["candidate_stops"] = parse_candidate_stops(v["candidate_stops"])
            except ValueError as exc:
                raise ValueError(f"{label}: {exc}") from None
        variants.append(v)
    if "candidate_close_variants" in m6:
        m6["candidate_close_variants"] = variants
    for i, stack in enumerate(m6.get("close_stack_specs") or []):
        close = stack.get("close") if isinstance(stack, dict) else None
        if isinstance(close, dict):
            _reject_stop_field_close_refs([close], f"m6 close_stack_specs[{i}].close")


def load_spec(raw: dict, spec_dir: str) -> dict:
    if not isinstance(raw, dict):
        raise ValueError("spec must be a JSON object")

    registry = str(raw.get("registry") or "spot").strip().lower()
    if registry not in KNOWN_REGISTRIES:
        raise ValueError(f"registry must be one of {KNOWN_REGISTRIES}, got {registry!r} "
                         f"(M6 is spot/futures only; perps backtest via the futures registry)")

    harnesses = list(raw.get("harnesses") or DEFAULT_HARNESSES)
    unknown = [h for h in harnesses if h not in KNOWN_HARNESSES]
    if unknown:
        raise ValueError(f"unknown harnesses {unknown}; known: {sorted(KNOWN_HARNESSES)}")

    windows = list(raw.get("windows") or ["is", "oos"])
    bad_windows = [w for w in windows if w not in M1_WINDOWS]
    if bad_windows:
        raise ValueError(f"unknown windows {bad_windows}; known: {list(M1_WINDOWS)}")

    correction = dict(raw.get("correction") or {})
    method = str(correction.get("method") or "benjamini_hochberg")
    if method != "benjamini_hochberg":
        raise ValueError("correction.method must be 'benjamini_hochberg' "
                         "(the only supported family correction, per #1210 scope)")
    alpha = float(correction.get("alpha", 0.05))
    family_size = correction.get("family_size")
    if family_size is not None:
        if isinstance(family_size, bool) or not isinstance(family_size, int):
            raise ValueError(
                "correction.family_size must be an integer (the searched "
                "candidate-family size N for a selection-aware two-stage run; "
                "#1338)")
        if family_size < 1:
            raise ValueError("correction.family_size must be >= 1")

    base = _resolve_ref(raw["base"], spec_dir) if raw.get("base") is not None else None

    candidates = []
    for c in raw.get("candidates") or []:
        if "key" not in c or "candidate" not in c:
            raise ValueError("each candidates[] entry needs 'key' and 'candidate'")
        cand = _resolve_ref(c["candidate"], spec_dir)
        validate_candidate(copy.deepcopy(cand))
        candidates.append({
            "key": c["key"],
            "candidate": cand,
            "harnesses": list(c.get("harnesses") or harnesses),
            "hypothesis": c.get("hypothesis"),
        })

    mc = dict(raw.get("mc") or {})
    if mc:
        unknown_mc = set(mc) - {"kill_switch_pct", "config", "strategy_id",
                                "n_paths"}
        if unknown_mc:
            raise ValueError(f"unknown mc keys {sorted(unknown_mc)}; known: "
                             "kill_switch_pct, config, strategy_id, n_paths")
        if mc.get("kill_switch_pct") is not None and mc.get("config"):
            raise ValueError("mc block sets both 'kill_switch_pct' and "
                             "'config'; they are mutually exclusive threshold "
                             "sources (monte_carlo.py refuses both)")
        if bool(mc.get("config")) != bool(mc.get("strategy_id")):
            raise ValueError("mc 'config' and 'strategy_id' go together (the "
                             "strategy id selects whose max_drawdown_pct "
                             "hierarchy resolves)")
        if mc.get("config"):
            cfg = mc["config"]
            mc["config"] = (cfg if os.path.isabs(cfg)
                            else os.path.join(spec_dir, cfg))
        if mc.get("n_paths") is not None and int(mc["n_paths"]) < 1:
            raise ValueError("mc 'n_paths' must be >= 1")

    m6 = None
    if raw.get("m6") is not None:
        m6 = dict(raw["m6"])
        bc = m6.get("baseline_config")
        if bc and isinstance(bc, str):
            m6["baseline_config"] = (bc if os.path.isabs(bc)
                                     else os.path.join(spec_dir, bc))
        for key in M6_PATH_KEYS:
            value = m6.get(key)
            if value and isinstance(value, str) and not os.path.isabs(value):
                m6[key] = os.path.join(spec_dir, value)
        if bool(m6.get("baseline_config")) == bool(m6.get("incumbent_close")):
            raise ValueError(
                "m6 block needs EXACTLY one of 'baseline_config' (resolve the "
                "live close from a daemon config) or 'incumbent_close' (an "
                "explicit close-ref ladder); got "
                + ("both" if m6.get("baseline_config") else "neither"))
        if not m6.get("strategy_id"):
            if m6.get("close_stack_specs"):
                raise ValueError(
                    "m6 'close_stack_specs' are generated variants that cannot "
                    "carry a per-variant 'strategy_id'; set an m6-level "
                    "'strategy_id' (the open-strategy name, or the config's "
                    "strategy id when using 'baseline_config').")
            for v in m6.get("candidate_close_variants") or []:
                if not v.get("strategy_id"):
                    raise ValueError(
                        "m6 candidate_close_variant "
                        + repr(v.get("key") or "<unkeyed>")
                        + " has no 'strategy_id' and the m6 block sets no "
                        "default; add an m6-level 'strategy_id' or a per-variant "
                        "override (the open-strategy name, or the config's "
                        "strategy id when using 'baseline_config').")
        _validate_m6_variants(m6)

    gate_ab = None
    if raw.get("gate_ab") is not None:
        gate_ab = _load_gate_ab(raw["gate_ab"], spec_dir, windows, raw.get("datasets"),
                                alpha, family_size)

    return {
        "study": str(raw.get("study") or "unnamed_study"),
        "registry": registry,
        "harnesses": harnesses,
        "windows": windows,
        "datasets": raw.get("datasets"),
        "correction": {"method": method, "alpha": alpha,
                       "family_size": family_size},
        "base": base,
        "candidates": candidates,
        "sweep": raw.get("sweep"),
        "gate_variants": raw.get("gate_variants"),
        "m6": m6,
        "gate_ab": gate_ab,
        "mc": mc,
        "spec_dir": spec_dir,
    }


def _load_gate_ab(raw, spec_dir: str, windows: list, datasets, alpha: float, family_size) -> dict:
    from gate_policy_ab import validate_inference
    if not isinstance(raw, dict):
        raise ValueError("gate_ab block must be an object")
    unknown = sorted(set(raw) - set(GATE_AB_KEYS))
    if unknown:
        raise ValueError(f"unknown gate_ab keys {unknown}; known: {list(GATE_AB_KEYS)}")
    block = copy.deepcopy(raw)
    for key in GATE_AB_PATH_KEYS:
        value = block.get(key)
        if value and isinstance(value, str) and not os.path.isabs(value):
            block[key] = os.path.join(spec_dir, value)
    if not block.get("baseline_config") or not block.get("strategy_id"):
        raise ValueError("gate_ab needs baseline_config and strategy_id")
    if (block.get("baseline_defaults") or "user") != "user":
        raise ValueError("gate_ab resolves the incumbent with baseline_defaults user")
    block["baseline_defaults"] = "user"
    if not block.get("dry_run"):
        missing = [k for k in GATE_AB_REQUIRED if block.get(k) in (None, "")]
        if missing:
            raise ValueError(f"gate_ab needs {missing} for a scored run")
    incumbent = block.get("incumbent_allowed_regimes")
    if not isinstance(incumbent, list) or not incumbent or not all(isinstance(v, str) and v for v in incumbent):
        raise ValueError("gate_ab incumbent_allowed_regimes must be a non-empty list of labels")
    candidates = block.get("candidates")
    if not isinstance(candidates, list) or not candidates:
        raise ValueError("gate_ab candidates must be a non-empty list")
    for c in candidates:
        labels = c.get("allowed_regimes") if isinstance(c, dict) else None
        if not isinstance(c, dict) or not c.get("key"):
            raise ValueError("each gate_ab candidate needs a key")
        if (not isinstance(labels, list) or not labels or labels != sorted(set(labels))
                or not all(isinstance(v, str) and v for v in labels)):
            raise ValueError(f"gate_ab candidate {c.get('key')!r} allowed_regimes must be a sorted unique "
                             f"non-empty label list")
    if family_size is None:
        raise ValueError("gate_ab needs correction.family_size (distinct valid alternatives x windows x datasets)")
    n_datasets = len(datasets or [])
    if n_datasets == 0:
        raise ValueError("gate_ab needs explicit datasets")
    if family_size < len(candidates) * len(windows) * n_datasets:
        raise ValueError("correction.family_size is smaller than the gate_ab candidate matrix")
    try:
        block["inference"] = validate_inference(block.get("inference"))
    except ValueError as exc:
        raise ValueError(f"gate_ab inference: {exc}") from None
    if block["inference"]["family_size"] != family_size or block["inference"]["alpha"] != alpha:
        raise ValueError("gate_ab inference family_size and alpha must equal the spec correction")
    return block


def _sanitize_label(label: str) -> str:
    return label.replace("=", "").replace(" ", ".").replace("/", "_")


def _open_entry(key: str, candidate: dict, harnesses: list, hypothesis) -> dict:
    limitations = []
    if "m5" in harnesses and candidate.get("params"):
        limitations.append("m5_params_unaudited")
    return {
        "key": key,
        "kind": "open",
        "candidate": candidate,
        "harnesses": [h for h in harnesses if h in OPEN_HARNESSES],
        "hypothesis": hypothesis,
        "precondition_errors": [],
        "limitations": limitations,
    }


def _incumbent_stop_inputs(m6: dict, strategy_id, comparison_mode) -> tuple:
    if not m6.get("baseline_config"):
        return {}, None
    try:
        resolved = resolve_from_baseline(m6["baseline_config"], strategy_id,
                                         comparison_mode,
                                         inject_user_defaults=m6.get("baseline_defaults") == "user",
                                         expected_digest=m6.get("baseline_digest"))
    except (ValueError, SystemExit) as exc:
        raise ValueError(
            f"m6 candidate_stops replacement needs the incumbent stops from "
            f"{m6['baseline_config']} strategy {strategy_id!r}: {exc}") from None
    from exit_policy_ab import _span_skeleton
    return resolved["stops"], _span_skeleton((resolved["regime_section"] or {}).get("windows")) or None


def _candidate_stop_refusal(close_refs, selection, m6: dict, strategy_id,
                            comparison_mode):
    from backtester import CloseCapabilityError
    incumbent_stops, windows_spec = _incumbent_stop_inputs(m6, strategy_id,
                                                           comparison_mode)
    try:
        resolve_candidate_stop_policy(close_refs, selection, incumbent_stops,
                                      comparison_mode, windows_spec)
    except CloseCapabilityError as exc:
        return exc.to_dict()
    return None


def _exit_ab_entry(key: str, variant: dict, m6: dict) -> dict:
    close_refs = variant.get("candidate_close")
    comparison_mode = variant.get("comparison_mode", m6.get("comparison_mode"))
    strategy_id = variant.get("strategy_id") or m6.get("strategy_id")
    selection = parse_candidate_stops(variant.get("candidate_stops", "inherit"))
    if close_refs is None and isinstance(selection, dict):
        close_refs = []
    errors = []
    replay = replay_capability(close_refs, comparison_mode, selection)
    refusal = replay["refusal"]
    if refusal is None and replay["replayable"] and isinstance(selection, dict):
        refusal = _candidate_stop_refusal(close_refs, selection, m6, strategy_id,
                                          comparison_mode)
    if refusal is not None:
        errors.append(CLOSE_CAPABILITY_ERROR_PREFIX + refusal["reason_code"])
    elif not replay["replayable"]:
        errors.append("excluded_not_replayable")
    candidate = {
        "baseline_config": m6.get("baseline_config"),
        "incumbent_close": m6.get("incumbent_close"),
        "strategy_id": strategy_id,
        "candidate_close": close_refs,
        "candidate_stops": selection,
        "candidate_stop_only": is_stop_only_candidate(close_refs, selection),
        "allowed_regimes": list(variant.get("allowed_regimes") or []),
    }
    for pinned_key in M6_PINNED_KEYS:
        if m6.get(pinned_key) is not None:
            candidate[pinned_key] = m6[pinned_key]
    if comparison_mode is not None:
        candidate["comparison_mode"] = comparison_mode
    entry = {
        "key": key,
        "kind": "exit_ab",
        "candidate": candidate,
        "harnesses": ["m6"],
        "hypothesis": variant.get("hypothesis"),
        "precondition_errors": errors,
        "limitations": [],
    }
    if refusal is not None:
        entry["close_capability_refusal"] = refusal
    return entry


M6_PINNED_KEYS = ("baseline_defaults", "baseline_digest", "pinned_inputs", "pinned_digest",
                  "execution_context", "execution_context_digest", "run_id", "capital")
M6_PATH_KEYS = ("pinned_inputs", "execution_context")


def _stack_stop_selection(stack: dict):
    selection = None
    for key in ("stop_loss_atr_mult", "trailing_stop_atr_mult"):
        value = stack.get(key)
        if value is None or (not isinstance(value, bool)
                             and isinstance(value, (int, float)) and value == 0):
            continue
        selection = parse_candidate_stops({key: value})
    return selection


def expand_candidates(spec: dict) -> list:
    entries = []
    default_harnesses = spec["harnesses"]

    for c in spec["candidates"]:
        entries.append(_open_entry(c["key"], c["candidate"],
                                   c["harnesses"], c["hypothesis"]))

    sweep, gate_variants, base = spec.get("sweep"), spec.get("gate_variants"), spec.get("base")
    if sweep or gate_variants:
        if base is None:
            raise ValueError("sweep/gate_variants require a 'base' candidate")
        base_name = base.get("name", "base")
        if sweep:
            sweep_specs = [(k, list(v)) for k, v in sweep.items()]
            seeds = []
            for label, params in expand_sweep(dict(base.get("params") or {}), sweep_specs):
                cand = copy.deepcopy(base)
                cand["params"] = params
                seeds.append((_sanitize_label(label), cand))
        else:
            seeds = [(None, copy.deepcopy(base))]

        for slabel, scand in seeds:
            for gv in (gate_variants or [None]):
                cand = copy.deepcopy(scand)
                parts = [base_name]
                if slabel:
                    parts.append(slabel)
                if gv:
                    if not gv.get("allowed_regimes"):
                        raise ValueError("gate_variants[] entry needs 'allowed_regimes'")
                    cand["allowed_regimes"] = list(gv["allowed_regimes"])
                    if gv.get("regime_windows_spec"):
                        cand["regime_windows_spec"] = gv["regime_windows_spec"]
                    parts.append(gv["label"])
                validate_candidate(copy.deepcopy(cand))
                entries.append(_open_entry(".".join(parts), cand, default_harnesses, None))

    m6 = spec.get("m6")
    if m6:
        variants = list(m6.get("candidate_close_variants") or [])
        stack_specs = m6.get("close_stack_specs")
        if stack_specs:
            from optimizer import generate_close_stack_grid
            for i, stack in enumerate(generate_close_stack_grid(stack_specs)):
                variant = {
                    "key": f"close_stack_{i}",
                    "candidate_close": list(stack.get("close_strategies") or []),
                    "allowed_regimes": m6.get("allowed_regimes"),
                }
                selection = _stack_stop_selection(stack)
                if selection is not None:
                    variant["candidate_stops"] = selection
                variants.append(variant)
        for v in variants:
            if "key" not in v:
                raise ValueError("each m6 candidate_close_variants[] entry needs 'key'")
            entries.append(_exit_ab_entry(f"m6.{v['key']}", v, m6))

    gate_ab = spec.get("gate_ab")
    if gate_ab:
        for c in gate_ab["candidates"]:
            entries.append(_gate_ab_entry(c, gate_ab, spec))

    seen = set()
    for e in entries:
        if e["key"] in seen:
            raise ValueError(f"duplicate candidate key: {e['key']}")
        seen.add(e["key"])
    return entries


def _gate_ab_entry(c: dict, gate_ab: dict, spec: dict) -> dict:
    from eval_windows import parse_dataset_arg, dataset_key
    candidate = {k: copy.deepcopy(gate_ab[k]) for k in GATE_AB_KEYS
                 if k not in ("candidates", "dry_run", "baseline_input") and gate_ab.get(k) is not None}
    candidate["candidate_key"] = c["key"]
    candidate["candidate_allowed_regimes"] = list(c["allowed_regimes"])
    for extra in ("added", "removed", "toggle"):
        if c.get(extra) is not None:
            candidate[extra] = copy.deepcopy(c[extra])
    return {
        "key": f"gate.{c['key']}",
        "kind": "gate_ab",
        "candidate": candidate,
        "harnesses": ["gate_ab"],
        "hypothesis": c.get("hypothesis"),
        "precondition_errors": [],
        "limitations": [],
        "expected_matrix": {"windows": list(spec["windows"]),
                            "datasets": [dataset_key(*parse_dataset_arg(d)) for d in spec["datasets"] or []]},
    }


def gate_argv_tail(candidate: dict, registry: str, windows, datasets, out_json, funding="charge") -> list:
    tail = ["--strategy", candidate["strategy_id"], "--registry", registry,
            "--baseline-config", candidate["baseline_config"],
            "--baseline-defaults", candidate.get("baseline_defaults") or "user",
            "--windows", _csv(windows), "--datasets", _csv(datasets),
            "--incumbent-allowed-regimes", json.dumps(candidate["incumbent_allowed_regimes"]),
            "--candidate-allowed-regimes", json.dumps(candidate["candidate_allowed_regimes"]),
            "--candidate-key", candidate["candidate_key"],
            "--inference", json.dumps(candidate["inference"], sort_keys=True),
            "--funding", funding, "--json", out_json]
    for key, flag in (("baseline_digest", "--baseline-digest"), ("pinned_inputs", "--pinned-inputs"),
                      ("pinned_digest", "--pinned-digest"), ("execution_context", "--execution-context"),
                      ("execution_context_digest", "--execution-context-digest"), ("run_id", "--run-id")):
        if candidate.get(key):
            tail += [flag, str(candidate[key])]
    if candidate.get("capital") is not None:
        tail += ["--capital", repr(float(candidate["capital"]))]
    return tail


def gate_rollup(payload: dict) -> dict:
    out = {}
    for wname, block in (payload.get("results") or {}).items():
        cells = list((block or {}).get("cells") or [])
        ok = [c for c in cells if c.get("status") == "ok" and c.get("effect") is not None]
        datasets = [c.get("dataset") for c in cells]
        pooled = None
        if cells and len(ok) == len(cells) and len(set(datasets)) == len(datasets):
            pooled = sum(float(c["effect"]) for c in ok) / len(ok)
        out[wname] = {
            "cells": cells,
            "pooled_effect": pooled,
            "pooling": (payload.get("inference") or {}).get("pooling"),
            "funding_incomplete": any(c.get("funding_incomplete") or c.get("status") in (
                "funding_incomplete", "funding_mixed") for c in cells),
            "funding_mode": payload.get("funding_mode"),
        }
    return out


def gate_identity(payload: dict) -> dict:
    return dict(payload.get("identity") or {})


def _gate_matrix_wellformed(entry: dict, data: dict) -> bool:
    want = entry.get("expected_matrix") or {}
    windows, datasets = set(want.get("windows") or []), set(want.get("datasets") or [])
    if not set(data) <= windows:
        return False
    for block in data.values():
        got = [c.get("dataset") for c in (block or {}).get("cells") or []]
        if len(set(got)) != len(got) or not set(got) <= datasets:
            return False
    return True


def _gate_matrix_complete(entry: dict, data: dict) -> bool:
    want = entry.get("expected_matrix") or {}
    windows, datasets = want.get("windows") or [], want.get("datasets") or []
    if not windows or not datasets or set(data) != set(windows):
        return False
    for w in windows:
        cells = (data.get(w) or {}).get("cells") or []
        got = [c.get("dataset") for c in cells]
        if sorted(got) != sorted(datasets) or len(set(got)) != len(got):
            return False
        for c in cells:
            p = c.get("p")
            if c.get("status") != "ok" or not isinstance(p, (int, float)) or isinstance(p, bool) \
                    or c.get("effect") is None or c.get("funding_incomplete"):
                return False
    return True


def gate_verdict(entry: dict, tests: list) -> str:
    run = (entry.get("results") or {}).get("gate_ab") or {}
    if run.get("status") != "ok":
        return "inconclusive"
    data = run.get("data")
    if not data or not _gate_matrix_complete(entry, data):
        return "inconclusive"
    pooled_is = (data.get("is") or {}).get("pooled_effect")
    pooled_oos = (data.get("oos") or {}).get("pooled_effect")
    if pooled_is is None or pooled_oos is None:
        return "inconclusive"
    if not (pooled_is > 0 and pooled_oos > 0):
        return "incumbent_stands"
    mine = [t for t in tests if t["candidate_key"] == entry["key"] and t["harness"] == "gate_ab"]
    if any((not t["effect_positive"]) and t["p"] < 0.05 for t in mine):
        return "incumbent_stands"
    pos = [t for t in mine if t["effect_positive"]]
    if any(t.get("bh_pass") for t in pos):
        return "survivor"
    if any(t["p"] < 0.05 for t in pos):
        return "positive_uncorrected_only"
    return "positive_but_not_significant"


def _csv(items) -> str:
    return ",".join(items)


def m1_argv_tail(candidate_path, registry, windows, datasets, out_json,
                 funding="charge") -> list:
    tail = ["--candidate-json", candidate_path, "--registry", registry,
            "--windows", _csv(windows), "--funding", funding, "--json", out_json]
    if datasets:
        tail += ["--datasets", _csv(datasets)]
    return tail


def noise_argv_tail(strategy, params_json, registry, direction, windows,
                    datasets, resamples, seed, alpha, out_json,
                    funding="charge") -> list:
    tail = ["--strategy", strategy, "--registry", registry,
            "--windows", _csv(windows), "--resamples", str(resamples),
            "--seed", str(seed), "--alpha", str(alpha),
            "--funding", funding, "--json", out_json]
    if params_json:
        tail += ["--params", params_json]
    if direction:
        tail += ["--direction", direction]
    if datasets:
        tail += ["--datasets", _csv(datasets)]
    return tail


def m3_argv_tail(strategy, params_json, registry, direction, close_json,
                 windows, datasets, out_json, comparison_mode=None,
                 funding="charge") -> list:
    tail = ["--strategy", strategy, "--registry", registry,
            "--windows", _csv(windows), "--funding", funding, "--json", out_json]
    if params_json:
        tail += ["--params", params_json]
    if direction:
        tail += ["--direction", direction]
    if close_json:
        tail += ["--close-strategies", close_json]
    if comparison_mode is not None:
        tail += ["--comparison-mode", comparison_mode]
    if datasets:
        tail += ["--datasets", _csv(datasets)]
    return tail


def m5_argv_tail(strategy, registry, direction, windows, datasets, out_json,
                 funding="charge") -> list:
    tail = ["--strategies", strategy, "--registry", registry,
            "--windows", _csv(windows), "--funding", funding, "--json", out_json]
    if direction:
        tail += ["--direction", direction]
    if datasets:
        tail += ["--datasets", _csv(datasets)]
    return tail


def mc_argv_tail(candidate_path, registry, windows, datasets, n_paths, seed,
                 mc: dict, out_json, funding="charge") -> list:
    tail = ["--candidate-json", candidate_path, "--registry", registry,
            "--windows", _csv(windows), "--n-paths", str(n_paths),
            "--seed", str(seed), "--funding", funding, "--json", out_json]
    if datasets:
        tail += ["--datasets", _csv(datasets)]
    mc = mc or {}
    if mc.get("config"):
        tail += ["--config", mc["config"], "--strategy-id", mc["strategy_id"]]
    elif mc.get("kill_switch_pct") is not None:
        tail += ["--kill-switch-pct", str(mc["kill_switch_pct"])]
    return tail


def _candidate_stops_arg(selection) -> str:
    if isinstance(selection, dict):
        return json.dumps(selection, sort_keys=True)
    return selection


def m6_argv_tail(m6_candidate, registry, windows, datasets, resamples, seed, out_json,
                 funding="charge") -> list:
    tail = ["--strategy", m6_candidate["strategy_id"],
            "--registry", registry,
            "--candidate-close", json.dumps(m6_candidate["candidate_close"]),
            "--candidate-stops", _candidate_stops_arg(m6_candidate.get("candidate_stops",
                                                                       "inherit")),
            "--windows", _csv(windows),
            "--bootstrap-resamples", str(resamples),
            "--seed", str(seed), "--funding", funding, "--json", out_json]
    if m6_candidate.get("baseline_config"):
        tail += ["--baseline-config", m6_candidate["baseline_config"]]
    elif m6_candidate.get("incumbent_close"):
        tail += ["--incumbent-close", json.dumps(m6_candidate["incumbent_close"])]
    for label in m6_candidate.get("allowed_regimes") or []:
        tail += ["--allowed-regimes", label]
    if m6_candidate.get("comparison_mode") is not None:
        tail += ["--comparison-mode", m6_candidate["comparison_mode"]]
    if m6_candidate.get("baseline_defaults"):
        tail += ["--baseline-defaults", m6_candidate["baseline_defaults"]]
    for key, flag in (("baseline_digest", "--baseline-digest"),
                      ("pinned_inputs", "--pinned-inputs"),
                      ("pinned_digest", "--pinned-digest"),
                      ("execution_context", "--execution-context"),
                      ("execution_context_digest", "--execution-context-digest"),
                      ("run_id", "--run-id")):
        if m6_candidate.get(key):
            tail += [flag, str(m6_candidate[key])]
    if m6_candidate.get("capital") is not None:
        tail += ["--capital", repr(float(m6_candidate["capital"]))]
    if datasets:
        tail += ["--datasets", _csv(datasets)]
    return tail


def extract_m1(payload: dict) -> dict:
    out = {}
    for score in (payload.get("window_scores") or []):
        w = score.get("window")
        if w is None:
            continue
        out[w] = {
            "verdict": score.get("verdict"),
            "mean_sharpe": score.get("mean_sharpe"),
            "mean_ddadj": score.get("mean_ddadj"),
            "close_validation": score.get("close_validation"),
            "funding_mode": payload.get("funding_mode"),
        }
    return out


def extract_noise(payload: dict) -> dict:
    tl = payload.get("trade_level") or {}
    perm = tl.get("permutation") or {}
    summary = tl.get("summary") or {}
    out = {
        "verdict": tl.get("verdict"),
        "permutation_p": perm.get("p_value"),
        "mean": perm.get("mean"),
        "n": summary.get("n"),
    }
    if "funding_mode" in payload or "funding_incomplete" in payload:
        out["funding_mode"] = payload.get("funding_mode")
        out["funding_incomplete"] = bool(payload.get("funding_incomplete"))
    return out


def m6_window_rollup(payload: dict) -> dict:
    out = {}
    for wname, results in (payload.get("results") or {}).items():
        deltas, per_dataset = [], []
        votes_pos = votes_neg = n_paired = 0
        for d in results or []:
            t = d.get("per_regime")
            if not t or t.get("all", {}).get("paired_delta", {}).get("mean") is None:
                continue
            mean = t["all"]["paired_delta"]["mean"]
            n = t["all"]["n"]
            p = t["all"]["paired_delta"].get("signed_rank", {}).get("p_value")
            deltas.append((mean, n))
            n_paired += n
            per_dataset.append({"dataset": d.get("dataset"), "mean": mean, "n": n, "p": p})
            if mean > 0:
                votes_pos += 1
            elif mean < 0:
                votes_neg += 1
        total_n = sum(n for _, n in deltas)
        pooled = round(sum(m * n for m, n in deltas) / total_n, 4) if total_n else None
        cells = []
        for d in results or []:
            t = d.get("per_regime") or {}
            delta = (t.get("all") or {}).get("paired_delta") or {}
            cells.append({
                "dataset": d.get("dataset"),
                "n": (t.get("all") or {}).get("n"),
                "mean": delta.get("mean"),
                "p": (delta.get("signed_rank") or {}).get("p_value"),
                "funding_incomplete": bool(d.get("funding_incomplete")),
                "evidence": d.get("evidence"),
            })
        out[wname] = {
            "cells": cells,
            "paired_n": n_paired,
            "pooled_delta_net_pct_per_entry": pooled,
            "datasets_delta_pos": votes_pos,
            "datasets_delta_neg": votes_neg,
            "per_dataset": per_dataset,
            "funding_incomplete": any(d.get("funding_incomplete") for d in (results or [])),
            "funding_mode": payload.get("funding_mode"),
        }
    return out


M6_STOP_POLICY_KEYS = (
    "candidate_stops_mode", "candidate_stops_selection", "candidate_stop_only",
    "control_stops", "candidate_stops", "control_stop_owner", "candidate_stop_owner",
    "stop_units", "replayable",
)


def m6_stop_policy(payload: dict) -> dict:
    return {k: payload.get(k) for k in M6_STOP_POLICY_KEYS}


M6_IDENTITY_KEYS = ("run_id", "baseline_digest", "baseline_defaults", "pinned_digest",
                    "execution_context_digest", "capital", "regime_enabled", "windows",
                    "datasets", "funding_mode", "candidate_close", "candidate_stops_selection",
                    "control_stop_owner", "candidate_stop_owner")


def m6_identity(payload: dict) -> dict:
    return {k: payload.get(k) for k in M6_IDENTITY_KEYS}


def describe_candidate_stops(candidate: dict) -> str:
    selection = candidate.get("candidate_stops", "inherit")
    mode = candidate_stops_mode(selection)
    if not isinstance(selection, dict):
        return mode
    text = mode + ":" + ",".join(f"{k}={v:g}" for k, v in sorted(selection.items()))
    return text + (" stop-only" if candidate.get("candidate_stop_only") else "")


def extract_m3(payload: dict) -> dict:
    out = {}
    for wname, per_ds in (payload.get("windows") or {}).items():
        out[wname] = {}
        for ds, diag in (per_ds or {}).items():
            if not diag:
                continue
            out[wname][ds] = {
                "bleed_modes": diag.get("bleed_modes"),
                "fee_churn": diag.get("fee_churn"),
                "funding_incomplete": bool(diag.get("funding_incomplete")),
            }
    out["funding_mode"] = payload.get("funding_mode")
    out["funding_incomplete"] = bool(payload.get("funding_incomplete"))
    return out


def _p95_max_dd(block: dict):
    return (block.get("max_dd_pct_percentiles") or {}).get("p95")


def _worst(values: list):
    present = [v for v in values if v is not None]
    return max(present) if present else None


def extract_mc(payload: dict) -> dict:
    out = {}
    for leg in (payload.get("legs") or []):
        w = leg.get("window")
        if w is None:
            continue
        bucket = out.setdefault(w, {"per_dataset": {}, "worst": {}})
        schemes = {}
        for b in (leg.get("schemes") or []):
            schemes[b.get("scheme")] = {
                "p_dd_ge_kill_switch": b.get("p_dd_ge_kill_switch"),
                "p95_max_dd": _p95_max_dd(b),
                "p_final_below_start": b.get("p_final_below_start"),
            }
        bucket["per_dataset"][leg.get("dataset")] = {
            "status": leg.get("status"),
            "n_trades": leg.get("n_trades"),
            "schemes": schemes,
        }
    for bucket in out.values():
        per_ds = list(bucket["per_dataset"].values())
        scheme_names = {s for d in per_ds for s in (d["schemes"] or {})}
        for scheme in sorted(scheme_names):
            rows = [d["schemes"].get(scheme) or {} for d in per_ds]
            bucket["worst"][scheme] = {
                k: _worst([r.get(k) for r in rows])
                for k in ("p_dd_ge_kill_switch", "p95_max_dd",
                          "p_final_below_start")
            }
    if "funding_mode" in payload or "funding_incomplete" in payload:
        out["funding_mode"] = payload.get("funding_mode")
        out["funding_incomplete"] = bool(payload.get("funding_incomplete"))
    return out


def extract_m5(payload: dict, strategy: str) -> dict:
    for row in (payload.get("rows") or []):
        if row.get("strategy") == strategy:
            out = {
                "salvage_verdict": row.get("verdict"),
                "fee_drag_pp": row.get("fee_drag_pp"),
                "trades_per_year": row.get("trades_per_year"),
                "mean_gross_ret": row.get("mean_gross_ret"),
                "mean_net_ret": row.get("mean_net_ret"),
            }
            if "funding_mode" in payload or "funding_incomplete" in payload:
                out["funding_mode"] = payload.get("funding_mode")
                out["funding_incomplete"] = bool(payload.get("funding_incomplete"))
            return out
    return {}


def collect_family_pvalues(entries: list) -> list:
    tests = []
    seen_noise = set()
    for e in entries:
        r = e.get("results") or {}
        noise = (r.get("m1_noise") or {}).get("data")
        if noise is not None:
            fam = e.get("noise_family_key")
            if fam not in seen_noise:
                seen_noise.add(fam)
                p = noise.get("permutation_p")
                if p is not None:
                    tests.append({"candidate_key": e["key"], "harness": "m1_noise",
                                  "noise_family_key": fam,
                                  "window": None, "dataset": None, "p": float(p),
                                  "effect_positive": (noise.get("mean") or 0) > 0})
        m6 = (r.get("m6") or {}).get("data")
        if m6 is not None:
            for wname, roll in sorted(m6.items()):
                for d in roll.get("per_dataset") or []:
                    if d.get("p") is None:
                        continue
                    tests.append({"candidate_key": e["key"], "harness": "m6",
                                  "window": wname, "dataset": d.get("dataset"),
                                  "p": float(d["p"]),
                                  "effect_positive": (d.get("mean") or 0) > 0})
        gate = (r.get("gate_ab") or {}).get("data")
        if (gate is not None and (r.get("gate_ab") or {}).get("status") == "ok"
                and _gate_matrix_wellformed(e, gate)):
            for wname, roll in sorted(gate.items()):
                for c in roll.get("cells") or []:
                    p = c.get("p")
                    if c.get("status") != "ok" or p is None or c.get("effect") is None:
                        continue
                    tests.append({"candidate_key": e["key"], "harness": "gate_ab",
                                  "window": wname, "dataset": c.get("dataset"), "p": float(p),
                                  "effect_positive": float(c["effect"]) > 0})
    return tests


def apply_family_correction(tests: list, alpha: float = 0.05,
                            family_size: int | None = None) -> dict:
    pvals = [t["p"] for t in tests]
    if family_size is not None and family_size < len(pvals):
        raise ValueError(
            f"correction.family_size={family_size} is smaller than the "
            f"{len(pvals)} primary p-values this run produced; the searched "
            f"family size must cover every test in the family (#1338)")
    mask = benjamini_hochberg(pvals, alpha, family_size=family_size)
    for t, passed in zip(tests, mask):
        t["bh_pass"] = bool(passed)
    passing = [t["p"] for t, ok in zip(tests, mask) if ok]
    tests_run = len(tests)
    m = family_size if family_size is not None else tests_run
    return {
        "method": "benjamini_hochberg",
        "alpha": alpha,
        "m": m,
        "tests_run": tests_run,
        "effective_threshold": (max(passing) if passing else None),
        "bonferroni_threshold": (alpha / m if m else None),
        "n_survivors": sum(mask),
    }


def _tests_for(entry, tests: list) -> list:
    return [t for t in tests if t["candidate_key"] == entry["key"]]


def gate_relevant_results(entry: dict) -> dict:
    return {h: r for h, r in (entry.get("results") or {}).items()
            if h not in ADVISORY_HARNESSES}


def any_gate_failure(entries: list) -> bool:
    return any((v or {}).get("status") == "failed"
               for e in entries for v in gate_relevant_results(e).values())


def advisory_failures(entry: dict) -> list:
    return sorted(h for h, r in (entry.get("results") or {}).items()
                  if h in ADVISORY_HARNESSES
                  and (r or {}).get("status") == "failed")


def _funding_modes(entry: dict) -> set:
    modes = set()
    r = gate_relevant_results(entry)
    m1 = (r.get("m1") or {}).get("data") or {}
    if isinstance(m1, dict):
        for row in m1.values():
            if isinstance(row, dict) and row.get("funding_mode"):
                modes.add(row["funding_mode"])
    m3 = (r.get("m3") or {}).get("data") or {}
    if isinstance(m3, dict) and m3.get("funding_mode"):
        modes.add(m3["funding_mode"])
    m6 = (r.get("m6") or {}).get("data") or {}
    if isinstance(m6, dict):
        for row in m6.values():
            if isinstance(row, dict) and row.get("funding_mode"):
                modes.add(row["funding_mode"])
    gate = (r.get("gate_ab") or {}).get("data") or {}
    if isinstance(gate, dict):
        for row in gate.values():
            if isinstance(row, dict) and row.get("funding_mode"):
                modes.add(row["funding_mode"])
    noise = (r.get("m1_noise") or {}).get("data") or {}
    if isinstance(noise, dict) and noise.get("funding_mode"):
        modes.add(noise["funding_mode"])
    m5 = (r.get("m5") or {}).get("data") or {}
    if isinstance(m5, dict) and m5.get("funding_mode"):
        modes.add(m5["funding_mode"])
    mc = ((entry.get("results") or {}).get("mc") or {}).get("data") or {}
    if isinstance(mc, dict) and mc.get("funding_mode"):
        modes.add(mc["funding_mode"])
    return modes


def funding_blocks_promotion(entry: dict) -> bool:
    """Incomplete charge, partial, or mixed modes can never pass or be ranked up."""
    r = gate_relevant_results(entry)
    m1 = (r.get("m1") or {}).get("data") or {}
    if isinstance(m1, dict) and any(
            isinstance(row, dict) and row.get("verdict") == "funding_incomplete"
            for row in m1.values()):
        return True
    m3 = (r.get("m3") or {}).get("data") or {}
    if isinstance(m3, dict) and m3.get("funding_incomplete"):
        return True
    m6 = (r.get("m6") or {}).get("data") or {}
    if isinstance(m6, dict) and any(
            isinstance(row, dict) and row.get("funding_incomplete")
            for row in m6.values()):
        return True
    gate = (r.get("gate_ab") or {}).get("data") or {}
    if isinstance(gate, dict) and any(
            isinstance(row, dict) and row.get("funding_incomplete")
            for row in gate.values()):
        return True
    noise = (r.get("m1_noise") or {}).get("data") or {}
    if isinstance(noise, dict) and noise.get("funding_incomplete"):
        return True
    m5 = (r.get("m5") or {}).get("data") or {}
    if isinstance(m5, dict) and m5.get("funding_incomplete"):
        return True
    mc = ((entry.get("results") or {}).get("mc") or {}).get("data") or {}
    if isinstance(mc, dict) and mc.get("funding_incomplete"):
        return True
    modes = _funding_modes(entry)
    return "partial" in modes or len(modes) > 1


def candidate_verdict(entry: dict, tests: list) -> str:
    if entry.get("kind") == "gate_ab":
        if funding_blocks_promotion(entry):
            return "inconclusive"
        return gate_verdict(entry, tests)
    errors = entry.get("precondition_errors") or []
    if any(str(e).startswith(CLOSE_CAPABILITY_ERROR_PREFIX) for e in errors):
        return "excluded_close_capability"
    if errors:
        return "excluded_not_replayable"
    r = gate_relevant_results(entry)
    if any((v or {}).get("status") == "failed" for v in r.values()):
        return "run_failed"
    if funding_blocks_promotion(entry):
        return "inconclusive"

    my_tests = _tests_for(entry, tests)
    fam = entry.get("noise_family_key")
    noise_t = next((t for t in tests if t["harness"] == "m1_noise"
                    and t.get("noise_family_key") == fam), None)

    if entry["kind"] == "open":
        noise = (r.get("m1_noise") or {}).get("data")
        if noise is not None and noise.get("verdict") == "no_positive_edge":
            return "noise_gate_blocked"
        m1 = (r.get("m1") or {}).get("data")
        if m1 is None:
            if noise is None:
                return "inconclusive"
            if noise.get("verdict") == "distinguishable_positive":
                if noise_t and not noise_t.get("bh_pass"):
                    return "positive_uncorrected_only"
                return "survivor"
            return "incumbent_stands"
        rollup = m1
        protocol = [w for w in ("is", "oos") if w in rollup]
        if not protocol:
            return "inconclusive"
        if not all(rollup[w].get("verdict") == "pass" for w in protocol):
            return "incumbent_stands"
        if noise_t and not noise_t.get("bh_pass"):
            return "positive_uncorrected_only"
        return "survivor"

    m6 = (r.get("m6") or {}).get("data")
    if m6 is None:
        return "inconclusive"
    is_w, oos_w = m6.get("is") or {}, m6.get("oos") or {}
    pooled_is = is_w.get("pooled_delta_net_pct_per_entry")
    pooled_oos = oos_w.get("pooled_delta_net_pct_per_entry")
    if pooled_is is None or pooled_oos is None:
        return "inconclusive"
    if not (pooled_is > 0 and pooled_oos > 0):
        return "incumbent_stands"
    pos = [t for t in my_tests if t["harness"] == "m6" and t["effect_positive"]]
    neg = [t for t in my_tests if t["harness"] == "m6" and not t["effect_positive"]]
    if any(t["p"] < 0.05 for t in neg):
        return "incumbent_stands"
    if any(t.get("bh_pass") for t in pos):
        return "survivor"
    if any(t["p"] < 0.05 for t in pos):
        return "positive_uncorrected_only"
    return "positive_but_not_significant"


def _rank_score(entry: dict) -> float:
    r = entry.get("results") or {}
    gate = (r.get("gate_ab") or {}).get("data")
    if gate:
        oos = (gate.get("oos") or {}).get("pooled_effect")
        return oos if oos is not None else float("-inf")
    m6 = (r.get("m6") or {}).get("data")
    if m6:
        oos = (m6.get("oos") or {}).get("pooled_delta_net_pct_per_entry")
        return oos if oos is not None else float("-inf")
    m1 = (r.get("m1") or {}).get("data")
    if m1:
        s = m1.get("oos", {}).get("mean_sharpe")
        return s if s is not None else float("-inf")
    return float("-inf")


def rank_shortlist(entries: list) -> list:
    order = {v: i for i, v in enumerate(VERDICT_ORDER)}
    return sorted(
        entries,
        key=lambda e: (order.get(e.get("verdict"), len(VERDICT_ORDER)),
                       -_rank_score(e), e["key"]),
    )


def reproduction_command(entry: dict) -> list:
    cmds = []
    for harness, run in (entry.get("results") or {}).items():
        tail = run.get("argv_tail")
        if not tail:
            continue
        rel = HARNESS_REL[harness]
        cmds.append("uv run --no-sync python " + rel + " "
                    + " ".join(shlex.quote(str(a)) for a in tail))
    return cmds


def _mc_column_window(mc: dict):
    def pick(windows):
        return "oos" if "oos" in windows else (sorted(windows)[0] if windows else None)

    resampled = {w for w, b in mc.items()
                 if MC_SCHEME_FOR_COLUMNS in (b.get("worst") or {})}
    usable = {w for w in resampled
              if any(v is not None for v in
                     mc[w]["worst"][MC_SCHEME_FOR_COLUMNS].values())}
    return pick(usable) or pick(resampled)


def _mc_segment(mc: dict) -> str:
    if not mc:
        return ""
    window = _mc_column_window(mc)
    if window is None:
        return ""
    stats = mc[window]["worst"][MC_SCHEME_FOR_COLUMNS]

    def _f(key, prec):
        v = stats.get(key)
        return "-" if v is None else format(v, f".{prec}f")

    return (f"  MC(adv,{window})=p95DD {_f('p95_max_dd', 1)}% "
            f"pKS {_f('p_dd_ge_kill_switch', 3)} "
            f"pDown {_f('p_final_below_start', 3)}")


def format_shortlist(report: dict) -> str:
    corr = report["correction"]
    lines = [f"== auto-suggest shortlist: {report['study']} =="]
    cv = report.get("close_validation")
    if cv is not None:
        from backtester import format_close_validation
        lines.append(format_close_validation(cv))
        if not cv.get("requested_set_complete", False):
            lines.append("*** INCOMPLETE — the requested candidate set has close-capability "
                         "refusals or unverified close metadata; the shortlist covers only "
                         "the surviving candidates and is not a complete comparison ***")
    if report.get("exploratory"):
        lines.append("*** EXPLORATORY — correction family incomplete "
                     f"(ran {report['ran']} of {report['total']} candidates; "
                     "the committed artifact must come from a full-spec run) ***")
    thr = corr.get("effective_threshold")
    tests_run = corr.get("tests_run", corr["m"])
    m_note = (f"m={corr['m']} (searched family; {tests_run} tested)"
              if tests_run != corr["m"] else f"m={corr['m']}")
    lines.append(
        f"correction: {corr['method']} alpha={corr['alpha']} over {m_note} "
        f"pooled p-values; effective threshold "
        f"{('p<=' + format(thr, '.4g')) if thr is not None else 'none pass'} "
        f"(Bonferroni {format(corr['bonferroni_threshold'], '.4g') if corr['bonferroni_threshold'] else 'n/a'}); "
        f"{corr['n_survivors']} test(s) survive.")
    lines.append("")
    for i, e in enumerate(report["ranked"], 1):
        r = e.get("results") or {}
        extra = ""
        m6 = (r.get("m6") or {}).get("data")
        if m6:
            pis = (m6.get("is") or {}).get("pooled_delta_net_pct_per_entry")
            poos = (m6.get("oos") or {}).get("pooled_delta_net_pct_per_entry")
            extra = f"  pooledΔ/e is={pis} oos={poos}"
        if e.get("kind") == "exit_ab":
            extra += f"  stops={describe_candidate_stops(e['candidate'])}"
        gate = (r.get("gate_ab") or {}).get("data")
        if e.get("kind") == "gate_ab":
            pis = (gate or {}).get("is", {}).get("pooled_effect")
            poos = (gate or {}).get("oos", {}).get("pooled_effect")
            extra += (f"  gate={e['candidate'].get('candidate_allowed_regimes')} "
                      f"pooledΔret is={pis} oos={poos}")
        m1 = (r.get("m1") or {}).get("data")
        if m1:
            v = {w: s.get("verdict") for w, s in m1.items()}
            extra += f"  M1={v}"
        m5 = (r.get("m5") or {}).get("data")
        if m5:
            extra += f"  M5(ctx)={m5.get('salvage_verdict')}"
        extra += _mc_segment((r.get("mc") or {}).get("data"))
        limn = (" [" + ",".join(e["limitations"]) + "]") if e.get("limitations") else ""
        lines.append(f"{i:>2}  {e['key']:<40} {e['verdict']:<26}{extra}{limn}")
    lines.append("")
    lines.append("M3/M5/MC figures are UNCORRECTED CONTEXT (no p-values), never "
                 "counted as significance evidence.")
    lines.append(f"MC(adv) = trade-order Monte Carlo (#1274), "
                 f"{MC_SCHEME_FOR_COLUMNS} scheme, WORST dataset in the window: "
                 "p95DD = P95 max drawdown, pKS = P(max DD >= kill switch), "
                 "pDown = P(final < start). Advisory only — it does not gate "
                 "promotion, and a failed MC run leaves the verdict untouched "
                 "(flagged 'mc_run_failed'). Open candidates only; M6 exit-A/B "
                 "entries carry no MC column.")
    lines.append(FOOTER)
    return "\n".join(lines)


def _direction_for(candidate: dict):
    d = str(candidate.get("direction") or "").strip().lower()
    return d if d in ("long", "short") else None


def _noise_family_key(candidate: dict) -> str:
    return json.dumps({
        "name": candidate.get("name"),
        "params": candidate.get("params"),
        "direction": _direction_for(candidate),
    }, sort_keys=True)


def _m5_family_key(candidate: dict) -> str:
    return json.dumps({"name": candidate.get("name"),
                       "direction": _direction_for(candidate)}, sort_keys=True)


HARNESS_ENV = None


def _run_harness(harness: str, tail: list, out_json: str, timeout=None) -> dict:
    argv = [sys.executable, HARNESS_ABS[harness]] + tail
    try:
        proc = subprocess.run(argv, capture_output=True, text=True, env=HARNESS_ENV, timeout=timeout)
    except subprocess.TimeoutExpired:
        sys.stderr.write(f"[{harness}] TIMEOUT after {timeout}s; the worker was killed and reaped\n")
        return {"harness": harness, "argv_tail": tail, "status": "failed", "failure": "timeout"}
    ok = proc.returncode == 0 and os.path.exists(out_json)
    run = {"harness": harness, "argv_tail": tail, "status": "ok" if ok else "failed"}
    if ok:
        with open(out_json) as fh:
            run["payload"] = json.load(fh)
        require_same_engine(f"{harness} evidence", evidence_engine(run["payload"]))
    else:
        sys.stderr.write(f"[{harness}] FAILED rc={proc.returncode}\n"
                         f"{proc.stdout[-1500:]}\n{proc.stderr[-1500:]}\n")
    return run


def ensure_noise(entry: dict, spec: dict, out_dir: str, noise_cache: dict) -> None:
    cand = entry["candidate"]
    entry["noise_family_key"] = _noise_family_key(cand)
    if "m1_noise" not in entry["harnesses"]:
        return
    fam = entry["noise_family_key"]
    if fam not in noise_cache:
        out = os.path.join(out_dir, f"{entry['key']}.noise.json")
        tail = noise_argv_tail(
            cand["name"], json.dumps(cand["params"]) if cand.get("params") else None,
            spec["registry"], _direction_for(cand), spec["windows"], spec["datasets"],
            spec["resamples"], spec["seed"], spec["correction"]["alpha"], out,
            spec.get("funding", "charge"))
        run = _run_harness("m1_noise", tail, out)
        if run["status"] == "ok":
            run["data"] = extract_noise(run.pop("payload"))
        noise_cache[fam] = run


def ensure_m5(entry: dict, spec: dict, out_dir: str, m5_cache: dict) -> None:
    cand = entry["candidate"]
    if "m5" not in entry["harnesses"]:
        return
    fam = _m5_family_key(cand)
    if fam not in m5_cache:
        direction = _direction_for(cand)
        out = os.path.join(out_dir, f"m5.{cand['name']}.{direction or 'long'}.json")
        tail = m5_argv_tail(cand["name"], spec["registry"], direction,
                            spec["windows"], spec["datasets"], out,
                            spec.get("funding", "charge"))
        run = _run_harness("m5", tail, out)
        if run["status"] == "ok":
            run["data"] = extract_m5(run.pop("payload"), cand["name"])
        m5_cache[fam] = run


def run_open_entry(entry: dict, spec: dict, out_dir: str,
                   noise_cache: dict, m5_cache: dict) -> dict:
    cand = entry["candidate"]
    reg, windows, datasets = spec["registry"], spec["windows"], spec["datasets"]
    key = entry["key"]
    results = {}

    ensure_noise(entry, spec, out_dir, noise_cache)
    if "m1_noise" in entry["harnesses"]:
        results["m1_noise"] = noise_cache[entry["noise_family_key"]]

    written = []

    def candidate_path() -> str:
        path = os.path.join(out_dir, f"{key}.candidate.json")
        if not written:
            with open(path, "w") as fh:
                json.dump(cand, fh, indent=2)
            written.append(path)
        return path

    if "m1" in entry["harnesses"]:
        cand_path = candidate_path()
        out = os.path.join(out_dir, f"{key}.m1.json")
        run = _run_harness("m1", m1_argv_tail(
            cand_path, reg, windows, datasets, out,
            spec.get("funding", "charge")), out)
        if run["status"] == "ok":
            run["close_validation"] = run["payload"].get("close_validation")
            run["data"] = extract_m1(run.pop("payload"))
        results["m1"] = run

    if "m3" in entry["harnesses"]:
        out = os.path.join(out_dir, f"{key}.m3.json")
        close_json = (json.dumps(cand["close_strategies"])
                      if cand.get("close_strategies") else None)
        tail = m3_argv_tail(cand["name"],
                            json.dumps(cand["params"]) if cand.get("params") else None,
                            reg, _direction_for(cand), close_json, windows, datasets, out,
                            cand.get("comparison_mode"),
                            spec.get("funding", "charge"))
        run = _run_harness("m3", tail, out)
        if run["status"] == "ok":
            run["close_validation"] = run["payload"].get("close_validation")
            run["data"] = extract_m3(run.pop("payload"))
        results["m3"] = run

    if "m5" in entry["harnesses"]:
        results["m5"] = m5_cache[_m5_family_key(cand)]

    if "mc" in entry["harnesses"]:
        out = os.path.join(out_dir, f"{key}.mc.json")
        mc = spec.get("mc") or {}
        tail = mc_argv_tail(candidate_path(), reg, windows, datasets,
                            mc.get("n_paths") or MC_DEFAULT_N_PATHS,
                            spec["seed"], mc, out, spec.get("funding", "charge"))
        run = _run_harness("mc", tail, out)
        if run["status"] == "ok":
            run["close_validation"] = run["payload"].get("close_validation")
            run["data"] = extract_mc(run.pop("payload"))
        results["mc"] = run

    entry["results"] = results
    for h in advisory_failures(entry):
        entry["limitations"].append(f"{h}_run_failed")
    return entry


def run_exit_ab_entry(entry: dict, spec: dict, out_dir: str) -> dict:
    if entry["precondition_errors"]:
        entry["results"] = {}
        return entry
    out = os.path.join(out_dir, f"{entry['key']}.m6.json")
    tail = m6_argv_tail(entry["candidate"], spec["registry"], spec["windows"],
                        spec["datasets"], spec["resamples"], spec["seed"], out,
                        spec.get("funding", "charge"))
    run = _run_harness("m6", tail, out)
    if run["status"] == "ok":
        run["close_validation"] = run["payload"].get("close_validation")
        run["stop_policy"] = m6_stop_policy(run["payload"])
        run["identity"] = m6_identity(run["payload"])
        run["data"] = m6_window_rollup(run.pop("payload"))
    entry["results"] = {"m6": run}
    return entry


def _gate_out_path(out_dir: str, key: str) -> str:
    path = os.path.join(out_dir, f"{key}.{uuid.uuid4().hex}.gate.json")
    if os.path.exists(path):
        raise RuntimeError(f"gate result path {path} already exists")
    return path


def run_gate_ab_entry(entry: dict, spec: dict, out_dir: str) -> dict:
    out = _gate_out_path(out_dir, entry["key"])
    tail = gate_argv_tail(entry["candidate"], spec["registry"], spec["windows"], spec["datasets"], out,
                          spec.get("funding", "charge"))
    run = _run_harness("gate_ab", tail, out, timeout=GATE_WORKER_TIMEOUT_S)
    if run["status"] == "ok":
        payload = run.pop("payload")
        if payload.get("close_validation") is not None:
            run["close_validation"] = payload["close_validation"]
        run["identity"] = gate_identity(payload)
        run["inference"] = payload.get("inference")
        run["data"] = gate_rollup(payload)
    entry["results"] = {"gate_ab": run}
    return entry


def _cmd(harness: str, tail: list) -> str:
    return ("uv run --no-sync python " + HARNESS_REL[harness] + " "
            + " ".join(shlex.quote(str(a)) for a in tail))


def _dry_run_commands(entries: list, spec: dict, out_dir: str) -> list:
    cmds = []
    for e in entries:
        reg, windows, datasets = spec["registry"], spec["windows"], spec["datasets"]
        if e["precondition_errors"]:
            cmds.append(f"# {e['key']}: SKIP ({','.join(e['precondition_errors'])})")
            continue
        if e["kind"] == "open":
            cand = e["candidate"]
            key, direction = e["key"], _direction_for(cand)
            params_json = json.dumps(cand["params"]) if cand.get("params") else None
            cand_path = os.path.join(out_dir, f"{key}.candidate.json")
            if "m1_noise" in e["harnesses"]:
                cmds.append(_cmd("m1_noise", noise_argv_tail(
                    cand["name"], params_json, reg, direction, windows, datasets,
                    spec["resamples"], spec["seed"], spec["correction"]["alpha"],
                    os.path.join(out_dir, f"{key}.noise.json"),
                    spec.get("funding", "charge"))))
            if "m1" in e["harnesses"]:
                cmds.append(_cmd("m1", m1_argv_tail(
                    cand_path, reg, windows, datasets,
                    os.path.join(out_dir, f"{key}.m1.json"),
                    spec.get("funding", "charge"))))
            if "m3" in e["harnesses"]:
                close_json = (json.dumps(cand["close_strategies"])
                              if cand.get("close_strategies") else None)
                cmds.append(_cmd("m3", m3_argv_tail(
                    cand["name"], params_json, reg, direction, close_json,
                    windows, datasets, os.path.join(out_dir, f"{key}.m3.json"),
                    cand.get("comparison_mode"),
                    spec.get("funding", "charge"))))
            if "m5" in e["harnesses"]:
                cmds.append(_cmd("m5", m5_argv_tail(
                    cand["name"], reg, direction, windows, datasets,
                    os.path.join(out_dir,
                                 f"m5.{cand['name']}.{direction or 'long'}.json"),
                    spec.get("funding", "charge"))))
            if "mc" in e["harnesses"]:
                mc = spec.get("mc") or {}
                cmds.append(_cmd("mc", mc_argv_tail(
                    cand_path, reg, windows, datasets,
                    mc.get("n_paths") or MC_DEFAULT_N_PATHS, spec["seed"], mc,
                    os.path.join(out_dir, f"{key}.mc.json"),
                    spec.get("funding", "charge"))))
        elif e["kind"] == "gate_ab":
            cmds.append(_cmd("gate_ab", gate_argv_tail(
                e["candidate"], reg, windows, datasets,
                os.path.join(out_dir, f"{e['key']}.<fresh>.gate.json"),
                spec.get("funding", "charge"))))
        else:
            cmds.append(_cmd("m6", m6_argv_tail(
                e["candidate"], reg, windows, datasets,
                spec["resamples"], spec["seed"],
                os.path.join(out_dir, f"{e['key']}.m6.json"),
                spec.get("funding", "charge"))))
    return cmds


def _serializable(entry: dict) -> dict:
    out = {k: entry[k] for k in ("key", "kind", "hypothesis", "verdict",
                                 "limitations", "precondition_errors")}
    out["candidate"] = entry["candidate"]
    out["evidence"] = {h: {"status": r.get("status"), "data": r.get("data"),
                           "close_validation": r.get("close_validation")}
                       for h, r in (entry.get("results") or {}).items()}
    for h, r in (entry.get("results") or {}).items():
        if "stop_policy" in r:
            out["evidence"][h]["stop_policy"] = r["stop_policy"]
        if "identity" in r:
            out["evidence"][h]["identity"] = r["identity"]
        if "inference" in r:
            out["evidence"][h]["inference"] = r["inference"]
        if r.get("failure"):
            out["evidence"][h]["failure"] = r["failure"]
    if entry.get("close_capability_refusal") is not None:
        out["close_capability_refusal"] = entry["close_capability_refusal"]
    out["reproduce"] = reproduction_command(entry)
    return out


def report_close_validation(entries: list) -> dict:
    from backtester import aggregate_close_validations
    children = []
    for e in entries:
        refusal = e.get("close_capability_refusal")
        if refusal is not None:
            children.append(refusal["close_validation"])
        for run in (e.get("results") or {}).values():
            if (run or {}).get("status") == "ok" and "close_validation" in run:
                children.append(run["close_validation"])
    if not children:
        return None
    return aggregate_close_validations(children)


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser()
    add_engine_arguments(p)
    p.add_argument("--spec", required=True, help="Path to a suggest.json spec")
    p.add_argument("--jobs", type=int, default=4)
    p.add_argument("--out-dir", default=None, help="Per-run harness JSON dir "
                   "(default: <spec_dir>/<study>_runs)")
    p.add_argument("--only", default=None, help="Comma list of candidate keys "
                   "(stamps the report EXPLORATORY — the correction is only valid "
                   "over the full family)")
    p.add_argument("--windows", default=None, help="Override spec windows")
    p.add_argument("--datasets", default=None, help="Override spec datasets "
                   "(comma list SYMBOL:TIMEFRAME)")
    p.add_argument("--alpha", type=float, default=None, help="Override correction alpha")
    p.add_argument("--seed", type=int, default=1066)
    p.add_argument("--funding", choices=["charge", "partial", "off"],
                   default="charge")
    p.add_argument("--bootstrap-resamples", type=int, default=10000)
    p.add_argument("--dry-run", action="store_true",
                   help="Print every planned harness command; run nothing")
    p.add_argument("--json", default=None, dest="json_out", help="Write the artifact")
    p.add_argument("--markdown", default=None, dest="markdown_out")
    return p


def main(argv=None) -> int:
    args = build_parser().parse_args(argv)
    select_engine(args)

    spec_path = os.path.abspath(args.spec)
    with open(spec_path) as fh:
        raw = json.load(fh)
    spec = load_spec(raw, os.path.dirname(spec_path))

    if args.windows:
        spec["windows"] = [w.strip() for w in args.windows.split(",") if w.strip()]
        bad = [w for w in spec["windows"] if w not in M1_WINDOWS]
        if bad:
            raise SystemExit(f"unknown windows {bad}; known: {list(M1_WINDOWS)}")
    if args.datasets is not None:
        spec["datasets"] = [d.strip() for d in args.datasets.split(",") if d.strip()]
    if args.alpha is not None:
        spec["correction"]["alpha"] = args.alpha
    spec["seed"] = args.seed
    spec["funding"] = args.funding
    spec["resamples"] = args.bootstrap_resamples

    entries = expand_candidates(spec)
    total = len(entries)
    exploratory = False
    if args.only:
        keys = {k.strip() for k in args.only.split(",") if k.strip()}
        unknown = keys - {e["key"] for e in entries}
        if unknown:
            raise SystemExit(f"unknown candidate keys: {sorted(unknown)}")
        entries = [e for e in entries if e["key"] in keys]
        exploratory = len(entries) < total

    out_dir = args.out_dir or os.path.join(spec["spec_dir"], f"{spec['study']}_runs")

    if args.dry_run:
        for cmd in _dry_run_commands(entries, spec, out_dir):
            print(cmd)
        print("\n# dry-run: nothing executed. " + FOOTER)
        return 0

    os.makedirs(out_dir, exist_ok=True)
    noise_cache, m5_cache = {}, {}
    open_entries = [e for e in entries if e["kind"] == "open"]
    ab_entries = [e for e in entries if e["kind"] == "exit_ab"]
    gate_entries = [e for e in entries if e["kind"] == "gate_ab"]

    for e in open_entries:
        ensure_noise(e, spec, out_dir, noise_cache)
        ensure_m5(e, spec, out_dir, m5_cache)

    with ThreadPoolExecutor(max_workers=max(1, args.jobs)) as ex:
        list(ex.map(lambda e: run_open_entry(e, spec, out_dir, noise_cache, m5_cache),
                    open_entries))
        list(ex.map(lambda e: run_exit_ab_entry(e, spec, out_dir), ab_entries))
        list(ex.map(lambda e: run_gate_ab_entry(e, spec, out_dir), gate_entries))

    tests = collect_family_pvalues(entries)
    correction = apply_family_correction(
        tests, spec["correction"]["alpha"],
        family_size=spec["correction"].get("family_size"))
    for e in entries:
        e["verdict"] = candidate_verdict(e, tests)
    ranked = rank_shortlist(entries)

    report = {
        "study": spec["study"],
        "issue": 1210,
        "registry": spec["registry"],
        "windows": spec["windows"],
        "correction": correction,
        "family_tests": tests,
        "exploratory": exploratory,
        "strategy_engine": engine_identity(),
        "ran": len(entries),
        "total": total,
        "ranked": [_serializable(e) for e in ranked],
        "close_validation": report_close_validation(entries),
        "note": FOOTER,
    }

    text = format_shortlist({**report, "ranked": ranked})
    print(text)

    if args.json_out:
        with open(args.json_out, "w") as fh:
            json.dump(report, fh, indent=2, default=str)
        print(f"\nwrote {args.json_out}")
    if args.markdown_out:
        with open(args.markdown_out, "w") as fh:
            fh.write("```\n" + text + "\n```\n")
        print(f"wrote {args.markdown_out}")

    refused = any(e.get("close_capability_refusal") is not None for e in entries)
    mixed_funding = any(len(_funding_modes(e)) > 1 for e in entries)
    return 1 if (any_gate_failure(entries) or refused or mixed_funding) else 0


if __name__ == "__main__":
    raise SystemExit(main())
