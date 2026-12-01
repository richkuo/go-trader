import copy
import hashlib
import json
import os
import shutil

import pytest

import ledger_compare as lc
import ledger_drift_run as ldr
import ledger_evidence as le
import ledger_export_contract as contract

BACKTEST = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
FIXTURE = os.path.join(BACKTEST, "testdata", "ledger_export")
V4_ADOPTED = os.path.join(FIXTURE, "v4", "adopted")
V3_ADOPTED = os.path.join(FIXTURE, "v3", "adopted")
CONTROL_CODES = (le.CONTROL_ACTED, le.CONTROL_MISSING, le.CONTROL_UNCOVERED, le.CONTROL_INCOMPLETE)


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


def _build(work, doc, name):
    export = work / f"{name}_export.json"
    _dump(export, doc)
    out = work / f"{name}_input.json"
    rc = le.main(["--export", str(export), "--market-manifest", str(work / "market" / "manifest.json"),
                  "--dataset", "BTC 1h", "--window", "comparison", "--output", str(out)])
    assert rc == 0
    return export, out


def _compare(work, export, cin, mode="strict", name="report.json"):
    out = work / name
    lc.main(["--export", str(export), "--comparison-input", str(cin), "--mode", mode, "--output", str(out)])
    return _load(out)


def _scenario(work, name, mode="strict", edit=None):
    doc = _load(os.path.join(V4_ADOPTED, f"{name}.json"))
    if edit is not None:
        edit(doc)
    tag = f"{name}_{mode}_{len(os.listdir(work))}"
    export, cin = _build(work, doc, tag)
    return _load(cin), _compare(work, export, cin, mode, f"{tag}_report.json")


def _codes(rep):
    return {r.get("reason_code") or r["reason"] for r in rep["eligibility"]["refusals"]}


def _control_codes(rep):
    return _codes(rep) & set(CONTROL_CODES)


def _row(rep, field):
    return next(r for r in rep["eligibility"]["capability_matrix"] if r["field"] == field
                and r["category"] in ("portfolio_controls", "notification"))


def _records(doc):
    return doc["control_evidence"]["records"]


def _edit_controls(record, mutate):
    controls = json.loads(record["row"]["controls"])
    mutate(controls)
    record["row"]["controls"] = json.dumps(controls, separators=(",", ":"), sort_keys=True)


def test_a_clean_bound_span_clears_the_portfolio_control_refusal_and_keeps_the_stop_input_refusal(work):
    cin, rep = _scenario(work, "clean")
    assert cin["schema_version"] == le.CONTROL_INPUT_VERSION
    assert "control_evidence_sha256" in cin["export"]
    pc = cin["capability_evidence"]["portfolio_controls"]
    assert pc["status"] == "verified" and pc["rule"] == le.CONTROL_RULE and pc["reason"] is None
    assert all(c["status"] == "verified" for c in pc["controls"].values())
    assert rep["provenance"]["adopted_evidence"]["derived_sections_match"] is True
    assert "capability_portfolio_controls" not in _codes(rep)
    assert not _control_codes(rep)
    assert "stop_inputs_unverified" in _codes(rep)
    for field in ("max_drawdown_pct", "portfolio_risk.max_drawdown_pct", "portfolio_controls.carried_state"):
        assert _row(rep, field)["decision"] == "requires_evidence_verified", field
    assert _row(rep, "circuit_breaker")["decision"] == "inactive"
    assert _row(rep, "portfolio_risk.warn_threshold_pct")["decision"] == "informational"


def test_a_latched_kill_switch_inside_the_interval_refuses_with_control_acted(work):
    cin, rep = _scenario(work, "control_acted")
    pc = cin["capability_evidence"]["portfolio_controls"]
    assert pc["status"] == "unverified" and pc["reason"] == le.CONTROL_ACTED
    assert pc["controls"]["kill_switch"]["reason_code"] == le.CONTROL_ACTED
    assert pc["controls"]["cb_drawdown"]["status"] == "verified"
    assert le.CONTROL_ACTED in _codes(rep)
    assert _row(rep, "portfolio_risk.max_drawdown_pct")["reason_code"] == le.CONTROL_ACTED
    assert _row(rep, "max_drawdown_pct")["decision"] == "requires_evidence_verified"

    _, approx = _scenario(work, "control_acted", mode="approximate")
    assert approx["outcome"] != "strict_success" and approx["strict_success"] is False
    codes = {a.get("reason_code") for a in approx["eligibility"]["approximations"]}
    assert le.CONTROL_ACTED in codes
    reason_codes, _ = ldr._collect_reasons(approx)
    assert le.CONTROL_ACTED in reason_codes


@pytest.mark.parametrize("name", ["journal_gap", "revision_change"])
def test_a_journal_gap_or_reload_inside_the_window_cannot_verify_controls(work, name):
    cin, rep = _scenario(work, name)
    pc = cin["capability_evidence"]["portfolio_controls"]
    assert pc["status"] == "unverified" and pc["reason"] == le.CONTROL_INCOMPLETE
    assert pc["span"]["status"] == "incomplete"


def _set_status(status, reason):
    def edit(doc):
        rec = _records(doc)[-1]
        _edit_controls(rec, lambda c: c["pause"].update(status=status, reasons=[reason]))
    return edit


@pytest.mark.parametrize("edit,code,why", [
    (_set_status("missing", "risk check not observed"), le.CONTROL_MISSING, "risk check not observed"),
    (_set_status("unverified", "check_not_evaluated"), le.CONTROL_UNCOVERED, "check_not_evaluated"),
    (lambda d: _records(d)[-1]["row"].update(breaks=json.dumps(["unobserved_lane:manual_action"]),
                                             status="incomplete"),
     le.CONTROL_UNCOVERED, "unobserved_lane:manual_action"),
    (lambda d: _records(d)[-1]["row"].update(breaks=json.dumps(["unobserved_lane:persistence_hold"]),
                                             status="incomplete"),
     le.CONTROL_UNCOVERED, "unobserved_lane:persistence_hold"),
    (lambda d: _records(d)[-1]["row"].update(breaks=json.dumps(["restart"]), status="incomplete"),
     le.CONTROL_INCOMPLETE, "restart"),
    (lambda d: _records(d).pop(-2), le.CONTROL_INCOMPLETE, "window_edge_uncovered"),
    (lambda d: _records(d)[-1]["row"].update(previous_span_seq=1), le.CONTROL_INCOMPLETE, "span_chain_gap"),
    (lambda d: _records(d)[-1]["row"].update(covered_from="2026-01-05T10:00:01Z"), le.CONTROL_INCOMPLETE,
     "span_chain_gap"),
    (lambda d: _records(d)[-1]["row"].update(boundary_digest="0" * 64), le.CONTROL_INCOMPLETE,
     "boundary_mismatch:record_digest"),
    (lambda d: _records(d)[-1]["row"].update(owner_key="stale|owner"), le.CONTROL_INCOMPLETE, "foreign_owner"),
    (lambda d: d["control_evidence"].update(owner_key="other|owner"), le.CONTROL_INCOMPLETE,
     "foreign_control_evidence"),
    (lambda d: _records(d)[-1].update(binding="boundary_missing", boundary=None), le.CONTROL_INCOMPLETE,
     "boundary_boundary_missing"),
    (lambda d: _records(d)[-1]["row"].update(generation=99), le.CONTROL_INCOMPLETE, "boundary_mismatch:generation"),
    (lambda d: d["control_evidence"].update(status="unavailable", reason="control_table_absent", records=[]),
     le.CONTROL_INCOMPLETE, "control_evidence_control_table_absent"),
])
def test_missing_inconsistent_stale_or_foreign_evidence_cannot_verify(work, edit, code, why):
    cin, rep = _scenario(work, "clean", edit=edit)
    pc = cin["capability_evidence"]["portfolio_controls"]
    assert pc["status"] == "unverified" and pc["reason"] == code, pc
    assert any(why in d for c in pc["controls"].values() for d in c["details"]), pc
    assert code in _codes(rep)
    assert "capability_portfolio_controls" not in _codes(rep)


def test_an_action_outside_the_window_does_not_refuse_but_an_edge_overlap_does(work):
    def move(at_from, at_to):
        def edit(doc):
            rec = _records(doc)[0]
            _edit_controls(rec, lambda c: c["kill_switch"].update(
                actions=[{"from": at_from, "to": at_to, "detail": "test latch"}]))
        return edit

    cin, _ = _scenario(work, "clean", edit=move("2026-01-04T03:00:00Z", "2026-01-04T03:00:00Z"))
    assert cin["capability_evidence"]["portfolio_controls"]["status"] == "verified"

    def edge(doc):
        rec = _records(doc)[2]
        _edit_controls(rec, lambda c: c["kill_switch"].update(
            actions=[{"from": "2026-01-04T22:00:00Z", "to": "2026-01-04T23:00:00Z", "detail": "edge latch"}]))

    cin, rep = _scenario(work, "clean", edit=edge)
    assert cin["capability_evidence"]["portfolio_controls"]["reason"] == le.CONTROL_ACTED
    assert le.CONTROL_ACTED in _codes(rep)


def test_an_input_edited_to_claim_verification_is_refused(work):
    clean_cin, _ = _scenario(work, "clean")
    doc = _load(os.path.join(V4_ADOPTED, "control_acted.json"))
    export, cin_path = _build(work, doc, "claimed")
    cin = _load(cin_path)
    cin["capability_evidence"]["portfolio_controls"] = clean_cin["capability_evidence"]["portfolio_controls"]
    _dump(cin_path, cin)
    rep = _compare(work, export, cin_path, name="claimed_report.json")
    assert any(r["reason"] == "input_binding" and r.get("field") == "derived_sections"
               for r in rep["eligibility"]["refusals"])
    assert rep["strict_success"] is False


def _retarget_projection(doc, mutate):
    ev = doc["adopted_evidence"]
    old = ev["revisions"][-1]["projection_digest"]
    rev = ev["revisions"][-1]
    projection = json.loads(rev["projection_json"])
    mutate(projection)
    raw = json.dumps(projection, separators=(",", ":"))
    digest = hashlib.sha256((le.PROJECTION_PREFIX.format(version=rev["projection_version"]) + raw)
                            .encode("utf-8")).hexdigest()
    rev["projection_json"], rev["projection_digest"] = raw, digest
    for seg in ev["segments"]:
        if seg["projection_digest"] == old:
            seg["projection_digest"] = digest
            seg["first"]["projection_digest"] = digest
            seg["last"]["projection_digest"] = digest
    for rec in _records(doc):
        if rec["row"]["projection_digest"] == old:
            rec["row"]["projection_digest"] = digest
            rec["boundary"]["projection_digest"] = digest


def test_partition_settings_map_to_controls_and_unknown_active_controls_fail_closed(work):
    def edit(doc):
        _retarget_projection(doc, lambda p: p["risk"]["partition_risk"].update(
            include_paused_in_warning=True, daily_max_loss_usd=50, paper={"max_drawdown_pct": 10}, future_limit=3))

    cin, rep = _scenario(work, "clean", edit=edit)
    assert cin["historical_configuration"]["coverage"]["status"] == "verified"
    assert cin["capability_evidence"]["portfolio_controls"]["status"] == "verified"
    assert _row(rep, "portfolio_risk.include_paused_in_warning")["decision"] == "informational"
    assert _row(rep, "portfolio_risk.daily_max_loss_usd")["decision"] == "requires_evidence_verified"
    assert _row(rep, "portfolio_risk.future_limit")["reason_code"] == "control_unmapped"
    assert _row(rep, "portfolio_risk.paper")["reason_code"] == "control_unmapped"
    assert "control_unmapped" in _codes(rep)


def test_legacy_artifacts_keep_their_rules(work):
    doc = _load(os.path.join(V3_ADOPTED, "clean.json"))
    export, cin_path = _build(work, doc, "legacy")
    cin = _load(cin_path)
    assert cin["schema_version"] == le.LEGACY_INPUT_VERSION
    assert cin["capability_evidence"]["portfolio_controls"]["rule"] == le.CONTROL_REASON
    rep = _compare(work, export, cin_path, name="legacy_report.json")
    assert "capability_portfolio_controls" in _codes(rep)
    assert not _control_codes(rep)

    v4 = _load(os.path.join(V4_ADOPTED, "clean.json"))
    export, cin_path = _build(work, v4, "v5_on_v4")
    cin = _load(cin_path)
    cin["schema_version"] = le.LEGACY_INPUT_VERSION
    del cin["export"]["control_evidence_sha256"]
    with open(export, "rb") as fh:
        data = fh.read()
    sections = le.derive_sections(_load(export), cin["interval"]["start"], cin["interval"]["end"],
                                  le.manifest_bar_seconds_from_path(str(work / "market" / "manifest.json")),
                                  {k: v["value"] for k, v in cin["tolerances"].items()}, le.LEGACY_INPUT_VERSION)
    cin.update(le.json_roundtrip(sections))
    assert cin["export"] == le.export_binding(_load(export), data, le.LEGACY_INPUT_VERSION)
    _dump(cin_path, cin)
    rep = _compare(work, export, cin_path, name="v5_on_v4_report.json")
    assert rep["provenance"]["adopted_evidence"]["derived_sections_match"] is True
    assert "capability_portfolio_controls" in _codes(rep)
    assert not _control_codes(rep)

    v6 = _load(os.path.join(V4_ADOPTED, "clean.json"))
    export6, cin6 = _build(work, v6, "v6_on_v3")
    legacy_export = work / "legacy_v3_export.json"
    shutil.copyfile(os.path.join(V3_ADOPTED, "clean.json"), legacy_export)
    rep = _compare(work, legacy_export, cin6, name="v6_on_v3_report.json")
    assert any(r["reason"] == "input_binding" and r.get("field") == "schema" for r in rep["eligibility"]["refusals"])


def test_the_export_contract_reads_version_4_and_validates_control_evidence():
    doc = _load(os.path.join(V4_ADOPTED, "clean.json"))
    assert contract.check_version(doc, "v4") == 4
    lc.validate_export(doc)
    assert contract.control_evidence_sha256(doc) == contract.sha256_hex(contract.canonical(doc["control_evidence"]))
    bad = copy.deepcopy(doc)
    bad["control_evidence"]["records"][0].pop("binding")
    with pytest.raises(lc.LedgerInputError):
        lc.validate_export(bad)
    for name in ("export.json", "export_scale_in.json", "export_manual.json"):
        cap = _load(os.path.join(FIXTURE, "v4", name))
        assert cap["control_evidence"]["status"] == "unavailable"
        assert cap["control_evidence"]["reason"] == "control_table_absent"
        legacy = _load(os.path.join(FIXTURE, "v3", name))
        assert lc.booked_sections_sha256(cap) == lc.booked_sections_sha256(legacy)
