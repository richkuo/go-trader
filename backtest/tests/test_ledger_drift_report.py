import json
import os

import pytest

import ledger_compare as lc

FIXTURE = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "testdata", "ledger_export"))


def _load(path):
    with open(path) as fh:
        return json.load(fh)


LEGACY = _load(os.path.join(FIXTURE, "legacy_outcomes.json"))


def _legacy_record(rc, rep):
    return {
        "exit_code": rc,
        "outcome": rep["outcome"],
        "false_strict_checks": sorted(k for k, v in rep["strict_checks"].items() if not v),
        "matched": len(rep["matching"]["matched"]),
        "ambiguous": len(rep["matching"]["ambiguous"]),
        "unmatched_booked": len(rep["matching"]["unmatched_booked"]),
        "unmatched_simulated": len(rep["matching"]["unmatched_simulated"]),
        "refusals": len(rep["eligibility"]["refusals"]),
    }


def _run_fixture(tmp_path, export, comparison_input, mode, name="report.json"):
    out = tmp_path / name
    rc = lc.main(["--export", os.path.join(FIXTURE, export),
                  "--comparison-input", os.path.join(FIXTURE, comparison_input),
                  "--mode", mode, "--output", str(out)])
    return rc, _load(out)


@pytest.mark.parametrize("case", LEGACY["cases"], ids=lambda c: f"{c['export']}:{c['mode']}")
def test_legacy_fixture_outcomes_are_unchanged(tmp_path, case):
    rc, rep = _run_fixture(tmp_path, case["export"], case["comparison_input"], case["mode"])
    expected = {k: v for k, v in case.items() if k not in ("export", "comparison_input", "mode")}
    assert _legacy_record(rc, rep) == expected
    assert rep["exit_code"] == rc
