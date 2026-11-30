import json
import math
import os
import shutil
import subprocess
import sys

import pytest

import ledger_compare as lc
import ledger_evidence as le
import ledger_export_contract as contract
import resting_tp_capture
import resting_tp_fill_study

BACKTEST = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
FIXTURE = os.path.join(BACKTEST, "testdata", "ledger_export")
V3 = os.path.join(FIXTURE, "v3")
ADOPTED = os.path.join(V3, "adopted")
FEE_FIXTURE = os.path.join(BACKTEST, "testdata", "fee_evidence")
START = le.parse_instant("2026-01-05T00:00:00Z", "start")
LEGACY_EXPORT_CASE = {"export": "export.json", "comparison_input": "comparison_input.json", "mode": "strict"}


def _load(path):
    with open(path) as fh:
        return json.load(fh)


def _dump(path, obj):
    with open(path, "w") as fh:
        fh.write(json.dumps(obj, indent=2) + "\n")


@pytest.fixture
def work(tmp_path):
    shutil.copytree(os.path.join(FIXTURE, "market"), tmp_path / "market")
    return tmp_path


def _build(work, export_src, name):
    export = work / f"{name}_export.json"
    shutil.copyfile(export_src, export)
    out = work / f"{name}_input.json"
    rc = le.main(["--export", str(export), "--market-manifest", str(work / "market" / "manifest.json"),
                  "--dataset", "BTC 1h", "--window", "comparison", "--output", str(out)])
    assert rc == 0
    return export, out


def _compare(work, export, cin, mode="strict", name="report.json"):
    out = work / name
    rc = lc.main(["--export", str(export), "--comparison-input", str(cin), "--mode", mode, "--output", str(out)])
    return rc, _load(out)


def _refusal_fields(rep, reason):
    return sorted(r.get("field") for r in rep["eligibility"]["refusals"] if r["reason"] == reason)


def _reasons(rep):
    return {r["reason"] for r in rep["eligibility"]["refusals"]}


def test_capture_and_in_process_reads_of_the_same_rows_share_booked_sections():
    for capture, in_process in (("export.json", "in_process_export.json"),
                                ("export_scale_in.json", "in_process_export_scale_in.json"),
                                ("export_manual.json", "in_process_export_manual.json")):
        cap = _load(os.path.join(V3, capture))
        inp = _load(os.path.join(V3, in_process))
        assert contract.source_kind(cap) == contract.SOURCE_CAPTURE
        assert contract.source_kind(inp) == contract.SOURCE_IN_PROCESS
        assert lc.booked_sections_sha256(cap) == lc.booked_sections_sha256(inp)
        legacy = _load(os.path.join(FIXTURE, capture))
        assert lc.booked_sections_sha256(legacy) == lc.booked_sections_sha256(cap)
        assert contract.capture_manifest_sha256(cap) == legacy["capture_manifest_sha256"]
        assert contract.capture_manifest_sha256(inp) is None


def test_a_rebound_legacy_input_keeps_its_outcome_on_a_version_3_capture_and_refuses_an_in_process_export(work):
    legacy = next(c for c in _load(os.path.join(FIXTURE, "legacy_outcomes.json"))["cases"]
                  if all(c[k] == v for k, v in LEGACY_EXPORT_CASE.items()))
    cin = _load(os.path.join(FIXTURE, "comparison_input.json"))
    cin["export"]["schema_version"] = 3
    cin_path = work / "legacy_input.json"
    _dump(cin_path, cin)
    capture = work / "capture.json"
    shutil.copyfile(os.path.join(V3, "export.json"), capture)
    rc, rep = _compare(work, capture, cin_path, name="legacy_capture.json")
    assert rc == legacy["exit_code"]
    assert rep["outcome"] == legacy["outcome"]
    assert len(rep["eligibility"]["refusals"]) == legacy["refusals"]
    assert rep["provenance"]["source_kind"] == contract.SOURCE_CAPTURE

    in_process = work / "in_process.json"
    shutil.copyfile(os.path.join(V3, "in_process_export.json"), in_process)
    rc, rep = _compare(work, in_process, cin_path, name="legacy_in_process.json")
    assert rc == lc.EXIT_NOT_STRICT
    assert rep["outcome"] == "refused"
    assert _refusal_fields(rep, "input_binding") == ["capture_manifest_sha256", "source_kind"]
    detail = next(r["detail"] for r in rep["eligibility"]["refusals"] if r.get("field") == "source_kind")
    assert detail.startswith(contract.IN_PROCESS_UNSUPPORTED)


def test_version_5_bindings_refuse_any_changed_export_kind_selection_or_evidence(work):
    export, cin_path = _build(work, os.path.join(ADOPTED, "clean.json"), "bound")
    rc, rep = _compare(work, export, cin_path, name="bound.json")
    assert rep["provenance"]["adopted_evidence"]["bound"] is True
    assert rep["provenance"]["adopted_evidence"]["derived_sections_match"] is True
    assert "input_binding" not in _reasons(rep)

    def run_with(edit_export=None, edit_input=None, name="case"):
        e = work / f"{name}_export.json"
        c = work / f"{name}_input.json"
        shutil.copyfile(export, e)
        shutil.copyfile(cin_path, c)
        if edit_export:
            edit_export(e)
        if edit_input:
            doc = _load(c)
            edit_input(doc)
            _dump(c, doc)
        rc, rep = _compare(work, e, c, name=f"{name}.json")
        assert rc == lc.EXIT_NOT_STRICT
        assert rep["outcome"] == "refused"
        return _refusal_fields(rep, "input_binding")

    def whitespace(path):
        with open(path, "ab") as fh:
            fh.write(b" ")

    def edit_gap(path):
        doc = _load(path)
        doc["adopted_evidence"]["cash_events"][0]["after_cash"] += 1
        _dump(path, doc)

    def flip_kind(doc):
        doc["export"]["source_kind"] = contract.SOURCE_CAPTURE

    def other_selection(doc):
        doc["export"]["selection"]["storage_strategy_id"] = "hl-other"

    def claim_controls(doc):
        doc["capability_evidence"]["portfolio_controls"] = {"status": "verified", "rule": "attested",
                                                            "evidence": "hand edit"}

    def claim_cash(doc):
        doc["starting_state"]["cash_usd"]["value"] += 1

    assert run_with(edit_export=whitespace, name="ws") == ["artifact_sha256"]
    assert run_with(edit_export=edit_gap, name="ev") == ["adopted_evidence_sha256", "artifact_sha256"]
    assert run_with(edit_input=flip_kind, name="kind") == ["source_kind"]
    assert run_with(edit_input=other_selection, name="sel") == ["selection"]
    assert run_with(edit_input=claim_controls, name="ctl") == ["derived_sections"]
    assert run_with(edit_input=claim_cash, name="cash") == ["derived_sections"]


def _anchor_replay(export_doc, cin):
    anchor = cin["starting_state"]["cash_usd"]["rule_inputs"]["anchor"]
    check = next(c for c in export_doc["adopted_evidence"]["cut_checks"]
                 if c["run_id"] == anchor["run_id"] and c["boundary_seq"] == anchor["boundary_seq"])
    events = le._events(export_doc)
    return check["anchor_cash"] + math.fsum(
        e["delta"] for e in events if e["rowid"] > check["anchor_cut"]["max_row_id"] and e["ts"] < START)


def _scenario(work, name, mode="strict"):
    export, cin = _build(work, os.path.join(ADOPTED, f"{name}.json"), f"{name}_{mode}")
    rc, rep = _compare(work, export, cin, mode=mode, name=f"{name}_{mode}.json")
    assert rep["outcome"] != "strict_success"
    assert rep["drift_summary"]["label"] not in ("consistent", "drift", "no_trades")
    assert rc == lc.EXIT_NOT_STRICT
    return _load(export), _load(cin), rep


def test_clean_coverage_verifies_the_starting_state_and_still_refuses_unproven_controls(work):
    doc, cin, rep = _scenario(work, "clean")
    cash = cin["starting_state"]["cash_usd"]
    assert cash["status"] == "verified" and cash["rule"] == le.JOURNAL_ANCHOR_RULE
    assert abs(cash["value"] - _anchor_replay(doc, cin)) <= 1e-9
    assert cin["starting_state"]["inventory"]["status"] == "verified"
    assert cin["historical_configuration"]["coverage"]["status"] == "verified"
    assert rep["starting_state"]["cash_usd"]["status"] == "verified"
    assert rep["starting_state"]["inventory"]["status"] == "verified"
    assert "capability_portfolio_controls" in _reasons(rep)
    assert cin["capability_evidence"]["portfolio_controls"]["status"] == "unverified"

    _, _, approx = _scenario(work, "clean", mode="approximate")
    assert approx["outcome"] == "incomplete"
    assert "max_drawdown_pct" in {a["feature"] for a in approx["eligibility"]["approximations"]}


def test_a_journal_gap_leaves_the_historical_configuration_missing_with_its_reason(work):
    _, cin, rep = _scenario(work, "journal_gap")
    item = next(u for u in rep["eligibility"]["unverified"] if u["input"] == "historical_configuration")
    assert item["reason"] == "historical_configuration_missing"
    assert "save_failed" in item["journal_reasons"]
    assert cin["historical_configuration"]["timeline"] == []
    assert rep["outcome"] == "unverified"


def test_an_in_window_revision_change_is_an_unsupported_transition(work):
    _, cin, rep = _scenario(work, "revision_change")
    assert "configuration_transition_unsupported" in _reasons(rep)
    assert len(cin["historical_configuration"]["timeline"]) == 2


def test_a_cash_event_bound_to_the_anchor_is_applied_zero_more_times(work):
    doc, cin, _ = _scenario(work, "cash_event_anchor")
    event = next(c for c in doc["adopted_evidence"]["cash_events"] if c["reason"] == "fixed_capital_reload")
    replay = _anchor_replay(doc, cin)
    cash = cin["starting_state"]["cash_usd"]
    assert cash["status"] == "verified" and abs(cash["value"] - replay) <= 1e-9
    assert abs(cash["value"] - (replay + event["after_cash"] - event["before_cash"])) > 1


@pytest.mark.parametrize("name,reason", [("changed_row", "ledger_cut_mismatch"),
                                         ("late_backdated", "late_backdated_posting"),
                                         ("unknown_anchor", "anchor_unknown:pin_failed")])
def test_an_unproven_ledger_or_anchor_leaves_cash_and_inventory_unverified(work, name, reason):
    _, cin, rep = _scenario(work, name)
    cash = cin["starting_state"]["cash_usd"]
    assert cash["status"] == "unverified" and cash["value"] is None
    assert reason in cash["reasons"]
    assert cin["starting_state"]["inventory"]["status"] == "unverified"
    assert rep["starting_state"]["cash_usd"]["status"] == "unverified"
    assert rep["starting_state"]["inventory"]["status"] == "unverified"


def test_a_proven_non_flat_start_is_the_seeded_inventory_refusal(work):
    _, cin, rep = _scenario(work, "non_flat_start")
    assert cin["starting_state"]["inventory"]["non_flat_positions"] == ["p2"]
    assert "seeded_inventory_unsupported" in _reasons(rep)


def test_an_export_without_a_journal_cannot_verify_cash_or_configuration(work):
    _, cin = _build(work, os.path.join(V3, "in_process_export.json"), "nojournal")
    doc = _load(cin)
    assert doc["starting_state"]["cash_usd"]["status"] == "unverified"
    assert doc["historical_configuration"]["coverage"]["status"] == "unverified"
    assert "journal_not_running" in doc["historical_configuration"]["coverage"]["reasons"]


def _fee_run(*exports):
    args = [sys.executable, os.path.join(BACKTEST, "fee_evidence.py")]
    for e in exports:
        args += ["--export", e]
    return subprocess.run(args, capture_output=True, text=True, cwd=BACKTEST)


def test_fee_evidence_reads_version_3_captures_and_refuses_in_process_exports():
    for path in (os.path.join(FEE_FIXTURE, "export_live_v3.json"), os.path.join(V3, "export.json")):
        proc = _fee_run(path)
        assert proc.returncode == 0, proc.stderr
        rep = json.loads(proc.stdout)
        assert rep["inputs"]["exports"][0]["source_kind"] == contract.SOURCE_CAPTURE
        assert rep["inputs"]["exports"][0]["capture_manifest_sha256"] == contract.capture_manifest_sha256(_load(path))
    proc = _fee_run(os.path.join(V3, "in_process_export.json"))
    assert proc.returncode != 0
    assert contract.IN_PROCESS_UNSUPPORTED in proc.stderr


def test_resting_tools_read_version_3_captures_and_refuse_in_process_exports():
    capture = os.path.join(V3, "export.json")
    in_process = os.path.join(V3, "in_process_export.json")
    assert resting_tp_capture.read_export_targets(capture) == resting_tp_capture.read_export_targets(
        os.path.join(FIXTURE, "export.json"))
    positions, hashes = resting_tp_fill_study.load_exports([capture])
    legacy_positions, _ = resting_tp_fill_study.load_exports([os.path.join(FIXTURE, "export.json")])
    assert positions == legacy_positions and len(hashes) == 1
    with pytest.raises(resting_tp_capture.CaptureError) as exc:
        resting_tp_capture.read_export_targets(in_process)
    assert contract.IN_PROCESS_UNSUPPORTED in str(exc.value)
    with pytest.raises(resting_tp_fill_study.StudyError) as exc:
        resting_tp_fill_study.load_exports([in_process])
    assert contract.IN_PROCESS_UNSUPPORTED in str(exc.value)
