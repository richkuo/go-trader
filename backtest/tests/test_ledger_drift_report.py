import hashlib
import json
import math
import os
import shutil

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


INPUTS = {c["export"]: c["comparison_input"] for c in LEGACY["cases"]}
MONEY_TOL = 0.05


def _dump(path, obj):
    with open(path, "w") as fh:
        fh.write(json.dumps(obj, indent=2) + "\n")


def _sha(path):
    with open(path, "rb") as fh:
        return hashlib.sha256(fh.read()).hexdigest()


def _copy(tmp_path):
    dst = tmp_path / "fx"
    shutil.copytree(FIXTURE, dst, ignore=shutil.ignore_patterns("snapshot", "source"))
    return dst


def _rebind(fx, export):
    cin = _load(fx / INPUTS[export])
    cin["export"]["booked_sections_sha256"] = lc.booked_sections_sha256(_load(fx / export))
    cin["market"]["manifest"]["sha256"] = _sha(fx / cin["market"]["manifest"]["path"])
    _dump(fx / INPUTS[export], cin)


def _run(fx, tmp_path, export, mode="strict", name="report.json"):
    out = tmp_path / name
    rc = lc.main(["--export", str(fx / export), "--comparison-input", str(fx / INPUTS[export]),
                  "--mode", mode, "--output", str(out)])
    return rc, _load(out)


def _edit_export(fx, export, edit):
    doc = _load(fx / export)
    edit(doc)
    _dump(fx / export, doc)
    _rebind(fx, export)
    return doc


def _event(doc, key):
    return next(e for e in doc["events"] if e["event_key"] == key)


def _set(ev, field, value):
    ev[field].update(value=value, raw_value=value, status="available", reason=None)


def _assert_identity(rep):
    recon = rep["drift_summary"]["reconciliation"]
    terms = recon["terms"]
    total = (terms["matched"] + terms["unmatched"] + terms["remaining"] - terms["fee_cost_difference"]
             + terms["funding_cash_difference"])
    net = rep["strategy_totals"]["deltas"]["net"]
    assert recon["net_difference"] == net
    assert abs(total - net) <= MONEY_TOL
    assert recon["conserved"] is True
    booked, sim = recon["booked"], recon["simulated"]
    assert abs(terms["fee_cost_difference"] - (booked["fees"] - sim["fees"])) <= 1e-9
    assert abs(terms["funding_cash_difference"] - (booked["funding"] - sim["funding"])) <= 1e-9
    return recon


def test_strict_fixture_reconciles_partial_exits_and_splits_buy_and_sell_prices(tmp_path):
    rc, rep = _run(_copy(tmp_path), tmp_path, "export.json")
    assert rc == 0 and rep["schema_version"] == lc.REPORT_SCHEMA_VERSION == 3
    drift = rep["drift_summary"]
    assert drift["label"] == "consistent" and drift["summary_complete"] is True
    recon = _assert_identity(rep)
    assert recon["unclassified_components"] == []
    exits = drift["exit_agreement"]
    assert exits["excluded"] == [{"booked_position_id": "pos-s-2", "simulated_position_id": "sim-pos-0002",
                                  "reason": "booked_open_at_interval_end"}]
    assert [p["status"] for p in exits["pairs"]] == ["unavailable"]
    assert exits["counts"]["eligible"] == 1 and exits["counts"]["compared"] == 0
    assert exits["agreement_rate"] is None and exits["coverage"] == 0.0
    splits = drift["execution_price"]["components"]
    assert {s["booked_action"] for s in splits} == {"buy", "sell"}
    for s in splits:
        assert s["status"] == "available"
        sign = 1.0 if s["booked_action"] == "buy" else -1.0
        raw = s["simulated_raw_price"]
        assert s["booked_minus_effective_bps"] == pytest.approx(
            sign * (s["booked_price"] - s["simulated_effective_price"]) / raw * 1e4, abs=1e-12)
        assert s["booked_minus_raw_bps"] == pytest.approx(
            s["effective_minus_raw_bps"] + s["booked_minus_effective_bps"], abs=1e-9)
    metrics = drift["metrics"]
    assert metrics["match_rate"]["value"] == 1.0 and metrics["match_rate"]["denominator"] == 2
    assert metrics["entry_time_abs_difference_median"] == {"value": 41.0, "samples": 2, "unit": "s",
                                                           "method": "median"}
    assert metrics["net_difference_usd"] == rep["strategy_totals"]["deltas"]["net"]
    assert metrics["net_difference_per_matched_pair_usd"] == pytest.approx(metrics["net_difference_usd"] / 2)
    assert metrics["net_difference_bps_of_simulated_opening_notional"] == pytest.approx(
        metrics["net_difference_usd"] / metrics["simulated_opening_notional_usd"] * 1e4)


@pytest.mark.parametrize("reason,status", [
    ("signal", "agreed"), ("hl_sync_stop_loss", "disagreed"), ("operator_unknown_reason", "unclassified")])
def test_final_close_reasons_are_classified_against_the_simulated_close(tmp_path, reason, status):
    fx = _copy(tmp_path)
    _edit_export(fx, "export.json", lambda doc: _set(_event(doc, "primary/trades/205"), "close_reason", reason))
    rc, rep = _run(fx, tmp_path, "export.json")
    assert rc == 0 and rep["outcome"] == "strict_success"
    exits = rep["drift_summary"]["exit_agreement"]
    pair = exits["pairs"][0]
    assert pair["booked_reason"] == reason and pair["status"] == status
    assert pair["simulated_class"] == "close_evaluator"
    assert exits["counts"]["compared"] == (0 if status == "unclassified" else 1)
    assert exits["agreement_rate"] == {"agreed": 1.0, "disagreed": 0.0, "unclassified": None}[status]
    _assert_identity(rep)


def test_producer_bound_funding_is_reported_per_pair_with_an_unbound_remainder(tmp_path):
    fx = _copy(tmp_path)
    window = ("2026-01-05T00:00:00Z", "2026-01-06T20:00:00Z")
    bound = {}

    def stamp(doc):
        for ev in doc["events"]:
            ts = ev["timestamp"]
            if ev["event_kind"]["value"] != "funding" or not window[0] <= ts < window[1] or ts > "2026-01-05T06:00:00Z":
                continue
            _set(ev, "exchange_order_id", f"paper_funding:BTC:{ts}")
            _set(ev, "position_id", "pos-s-1")
            bound[ev["event_key"]] = ev["realized_pnl"]["value"]

    _edit_export(fx, "export.json", stamp)
    rc, rep = _run(fx, tmp_path, "export.json")
    assert rc == 0 and bound
    funding = rep["drift_summary"]["funding"]
    pairs = {p["booked_position_id"]: p for p in funding["pairs"]}
    assert pairs["pos-s-1"]["booked"] == pytest.approx(sum(bound.values()), abs=1e-12)
    assert sorted(pairs["pos-s-1"]["booked_rows"]) == sorted(bound)
    assert pairs["pos-s-2"]["booked"] is None and pairs["pos-s-2"]["booked_reason"]
    totals, rest = funding["strategy_totals"], funding["unbound_remainder"]
    assert rest["booked_unbound_rows"]
    paired = sum(p["booked"] for p in funding["pairs"] if p["booked"] is not None)
    assert paired + rest["booked"] == pytest.approx(totals["booked"], abs=1e-12)
    assert sum(p["simulated"] for p in funding["pairs"]) + rest["simulated"] == pytest.approx(
        totals["simulated"], abs=1e-12)
    assert totals["booked"] == pytest.approx(rep["strategy_totals"]["booked"]["funding"], abs=1e-12)
    _assert_identity(rep)


def test_paper_funding_bound_by_the_producer_proves_zero_for_a_pair_without_rows(tmp_path):
    fx = _copy(tmp_path)

    def stamp(doc):
        for ev in doc["events"]:
            if ev["event_kind"]["value"] == "funding":
                _set(ev, "exchange_order_id", f"paper_funding:BTC:{ev['timestamp']}")
                _set(ev, "position_id", "pos-s-1")

    _edit_export(fx, "export_paper.json", stamp)
    rc, rep = _run(fx, tmp_path, "export_paper.json")
    assert rc == 0
    funding = rep["drift_summary"]["funding"]
    assert funding["zero_proven_for_unbound_pairs"] is True
    pairs = {p["booked_position_id"]: p for p in funding["pairs"]}
    assert pairs["pos-s-2"]["booked"] == 0.0 and pairs["pos-s-2"]["booked_reason"] is None
    assert funding["unbound_remainder"]["booked"] == pytest.approx(0.0, abs=1e-12)


def test_a_rebate_is_a_negative_fee_counted_once_and_labels_verified_drift(tmp_path):
    fx = _copy(tmp_path)
    key = "primary/trades/205"

    def rebate(doc):
        ev = _event(doc, key)
        fee, rp = ev["exchange_fee"]["value"], ev["realized_pnl"]["value"]
        _set(ev, "exchange_fee", -0.05)
        _set(ev, "ledger_delta", rp + 0.05)
        _set(ev, "row_net_pnl", rp + 0.05)
        return fee

    _edit_export(fx, "export.json", rebate)
    rc, rep = _run(fx, tmp_path, "export.json")
    assert rc == 1 and rep["outcome"] == "mismatch"
    drift = rep["drift_summary"]
    assert drift["label"] == "drift" and drift["summary_complete"] is True
    recon = _assert_identity(rep)
    assert recon["booked"]["fees"] == pytest.approx(rep["strategy_totals"]["booked"]["fees"], abs=1e-12)
    assert recon["terms"]["fee_cost_difference"] < -0.2
    assert recon["terms"]["matched"] == pytest.approx(
        rep["strategy_totals"]["deltas"]["net"] + recon["terms"]["fee_cost_difference"]
        - recon["terms"]["funding_cash_difference"], abs=1e-9)


def test_legacy_and_unmatched_rows_stay_in_the_identity_in_approximate_mode(tmp_path):
    rc, rep = _run(_copy(tmp_path), tmp_path, "export_scale_in.json", mode="approximate")
    assert rc == 1 and rep["outcome"] == "incomplete"
    drift = rep["drift_summary"]
    assert drift["label"] == "incomplete" and drift["approximate_mode"] is True
    assert {a["feature"] for a in drift["approximations"]} >= {"comparison_mode", "allow_scale_in"}
    recon = _assert_identity(rep)
    legacy = [u for u in recon["unclassified_components"] if u["label"] == "legacy_fee_embedded"]
    assert [u["event_key"] for u in legacy] == ["primary/trades/317"]
    assert recon["booked"]["unclassified"] == pytest.approx(sum(u["amount"] for u in legacy), abs=1e-12)
    assert recon["terms"]["matched"] == 0.0 and recon["terms"]["unmatched"] != 0.0
    metrics = drift["metrics"]
    assert metrics["match_rate"]["value"] == 0.0
    assert metrics["net_difference_per_matched_pair_usd"] is None
    assert metrics["entry_time_abs_difference_median"] == {"value": None, "samples": 0, "unit": "s",
                                                           "method": "median"}


def test_a_timing_failure_shows_differences_without_a_price_split(tmp_path):
    rc, rep = _run(_copy(tmp_path), tmp_path, "export_paper_resting_touch.json")
    assert rc == 1 and rep["outcome"] == "mismatch"
    assert sorted(k for k, v in rep["strict_checks"].items() if not v) == [
        "matched_within_tolerance", "resting_tier_closes_verified"]
    drift = rep["drift_summary"]
    assert drift["label"] == "drift"
    tier = next(s for s in drift["execution_price"]["components"] if s["booked_event_key"] == "paper/trades/1016")
    assert tier["status"] == "unavailable" and tier["reason"] == "time_not_aligned"
    assert tier["time_delta_seconds"] == -10759.0 and tier["booked_minus_effective_usd"] == 0.0
    assert tier["booked_minus_raw_bps"] is None and tier["booked_minus_effective_bps"] is None
    _assert_identity(rep)


def test_zero_denominators_are_null_when_nothing_is_simulated(tmp_path):
    rc, rep = _run(_copy(tmp_path), tmp_path, "export_manual.json")
    assert rc == 1 and rep["outcome"] == "refused"
    drift = rep["drift_summary"]
    assert drift["label"] == "refused" and drift["summary_complete"] is False
    assert drift["incomplete_reasons"] == ["simulation_not_run"]
    recon = drift["reconciliation"]
    assert recon["status"] == "unavailable" and recon["terms"] is None and recon["conserved"] is None
    metrics = drift["metrics"]
    for key in ("net_difference_usd", "net_difference_per_matched_pair_usd",
                "net_difference_bps_of_simulated_opening_notional", "execution_residual_usd",
                "fee_cost_difference_usd", "funding_cash_difference_usd"):
        assert metrics[key] is None
    assert metrics["match_rate"]["value"] is None and metrics["match_rate"]["denominator"] is None
    assert drift["exit_agreement"] is None and drift["funding"] is None


def _no_trades_copy(tmp_path, cash_delta=0.0):
    fx = _copy(tmp_path)
    start, end = "2026-01-05T09:00:00Z", "2026-01-06T16:00:00Z"
    manifest = _load(fx / "market" / "manifest.json")
    manifest["windows"]["flat_gap"] = {"start": start, "end": end,
                                       "role": "a flat stretch with no booked or simulated fill"}
    _dump(fx / "market" / "manifest.json", manifest)
    doc = _load(fx / "export.json")
    cin = _load(fx / "comparison_input.json")
    cin["market"]["window"] = "flat_gap"
    cin["interval"].update(start=start, end=end)
    cash = cin["starting_state"]["cash_usd"]
    replay = math.fsum(e["ledger_delta"]["value"] for e in doc["events"] if e["timestamp"] < start)
    cash["value"] = cash["rule_inputs"]["base_value"] + replay + cash_delta
    _dump(fx / "comparison_input.json", cin)
    _rebind(fx, "export.json")
    return fx


def test_a_proven_empty_interval_is_labelled_no_trades_only_with_verified_inputs(tmp_path):
    fx = _no_trades_copy(tmp_path / "ok")
    rc, rep = _run(fx, tmp_path, "export.json", name="ok.json")
    assert rc == 0 and rep["outcome"] == "strict_success"
    drift = rep["drift_summary"]
    assert drift["label"] == "no_trades" and drift["summary_complete"] is True
    pops = drift["metrics"]["populations"]
    assert pops["booked_events_in_interval"] == 0 and pops["simulated_positions"] == 0
    assert drift["metrics"]["match_rate"]["value"] is None
    assert drift["metrics"]["net_difference_bps_of_simulated_opening_notional"] is None
    _assert_identity(rep)

    fx = _no_trades_copy(tmp_path / "cash", cash_delta=1.0)
    rc, rep = _run(fx, tmp_path, "export.json", name="cash.json")
    assert rc == 1 and rep["outcome"] == "unverified"
    assert rep["starting_state"]["cash_usd"]["status"] == "unverified"
    assert rep["drift_summary"]["label"] == "unverified"


def test_failed_booked_conservation_blocks_a_verified_drift_label(tmp_path):
    fx = _copy(tmp_path)
    key = "primary/trades/205"

    def corrupt(doc):
        ev = _event(doc, key)
        _set(ev, "ledger_delta", ev["ledger_delta"]["value"] + 1.0)

    _edit_export(fx, "export.json", corrupt)
    rc, rep = _run(fx, tmp_path, "export.json")
    assert rc == 1 and rep["outcome"] == "mismatch"
    assert rep["conservation"]["all_passed"] is False
    drift = rep["drift_summary"]
    assert drift["label"] == "summary_incomplete" and drift["summary_complete"] is False
    assert "conservation_failed" in drift["incomplete_reasons"]
    recon = _assert_identity(rep)
    residual = [u for u in recon["unclassified_components"] if u["event_key"] == key]
    assert len(residual) == 1 and residual[0]["label"] == "row_accounting_residual"
    assert residual[0]["amount"] == pytest.approx(1.0, abs=1e-9)


def test_legacy_close_fees_null_the_fee_and_execution_metrics_and_keep_the_terms(tmp_path):
    rc, rep = _run(_copy(tmp_path), tmp_path, "export_scale_in.json", mode="approximate")
    assert rc == 1 and rep["outcome"] == "incomplete"
    drift = rep["drift_summary"]
    recon = _assert_identity(rep)
    metrics = drift["metrics"]
    legacy = [u for u in recon["unclassified_components"] if u["label"] == "legacy_fee_embedded"]
    assert metrics["booked_scope_gaps"] == [{
        "label": "legacy_fee_embedded", "rows": 1, "amount_usd": sum(u["amount"] for u in legacy),
        "event_keys": ["primary/trades/317"], "metrics": ["execution_residual_usd", "fee_cost_difference_usd"],
        "rule": metrics["booked_scope_gaps"][0]["rule"]}]
    assert metrics["scope_nulled_metrics"] == {"execution_residual_usd": ["legacy_fee_embedded"],
                                               "fee_cost_difference_usd": ["legacy_fee_embedded"]}
    assert metrics["fee_cost_difference_usd"] is None and metrics["execution_residual_usd"] is None
    assert metrics["funding_cash_difference_usd"] == recon["terms"]["funding_cash_difference"]
    assert isinstance(recon["terms"]["fee_cost_difference"], float)
    assert metrics["net_difference_usd"] == rep["strategy_totals"]["deltas"]["net"]


def test_strict_fixture_without_scope_gaps_keeps_the_fee_funding_and_execution_metrics(tmp_path):
    rc, rep = _run(_copy(tmp_path), tmp_path, "export.json")
    assert rc == 0
    terms = rep["drift_summary"]["reconciliation"]["terms"]
    metrics = rep["drift_summary"]["metrics"]
    assert metrics["booked_scope_gaps"] == [] and metrics["scope_nulled_metrics"] == {}
    assert metrics["fee_cost_difference_usd"] == terms["fee_cost_difference"]
    assert metrics["funding_cash_difference_usd"] == terms["funding_cash_difference"]
    assert metrics["execution_residual_usd"] == terms["matched"] + terms["unmatched"] + terms["remaining"]


def test_an_ambiguous_funding_row_nulls_the_fee_funding_and_execution_metrics(tmp_path):
    fx = _copy(tmp_path)
    key = "primary/trades/156"

    def skew(doc):
        ev = _event(doc, key)
        _set(ev, "realized_pnl", ev["realized_pnl"]["value"] - 0.01)

    _edit_export(fx, "export.json", skew)
    rc, rep = _run(fx, tmp_path, "export.json")
    drift = rep["drift_summary"]
    recon = drift["reconciliation"]
    assert recon["terms"] is not None
    ambiguous = [u for u in recon["unclassified_components"] if u["label"] == "funding_row_amount_ambiguous"]
    assert [u["event_key"] for u in ambiguous] == [key]
    metrics = drift["metrics"]
    assert [g["label"] for g in metrics["booked_scope_gaps"]] == ["funding_row_amount_ambiguous"]
    assert metrics["booked_scope_gaps"][0]["event_keys"] == [key]
    assert metrics["scope_nulled_metrics"] == {
        "execution_residual_usd": ["funding_row_amount_ambiguous"],
        "fee_cost_difference_usd": ["funding_row_amount_ambiguous"],
        "funding_cash_difference_usd": ["funding_row_amount_ambiguous"]}
    for name in ("fee_cost_difference_usd", "funding_cash_difference_usd", "execution_residual_usd"):
        assert metrics[name] is None
    assert metrics["net_difference_usd"] == rep["strategy_totals"]["deltas"]["net"]


def test_price_medians_use_only_the_components_the_execution_split_accepts(tmp_path):
    rc, rep = _run(_copy(tmp_path), tmp_path, "export_paper_resting_touch.json")
    assert rc == 1 and rep["outcome"] == "mismatch"
    drift = rep["drift_summary"]
    splits = drift["execution_price"]["components"]
    tier = next(s for s in splits if s["booked_event_key"] == "paper/trades/1016")
    assert tier["status"] == "unavailable" and tier["reason"] == "time_not_aligned"
    metrics = drift["metrics"]
    for name, component in (("entry_price_difference_median", "entry"), ("exit_price_difference_median", "exit")):
        accepted = [s for s in splits if s["component"] == component and s["status"] == "available"]
        assert metrics[name]["samples"] == len(accepted)
        assert "status is available" in metrics[name]["sample"]
    assert metrics["exit_price_difference_median"]["samples"] < sum(1 for s in splits if s["component"] == "exit")


def test_an_ambiguous_funding_row_nulls_the_booked_funding_totals(tmp_path):
    fx = _copy(tmp_path)
    key = "primary/trades/156"

    def skew(doc):
        ev = _event(doc, key)
        _set(ev, "realized_pnl", ev["realized_pnl"]["value"] - 0.01)

    _edit_export(fx, "export.json", skew)
    rc, rep = _run(fx, tmp_path, "export.json")
    funding = rep["drift_summary"]["funding"]
    assert funding["booked_scope_gaps"] == [{"event_key": key, "label": "funding_row_amount_ambiguous"}]
    totals, rest = funding["strategy_totals"], funding["unbound_remainder"]
    assert totals["booked"] is None and totals["difference"] is None and rest["booked"] is None
    assert totals["simulated"] == pytest.approx(rep["drift_summary"]["reconciliation"]["simulated"]["funding"],
                                                abs=1e-12)
    assert key in rest["booked_unbound_rows"]


def test_a_producer_bound_ambiguous_paper_funding_row_keeps_its_pair_null_and_nulls_the_totals(tmp_path):
    fx = _copy(tmp_path)
    keys = []

    def stamp(doc):
        for ev in doc["events"]:
            if ev["event_kind"]["value"] == "funding":
                _set(ev, "exchange_order_id", f"paper_funding:BTC:{ev['timestamp']}")
                _set(ev, "position_id", "pos-s-1")
                keys.append(ev["event_key"])

    def skew(doc):
        stamp(doc)
        start, end = "2026-01-05T00:00:00Z", "2026-01-06T20:00:00Z"
        target = next(k for k in keys if start <= _event(doc, k)["timestamp"] < end)
        ev = _event(doc, target)
        _set(ev, "realized_pnl", ev["realized_pnl"]["value"] - 0.01)
        keys[:] = [target]

    _edit_export(fx, "export_paper.json", skew)
    rc, rep = _run(fx, tmp_path, "export_paper.json")
    funding = rep["drift_summary"]["funding"]
    assert funding["booked_scope_gaps"] == [{"event_key": keys[0], "label": "funding_row_amount_ambiguous"}]
    pairs = {p["booked_position_id"]: p for p in funding["pairs"]}
    assert pairs["pos-s-1"]["booked"] is None and pairs["pos-s-1"]["difference"] is None
    assert pairs["pos-s-1"]["booked_reason"] == (
        "a producer-bound funding row of this position has an unclassified amount")
    totals = funding["strategy_totals"]
    assert totals["booked"] is None and totals["difference"] is None
    assert funding["unbound_remainder"]["booked"] is None
