import gzip
import json
import os
import shutil
import socket
import sys
from pathlib import Path

import pandas as pd
import pytest

_BACKTEST_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _BACKTEST_DIR not in sys.path:
    sys.path.insert(0, _BACKTEST_DIR)

import ledger_compare as lc
import ledger_drift_run as ldr
import ledger_export_contract as contract
import offline_manifest as om

FIXTURE_ROOT = Path(_BACKTEST_DIR) / "testdata" / "ledger_export"
MARKET_FIXTURE = FIXTURE_ROOT / "market"
ADOPTED_DIR = FIXTURE_ROOT / "v3" / "adopted"
V3_DIR = FIXTURE_ROOT / "v3"


@pytest.fixture(autouse=True)
def _block_network_sockets(monkeypatch):
    def _deny(*args, **kwargs):
        raise AssertionError("network socket access is forbidden in ledger_drift_run")

    monkeypatch.setattr(socket.socket, "connect", _deny)
    monkeypatch.setattr(socket.socket, "connect_ex", _deny)
    monkeypatch.setattr(socket, "create_connection", _deny)


def _stage_fixture(tmp_path: Path):
    staged = tmp_path / "staged"
    staged.mkdir(parents=True, exist_ok=True)
    m = om.load_manifest(str(MARKET_FIXTURE / "manifest.json"), verify=True)
    ds = m["datasets"][0]
    meta_dst = staged / "venue_meta.json"
    candles_dst = staged / "BTC_1h_candles.csv.gz"
    funding_dst = staged / "BTC_funding.csv.gz"
    shutil.copy2(m["venue_reference"]["meta"]["abs_path"], meta_dst)
    shutil.copy2(ds["candles"]["abs_path"], candles_dst)
    shutil.copy2(ds["funding"]["abs_path"], funding_dst)
    acq = {
        "source": "frozen",
        "provenance": m["provenance"],
        "symbol": ds["symbol"],
        "half_spread_bps": ds["half_spread_bps"],
        "costs": m["costs"],
        "files": {
            "meta": {"path": "venue_meta.json", "sha256": om.sha256_file(str(meta_dst))},
            "candles": {"path": "BTC_1h_candles.csv.gz", "sha256": om.sha256_file(str(candles_dst))},
            "funding": {"path": "BTC_funding.csv.gz", "sha256": om.sha256_file(str(funding_dst))},
        },
    }
    acq_path = tmp_path / "acquisition.json"
    acq_path.write_text(json.dumps(acq, indent=2) + "\n", encoding="utf-8")
    return m, staged, acq_path


def _setup_strategy_dir(
    tmp_path: Path,
    export_src: Path,
    *,
    mode: str = "strict",
    interval: dict | None = None,
    cutoff: str = "2026-01-09T00:00:00Z",
    warmup_bars: int = 60,
    max_attempts: int = 4,
    market_source: str = "auto",
) -> Path:
    sdir = tmp_path / "strategy"
    sdir.mkdir(parents=True, exist_ok=True)
    export_dst = sdir / "export.json"
    shutil.copy2(export_src, export_dst)
    doc = json.loads(export_dst.read_text(encoding="utf-8"))
    sel = doc["selection"]
    job = {
        "schema_version": 1,
        "strategy_id": sel["process_strategy_id"],
        "partition": sel["partition"],
        "mode": mode,
        "interval": interval or {"kind": "auto"},
        "cutoff": cutoff,
        "warmup_bars": warmup_bars,
        "max_window_bars": 5000,
        "max_interval_attempts": max_attempts,
        "tolerances": None,
        "export": {"file": "export.json", "sha256": om.sha256_file(str(export_dst))},
        "market_source": market_source,
    }
    (sdir / "job.json").write_text(json.dumps(job, indent=2) + "\n", encoding="utf-8")
    return sdir


def _setup_frozen_dir(tmp_path: Path) -> Path:
    fdir = tmp_path / "frozen"
    dst = fdir / "btc_1h_fixture"
    shutil.copytree(MARKET_FIXTURE, dst)
    return fdir


def _stage_from_frozen_match(sdir: Path, frozen_match: dict) -> None:
    mdir = sdir / "market"
    staged = mdir / "staged"
    staged.mkdir(parents=True, exist_ok=True)
    src_dir = Path(frozen_match["manifest_dir"])
    files = {}
    for key in ("meta", "candles", "funding"):
        rel = frozen_match["files"][key]["path"]
        base = os.path.basename(rel)
        shutil.copy2(src_dir / rel, staged / base)
        files[key] = {"path": base, "sha256": om.sha256_file(str(staged / base))}
    acq = {
        "source": "frozen",
        "provenance": frozen_match["provenance"],
        "symbol": frozen_match["symbol"],
        "half_spread_bps": frozen_match["half_spread_bps"],
        "costs": frozen_match["costs"],
        "requests": 0,
        "weight": 0,
        "files": files,
    }
    (mdir / "acquisition.json").write_text(json.dumps(acq, indent=2) + "\n", encoding="utf-8")


def test_package_staged_fixture_roundtrip(tmp_path):
    m, staged, acq_path = _stage_fixture(tmp_path)
    out_dir = tmp_path / "packaged"
    win = m["windows"]["comparison"]
    candles_df = om.load_candles(m["datasets"][0])
    cutoff_ms = int(candles_df["timestamp"].iloc[-1]) + m["interval_ms"]
    packaged = om.package_staged(
        str(staged),
        str(acq_path),
        str(out_dir),
        coin="BTC",
        interval="1h",
        windows={"comparison": {"start": win["start"], "end": win["end"]}},
        warmup_bars=m["warmup_bars"],
        cutoff_ms=cutoff_ms,
    )
    reloaded = om.load_manifest(packaged["path"], verify=True)
    assert reloaded["venue"] == "hyperliquid"
    assert reloaded["interval"] == "1h"
    assert reloaded["datasets"][0]["coin"] == "BTC"
    assert reloaded["datasets"][0]["size_decimals"] == 5


def test_package_staged_refuses_changed_byte(tmp_path):
    m, staged, acq_path = _stage_fixture(tmp_path)
    meta_path = staged / "venue_meta.json"
    meta_path.write_bytes(meta_path.read_bytes() + b" ")
    win = m["windows"]["comparison"]
    candles_df = om.load_candles(m["datasets"][0])
    cutoff_ms = int(candles_df["timestamp"].iloc[-1]) + m["interval_ms"]
    with pytest.raises(om.ManifestError, match="sha256 mismatch"):
        om.package_staged(
            str(staged),
            str(acq_path),
            str(tmp_path / "packaged"),
            coin="BTC",
            interval="1h",
            windows={"comparison": {"start": win["start"], "end": win["end"]}},
            warmup_bars=m["warmup_bars"],
            cutoff_ms=cutoff_ms,
        )


def test_package_staged_refuses_bar_closing_after_cutoff(tmp_path):
    m, staged, acq_path = _stage_fixture(tmp_path)
    win = m["windows"]["comparison"]
    with pytest.raises(om.ManifestError, match="after cutoff"):
        om.package_staged(
            str(staged),
            str(acq_path),
            str(tmp_path / "packaged"),
            coin="BTC",
            interval="1h",
            windows={"comparison": {"start": win["start"], "end": win["end"]}},
            warmup_bars=m["warmup_bars"],
            cutoff_ms=win["end_ms"],
        )


def test_package_staged_refuses_candle_grid_gap(tmp_path):
    m, staged, acq_path = _stage_fixture(tmp_path)
    win = m["windows"]["comparison"]
    candles_path = staged / "BTC_1h_candles.csv.gz"
    with gzip.open(candles_path, "rt") as fh:
        df = pd.read_csv(fh)
    cutoff_ms = int(df["timestamp"].iloc[-1]) + m["interval_ms"]
    in_win = df[(df["timestamp"] > win["start_ms"]) & (df["timestamp"] < win["end_ms"])]
    drop_idx = in_win.index[len(in_win) // 2]
    df = df.drop(drop_idx).reset_index(drop=True)
    om._write_csv_gz(df, str(candles_path))
    acq = json.loads(acq_path.read_text(encoding="utf-8"))
    acq["files"]["candles"]["sha256"] = om.sha256_file(str(candles_path))
    acq_path.write_text(json.dumps(acq, indent=2) + "\n", encoding="utf-8")
    with pytest.raises(om.ManifestError, match="grid gap"):
        om.package_staged(
            str(staged),
            str(acq_path),
            str(tmp_path / "packaged"),
            coin="BTC",
            interval="1h",
            windows={"comparison": {"start": win["start"], "end": win["end"]}},
            warmup_bars=m["warmup_bars"],
            cutoff_ms=cutoff_ms,
        )


def test_plan_and_compare_clean_auto_strict_and_approximate(tmp_path):
    fdir = _setup_frozen_dir(tmp_path)

    # Strict mode: refuses with concrete eligibility reasons and null bps.
    # market/manifest.json starts at 2026-01-02T00:00Z, 52h before 2026-01-04T04:00Z,
    # so warmup_bars=48 is covered while warmup_bars=60 is uncovered.
    sdir_uncov = _setup_strategy_dir(tmp_path / "uncov", ADOPTED_DIR / "clean.json", mode="strict", warmup_bars=60)
    plan_uncov = ldr.run_plan(str(sdir_uncov), frozen_dir=str(fdir))["plan"]
    assert plan_uncov["frozen_match"] is None
    assert plan_uncov["frozen_status"] == "frozen_inputs_uncovered"

    sdir_strict = _setup_strategy_dir(tmp_path / "strict", ADOPTED_DIR / "clean.json", mode="strict", warmup_bars=48)
    plan_out = ldr.run_plan(str(sdir_strict), frozen_dir=str(fdir))
    plan = plan_out["plan"]
    assert plan["status"] == "ready"
    assert plan["coin"] == "BTC"
    assert plan["interval"] == "1h"
    assert len(plan["candidates"]) >= 2
    assert plan["frozen_match"] is not None
    assert plan["frozen_status"] == "matched"

    _stage_from_frozen_match(sdir_strict, plan["frozen_match"])
    cmp_out = ldr.run_compare(str(sdir_strict))
    res = cmp_out["result"]
    assert res["verdict"] == "refused"
    assert res["approximate"] is False
    assert "capability_portfolio_controls" in res["reason_codes"]
    assert res["summary"]["net_drift_bps_of_notional"] is None
    assert len(res["interval"]["attempts"]) == 1
    assert (sdir_strict / res["report"]["file"]).is_file()

    # Approximate mode: runs simulation and records non-null net_drift_bps_of_notional.
    sdir_approx = _setup_strategy_dir(tmp_path / "approx", ADOPTED_DIR / "clean.json", mode="approximate", warmup_bars=48)
    plan_a = ldr.run_plan(str(sdir_approx), frozen_dir=str(fdir))["plan"]
    assert plan_a["status"] == "ready"
    _stage_from_frozen_match(sdir_approx, plan_a["frozen_match"])
    res_a = ldr.run_compare(str(sdir_approx))["result"]
    assert res_a["approximate"] is True
    assert res_a["verdict"] in ("incomplete", "drift", "consistent", "no_trades")
    assert res_a["summary"]["comparison_outcome"] != "refused"
    assert isinstance(res_a["summary"]["net_drift_bps_of_notional"], float)
    assert res_a["summary"]["simulated_opening_notional_usd"] > 0


def test_compare_auto_moves_on_pending_warmup_entry_and_records_attempts(tmp_path, monkeypatch):
    fdir = _setup_frozen_dir(tmp_path)
    sdir = _setup_strategy_dir(tmp_path / "move", ADOPTED_DIR / "clean.json", mode="approximate", warmup_bars=48, max_attempts=3)
    plan = ldr.run_plan(str(sdir), frozen_dir=str(fdir))["plan"]
    assert len(plan["candidates"]) >= 2
    _stage_from_frozen_match(sdir, plan["frozen_match"])

    real_compare = lc.compare
    calls = {"n": 0}

    def _patched_compare(exp_path, inp_path, mode="strict"):
        calls["n"] += 1
        rep = real_compare(exp_path, inp_path, mode=mode)
        if calls["n"] == 1:
            rep = dict(rep)
            rep["outcome"] = "refused"
            rep["strict_success"] = False
            rep["eligibility"] = {
                "refusals": [{"reason": ldr.PENDING_DECISION_REASON, "detail": "pending warm-up entry"}],
                "unverified": [],
            }
            rep["drift_summary"] = {"label": "refused", "summary_complete": False, "metrics": {}}
        return rep

    monkeypatch.setattr(lc, "compare", _patched_compare)
    res = ldr.run_compare(str(sdir))["result"]
    assert calls["n"] == 2
    assert len(res["interval"]["attempts"]) == 2
    assert ldr.PENDING_DECISION_REASON in res["interval"]["attempts"][0]["refusal_codes"]
    assert res["interval"]["start"] == plan["candidates"][1]["start"]
    assert res["report"]["index"] == 2
    assert res["verdict"] != "refused"

    # Exhausting all attempts reports interval_attempts_exhausted.
    sdir_ex = _setup_strategy_dir(tmp_path / "exhaust", ADOPTED_DIR / "clean.json", mode="approximate", warmup_bars=48, max_attempts=2)
    plan_ex = ldr.run_plan(str(sdir_ex), frozen_dir=str(fdir))["plan"]
    _stage_from_frozen_match(sdir_ex, plan_ex["frozen_match"])

    def _always_pending(exp_path, inp_path, mode="strict"):
        return {
            "outcome": "refused",
            "strict_success": False,
            "eligibility": {
                "refusals": [{"reason": ldr.PENDING_DECISION_REASON, "detail": "pending entry"}],
                "unverified": [],
            },
            "drift_summary": {"label": "refused", "summary_complete": False, "metrics": {}},
        }

    monkeypatch.setattr(lc, "compare", _always_pending)
    res_ex = ldr.run_compare(str(sdir_ex))["result"]
    assert res_ex["verdict"] == "refused"
    assert "interval_attempts_exhausted" in res_ex["reason_codes"]
    assert len(res_ex["interval"]["attempts"]) == len(plan_ex["candidates"])


def test_plan_explicit_journal_gap_refuses_coverage_missing(tmp_path):
    sdir = _setup_strategy_dir(
        tmp_path,
        ADOPTED_DIR / "journal_gap.json",
        interval={"kind": "explicit", "start": "2026-01-04T06:00:00Z", "end": "2026-01-06T20:00:00Z"},
    )
    plan = ldr.run_plan(str(sdir))["plan"]
    assert plan["status"] == "refused"
    assert plan["verdict"] == "refused"
    assert plan["reason_codes"] == ["interval_coverage_missing"]
    assert plan["coverage"]["status"] != "covered"
    assert plan["candidates"] == []


def test_plan_non_flat_start_never_selects_non_flat_boundary(tmp_path):
    # non_flat_start.json has open positions at 2026-01-04T21:00Z and 2026-01-05T06:00Z.
    # Auto-selection must skip those non-flat boundaries and only keep provably flat ones.
    sdir = _setup_strategy_dir(tmp_path / "skip", ADOPTED_DIR / "non_flat_start.json", mode="strict", max_attempts=6)
    plan = ldr.run_plan(str(sdir))["plan"]
    chosen = [c["start"] for c in plan["candidates"]]
    assert "2026-01-04T21:00:00Z" not in chosen
    assert "2026-01-05T06:00:00Z" not in chosen
    assert "2026-01-05T04:00:00Z" in chosen

    # If a position stays open across the entire segment, no boundary is flat -> no_provable_flat_boundary.
    doc = json.loads((ADOPTED_DIR / "non_flat_start.json").read_text(encoding="utf-8"))
    # Keep only the initial open trade at 2026-01-04T01:00:41Z (never closed).
    doc["events"] = [doc["events"][0]]
    all_open = tmp_path / "all_open.json"
    all_open.write_text(json.dumps(doc), encoding="utf-8")
    sdir_open = _setup_strategy_dir(tmp_path / "open", all_open, mode="strict")
    plan_open = ldr.run_plan(str(sdir_open))["plan"]
    assert plan_open["status"] == "refused"
    assert plan_open["reason_codes"] == ["no_provable_flat_boundary"]


def test_plan_manual_export_refuses_without_simulation(tmp_path):
    sdir = _setup_strategy_dir(tmp_path, V3_DIR / "export_manual.json", mode="strict")
    plan = ldr.run_plan(str(sdir))["plan"]
    assert plan["status"] == "refused"
    assert plan["verdict"] == "unsupported"
    assert plan["reason_codes"] == ["unsupported_owner_manual"]
    assert plan["candidates"] == []


def test_verdict_from_report_strict_incomplete_and_no_trades():
    incomplete_report = {
        "outcome": "strict_success",
        "drift_summary": {
            "label": "summary_incomplete",
            "summary_complete": False,
            "incomplete_reasons": ["conservation_failed"],
        },
    }
    assert ldr._verdict_from_report(incomplete_report) == "incomplete"
    codes, reasons = ldr._collect_reasons(incomplete_report)
    assert "conservation_failed" in codes
    assert any(r["code"] == "conservation_failed" for r in reasons)

    no_trades_report = {
        "outcome": "strict_success",
        "drift_summary": {
            "label": "no_trades",
            "summary_complete": True,
            "incomplete_reasons": [],
        },
    }
    assert ldr._verdict_from_report(no_trades_report) == "no_trades"


MIXED_WINDOW = {"kind": "explicit", "start": "2026-01-05T00:00:00Z", "end": "2026-01-06T20:00:00Z"}


@pytest.mark.parametrize("env,scenario,mode,interval,code", [
    ("python", "engine_go", "strict", None, lc.ENGINE_MISMATCH),
    ("python", "engine_go", "approximate", None, lc.ENGINE_MISMATCH),
    ("", "engine_switch", "strict", MIXED_WINDOW, lc.ENGINE_MISMATCH),
    ("", "engine_switch", "approximate", MIXED_WINDOW, lc.ENGINE_MISMATCH),
    ("", "engine_go", "strict", None, ldr.ENGINE_UNAVAILABLE_REASON),
])
def test_compare_refuses_a_mismatch_a_mixed_window_and_a_missing_go_engine(tmp_path, monkeypatch, env, scenario, mode, interval, code):
    monkeypatch.setenv("GO_TRADER_STRATEGY_ENGINE", env)
    monkeypatch.setenv("GO_TRADER_SCHEDULER_BIN", str(tmp_path / "absent"))
    export = FIXTURE_ROOT / "v5" / "adopted" / f"{scenario}.json"
    sdir = _setup_strategy_dir(tmp_path, export, mode=mode, warmup_bars=48, interval=interval)
    plan = ldr.run_plan(str(sdir), frozen_dir=str(_setup_frozen_dir(tmp_path)))["plan"]
    _stage_from_frozen_match(sdir, plan["frozen_match"])
    res = ldr.run_compare(str(sdir))["result"]
    assert res["verdict"] == "refused" and code in res["reason_codes"]
    assert next(r["detail"] for r in res["reasons"] if r["code"] == code)


def _engine_doc(scenario: str) -> dict:
    return json.loads((FIXTURE_ROOT / "v5" / "adopted" / f"{scenario}.json").read_text(encoding="utf-8"))


def _other_run_records(owner_key: str) -> tuple[list, list]:
    ev = _engine_doc("engine_go")["engine_evidence"]
    for rec in [r for c in ev["chains"] for r in (c["first"], c["last"])] + ev["changes"]:
        rec["row"]["owner_key"] = rec["boundary"]["owner_key"] = owner_key
        rec["row"]["record_digest"] = contract.journal_row_digest(contract.ENGINE_SPAN_TABLE, rec["row"])
    return ev["chains"], ev["changes"]


def _no_history(ev: dict) -> None:
    ev.update(status="unavailable", reason="engine_table_absent", row_digests="not_applicable", owner_key=None, chains=[], changes=[])


def _another_run_first(ev: dict) -> None:
    chains, changes = _other_run_records(ev["owner_key"])
    ev.update(chains=chains + ev["chains"], changes=changes + ev["changes"])


def _only_another_run(ev: dict) -> None:
    run_id = "another-run"
    for rec in [r for c in ev["chains"] for r in (c["first"], c["last"])] + ev["changes"]:
        rec["row"]["run_id"] = rec["boundary"]["run_id"] = run_id
        rec["row"]["record_digest"] = contract.journal_row_digest(contract.ENGINE_SPAN_TABLE, rec["row"])
    ev["chains"][0]["run_id"] = run_id


@pytest.mark.parametrize("edit,stage,code,moved", [
    (_no_history, "compare", lc.ENGINE_UNPROVEN, False),
    (_only_another_run, "compare", lc.ENGINE_MISMATCH, False),
    (_another_run_first, "plan", lc.ENGINE_UNPROVEN, True),
])
def test_only_the_history_of_the_selected_run_moves_the_automatic_start(tmp_path, monkeypatch, edit, stage, code, moved):
    monkeypatch.delenv("GO_TRADER_STRATEGY_ENGINE", raising=False)
    doc = _engine_doc("engine_switch")
    edit(doc["engine_evidence"])
    export = tmp_path / "edited.json"
    export.write_text(json.dumps(doc), encoding="utf-8")
    sdir = _setup_strategy_dir(tmp_path, export, mode="approximate", warmup_bars=48)
    out = ldr.run_plan(str(sdir), frozen_dir=str(_setup_frozen_dir(tmp_path)))["plan"]
    assert (out["status"] == "refused") == (stage == "plan")
    if stage == "compare":
        assert [c["start"] for c in out["candidates"]] == ["2026-01-04T04:00:00Z"]
        _stage_from_frozen_match(sdir, out["frozen_match"])
        out = ldr.run_compare(str(sdir))["result"]
    assert out["verdict"] == "refused" and code in out["reason_codes"]
    assert [r["code"] for r in out["reasons"]].count(ldr.ENGINE_SWITCH_REASON) == int(moved)
