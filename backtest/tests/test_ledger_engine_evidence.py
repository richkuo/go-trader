import json
import os
import shutil

import pytest

import ledger_compare as lc
import ledger_evidence as le
import ledger_export_contract as contract
import registry_loader
import resting_tp_capture
import resting_tp_fill_study

BACKTEST = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
FIXTURE = os.path.join(BACKTEST, "testdata", "ledger_export")
CURRENT = os.path.join(FIXTURE, "v6")
ENGINE_CODES = {lc.ENGINE_MISMATCH, lc.ENGINE_UNPROVEN}


def _load(path):
    with open(path) as fh:
        return json.load(fh)


def _dump(path, obj):
    with open(path, "w") as fh:
        fh.write(json.dumps(obj, indent=2) + "\n")


def _adopted(name, version="v6"):
    return _load(os.path.join(FIXTURE, version, "adopted", f"{name}.json"))


@pytest.fixture
def work(tmp_path, monkeypatch):
    monkeypatch.delenv("GO_TRADER_STRATEGY_ENGINE", raising=False)
    shutil.copytree(os.path.join(FIXTURE, "market"), tmp_path / "market")
    return tmp_path


def _build(work, doc, name):
    export, out = work / f"{name}_export.json", work / f"{name}_input.json"
    _dump(export, doc)
    assert le.main(["--export", str(export), "--market-manifest", str(work / "market" / "manifest.json"),
                    "--dataset", "BTC 1h", "--window", "comparison", "--output", str(out)]) == 0
    return export, out


def _compare(work, export, cin, *options):
    out = work / f"report_{len(os.listdir(work))}.json"
    code = lc.main(["--export", str(export), "--comparison-input", str(cin), "--output", str(out), *options])
    rep = _load(out)
    assert code == rep["exit_code"]
    return rep


def _refusals(rep):
    return {r["reason"]: r["detail"] for r in rep["eligibility"]["refusals"] if r["reason"] in ENGINE_CODES}


@pytest.mark.parametrize("mode,version", [("strict", "v6"), ("approximate", "v6"), ("approximate", "v5")])
def test_a_matching_engine_passes_and_another_or_a_mixed_window_is_refused_before_the_registry_loads(work, monkeypatch, mode, version):
    export, cin = _build(work, _adopted("clean", version), "clean")
    assert _load(cin)["schema_version"] == le.ENGINE_INPUT_VERSION
    rep = _compare(work, export, cin, "--mode", mode)
    assert not _refusals(rep) and rep["strict_checks"]["strategy_engines_match"] is True
    assert rep["decision_engines"]["recorded"]["engines"] == ["python"] and rep["decision_engines"]["replay"] == "python"
    assert not any(r["reason"].startswith(("capability_portfolio", "input_binding")) for r in rep["eligibility"]["refusals"])

    order = []
    real_load, real_check = registry_loader.load_registry, lc.require_same_engine
    monkeypatch.setattr(registry_loader, "load_registry", lambda *a: order.append("registry") or real_load(*a))
    monkeypatch.setattr(lc, "require_same_engine", lambda *a: order.append("check") or real_check(*a))
    for name, engines in (("engine_go", ["go"]), ("engine_switch", ["go", "python"])):
        order.clear()
        rep = _compare(work, *_build(work, _adopted(name, version), name), "--mode", mode)
        assert rep["outcome"] == "refused" and rep["strict_checks"]["simulation_ran"] is False
        assert set(_refusals(rep)) == {lc.ENGINE_MISMATCH} and "--allow-mixed-engines" in _refusals(rep)[lc.ENGINE_MISMATCH]
        assert rep["decision_engines"]["recorded"]["engines"] == engines
        assert order[:len(engines)] == ["check"] * len(engines)


def test_the_override_names_both_sides_and_cannot_claim_strict_success_or_bypass_another_refusal(work):
    pair = _build(work, _adopted("engine_switch"), "mixed")
    rep = _compare(work, *pair, "--mode", "approximate", "--allow-mixed-engines")
    assert not _refusals(rep) and rep["outcome"] == "incomplete" and rep["strict_success"] is False
    assert rep["strict_checks"]["simulation_ran"] is True and rep["strict_checks"]["strategy_engines_match"] is False
    note = next(a for a in rep["eligibility"]["approximations"] if a.get("reason_code") == lc.ENGINE_MISMATCH)
    assert "go and python" in note["assumption"] and "python replays" in note["assumption"]

    strict = _compare(work, *pair, "--allow-mixed-engines")
    assert strict["strict_success"] is False and "stop_inputs_unverified" in {
        r.get("reason_code") or r["reason"] for r in strict["eligibility"]["refusals"]}
    changed = _compare(work, *_build(work, _adopted("revision_change"), "changed"), "--allow-mixed-engines")
    assert "configuration_transition_unsupported" in {r["reason"] for r in changed["eligibility"]["refusals"]}
    manual = _load(os.path.join(CURRENT, "export_manual.json"))
    rep = _compare(work, *_build(work, manual, "manual"), "--mode", "approximate", "--allow-mixed-engines")
    assert set(_refusals(rep)) == {lc.ENGINE_UNPROVEN} and rep["strict_checks"]["simulation_ran"] is False


def _sign(rec):
    rec["row"]["record_digest"] = contract.journal_row_digest(contract.ENGINE_SPAN_TABLE, rec["row"])


def _edit_change(**values):
    def edit(doc):
        rec = doc["engine_evidence"]["changes"][1]
        rec["row"].update(values)
        _sign(rec)
    return edit


def _drop_change(doc):
    del doc["engine_evidence"]["changes"][1]


def _foreign(doc):
    ev, other = doc["engine_evidence"], _adopted("engine_go")["engine_evidence"]
    ev.update(chains=other["chains"], changes=other["changes"])


def _other_owner(doc):
    doc["engine_evidence"] = _adopted("engine_go")["engine_evidence"]


def _flip_engine(doc):
    for rec in doc["engine_evidence"]["changes"]:
        rec["row"]["changes"] = rec["row"]["changes"].replace('"go"', '"python"')


def _invalid(doc):
    doc["engine_evidence"]["chains"][0].update(valid=False, invalid_reason="engine_span_chain_broken")


def _incomplete(doc):
    chain = doc["engine_evidence"]["chains"][0]
    chain["last"]["row"]["status"] = "change_overflow"
    _sign(chain["last"])


def _unbound(doc):
    doc["engine_evidence"]["chains"][0]["last"]["boundary"] = None


def _stale(doc):
    ev = doc["engine_evidence"]
    ev["chains"][0].update(last=ev["changes"][-1], max_boundary_seq=3, boundaries=3)


def _absent(doc):
    doc["engine_evidence"].update(status="unavailable", reason="engine_table_absent", row_digests="not_applicable",
                                  owner_key=None, chains=[], changes=[])


@pytest.mark.parametrize("edit,why", [
    (_absent, "engine_table_absent"),
    (_drop_change, "engine_change_missing"),
    (_flip_engine, "engine_record_altered"),
    (_edit_change(changes='[{"at":"2026-01-05T02:00:00Z","engine":"rust"}]'), "engine_change_invalid"),
    (_edit_change(changes='[{"at":"2026-01-05T03:00:00Z","engine":"python"}]'), "engine_change_out_of_order"),
    (_edit_change(partition="paper:alt"), "foreign_engine_record"),
    (_foreign, "foreign_engine_record"),
    (_other_owner, "foreign_engine_evidence"),
    (_invalid, "engine_span_chain_broken"),
    (_incomplete, "engine_span_incomplete"),
    (_unbound, "engine_boundary_missing"),
    (_stale, "no_covering_engine_history"),
])
def test_missing_stale_incomplete_altered_or_foreign_history_is_refused_with_the_override(work, edit, why):
    doc = _adopted("engine_switch")
    edit(doc)
    pair = _build(work, doc, "bad")
    rep = _compare(work, *pair, "--mode", "approximate", "--allow-mixed-engines")
    assert rep["outcome"] == "refused" and rep["strict_checks"]["simulation_ran"] is False
    assert set(_refusals(rep)) == {lc.ENGINE_UNPROVEN} and why in _refusals(rep)[lc.ENGINE_UNPROVEN]


def _truncate(doc):
    del doc["engine_evidence"]["changes"][0]
    doc["engine_evidence"]["truncated"] = True


@pytest.mark.parametrize("scenario,start,end,status,engines", [
    ("engine_switch", "2026-01-04T22:00:00Z", "2026-01-05T02:00:00Z", "verified", ["go"]),
    ("engine_switch", "2026-01-04T22:00:00Z", "2026-01-05T03:00:00Z", "verified", ["go", "python"]),
    ("engine_switch", "2026-01-05T02:00:00Z", "2026-01-05T10:00:00Z", "verified", ["go", "python"]),
    ("engine_switch", "2026-01-05T03:00:00Z", "2026-01-05T10:00:00Z", "verified", ["python"]),
    ("engine_switch", "2026-01-05T03:00:00Z", "2026-01-05T11:00:00Z", "verified", ["go", "python"]),
    ("engine_switch", "2026-01-05T10:00:00Z", "2026-01-06T20:00:00Z", "verified", ["go", "python"]),
    ("engine_switch", "2026-01-05T11:00:00Z", "2026-01-06T20:00:00Z", "verified", ["go"]),
    ("journal_gap", "2026-01-04T23:00:00Z", "2026-01-05T09:00:00Z", "unproven", []),
    ("journal_gap", "2026-01-05T11:00:00Z", "2026-01-06T20:00:00Z", "verified", ["python"]),
    ("clean", "2026-01-04T02:00:00Z", "2026-01-05T00:00:00Z", "unproven", []),
    ("truncated", "2026-01-05T11:00:00Z", "2026-01-06T20:00:00Z", "verified", ["go"]),
    ("truncated", "2026-01-04T22:00:00Z", "2026-01-05T02:00:00Z", "unproven", []),
])
def test_the_built_input_and_the_report_agree_on_the_engines_at_the_window_edges(work, scenario, start, end, status, engines):
    manifest = _load(work / "market" / "manifest.json")
    manifest["warmup_bars"] = 48
    manifest["windows"]["comparison"].update(start=start, end=end)
    _dump(work / "market" / "manifest.json", manifest)
    doc = _adopted("engine_switch" if scenario == "truncated" else scenario)
    if scenario == "truncated":
        _truncate(doc)
    rep = _compare(work, *_build(work, doc, "edge"), "--mode", "approximate")
    assert (rep["decision_engines"]["recorded"]["status"], rep["decision_engines"]["recorded"]["engines"]) == (status, engines)
    want = {lc.ENGINE_UNPROVEN} if status == "unproven" else set() if engines == ["python"] else {lc.ENGINE_MISMATCH}
    assert set(_refusals(rep)) == want


def test_an_input_that_cannot_bind_the_history_or_was_edited_is_refused(work):
    doc = _adopted("engine_go")
    export, cin_path = _build(work, doc, "go")
    cin = _load(cin_path)
    edited = json.loads(json.dumps(cin))
    edited["decision_engines"].update(engines=["python"])
    older = json.loads(json.dumps(cin))
    older["schema_version"] = le.CONTROL_INPUT_VERSION
    del older["export"]["engine_evidence_sha256"], older["decision_engines"]
    for name, bad, field in (("edited", edited, "derived_sections"), ("older", older, "engine_evidence")):
        path = work / f"{name}.json"
        _dump(path, bad)
        rep = _compare(work, export, path, "--mode", "approximate", "--allow-mixed-engines")
        assert field in {r.get("field") for r in rep["eligibility"]["refusals"] if r["reason"] == "input_binding"}
        assert set(_refusals(rep)) == {lc.ENGINE_UNPROVEN} and rep["outcome"] == "refused"
    v4_export = work / "v4.json"
    _dump(v4_export, _adopted("clean", "v4"))
    rep = _compare(work, v4_export, cin_path)
    assert "schema" in {r.get("field") for r in rep["eligibility"]["refusals"] if r["reason"] == "input_binding"}


@pytest.mark.parametrize("version,input_version", [("v3", 5), ("v4", 6)])
def test_older_exports_keep_their_binding_and_label_python_as_an_assumption(work, version, input_version):
    export, cin = _build(work, _adopted("clean", version), version)
    assert _load(cin)["schema_version"] == input_version and "decision_engines" not in _load(cin)
    rep = _compare(work, export, cin, "--mode", "approximate")
    assert not _refusals(rep) and rep["strict_checks"]["simulation_ran"] is True
    assert rep["decision_engines"]["recorded"]["status"] == "assumed"
    assert rep["decision_engines"]["recorded"]["engines"] == ["python"]


def test_current_exports_validate_and_the_capture_only_tools_keep_their_rule():
    for name in os.listdir(os.path.join(CURRENT, "adopted")):
        doc = _load(os.path.join(CURRENT, "adopted", name))
        lc.validate_export(doc)
        for rec in doc["engine_evidence"]["changes"]:
            assert contract.journal_row_digest(contract.ENGINE_SPAN_TABLE, rec["row"]) == rec["row"]["record_digest"]
    bad = _adopted("clean")
    del bad["engine_evidence"]["changes"][0]["boundary"]
    with pytest.raises(lc.LedgerInputError):
        lc.validate_export(bad)
    capture, in_process = os.path.join(CURRENT, "export.json"), os.path.join(CURRENT, "in_process_export.json")
    assert lc.booked_sections_sha256(_load(capture)) == lc.booked_sections_sha256(_load(os.path.join(FIXTURE, "v4", "export.json")))
    assert resting_tp_capture.read_export_targets(capture) and resting_tp_fill_study.load_exports([capture])
    for read, error in ((resting_tp_capture.read_export_targets, resting_tp_capture.CaptureError),
                        (lambda p: resting_tp_fill_study.load_exports([p]), resting_tp_fill_study.StudyError)):
        with pytest.raises(error, match=contract.IN_PROCESS_UNSUPPORTED):
            read(in_process)


@pytest.mark.parametrize("edit", [
    lambda ev: ev.pop("pair"),
    lambda ev: ev["pair"].update(extra=1),
    lambda ev: ev["pair"].update(basis="none"),
    lambda ev: ev["pair"].update(relation=None),
    lambda ev: ev["pair"].update(journal_id=None),
    lambda ev: ev["pair"].update(append_seq=0),
    lambda ev: ev["pair"].update(commit_id=None),
])
def test_evidence_without_a_proven_journal_pair_is_refused_by_the_builder_and_the_comparator(work, edit):
    export, cin = _build(work, _adopted("clean"), "clean")
    bad = _adopted("clean")
    edit(bad["adopted_evidence"])
    _dump(export, bad)
    assert le.main(["--export", str(export), "--market-manifest", str(work / "market" / "manifest.json"),
                    "--dataset", "BTC 1h", "--window", "comparison", "--output", str(work / "refused.json")]) != 0
    assert not (work / "refused.json").exists()
    out = work / "refused_report.json"
    assert lc.main(["--export", str(export), "--comparison-input", str(cin), "--output", str(out)]) != 0
