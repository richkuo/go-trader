import json
import os
import re
import shutil
import subprocess
import sys
import types

import numpy as np
import pandas as pd
import pytest

import auto_suggest
import gate_policy_ab as gp
import tune_evidence as te
import tune_live as tl
import tune_live_exit as tx
import tune_live_gate as tg
from registry_loader import load_registry

_REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
CANARY = "CANARY-TUNE-LIVE-GATE-SECRET-4410"
CUTOFF = "2026-03-01T00:00:00Z"
FUNDING_RATE = 0.00001
ADX_REGIME = {"enabled": True, "period": 14, "adx_threshold": 20}
COMPOSITE_REGIME = {"enabled": True, "windows": {"medium": {"classifier": "composite", "period": 20}}}


def _synthetic_candles(start="2019-01-01", end="2026-04-01", freq="1D", seed=7):
    idx = pd.date_range(start, end, freq=freq)
    n = len(idx)
    rng = np.random.default_rng(seed)
    base = 100 + 8 * np.sin(np.arange(n) / 3.0) + np.cumsum(rng.normal(0, 0.6, n)) * 0.2
    close = base + rng.normal(0, 0.4, n)
    return pd.DataFrame({
        "open": base, "high": np.maximum(base, close) * 1.015,
        "low": np.minimum(base, close) * 0.985, "close": close,
        "volume": np.full(n, 1000.0),
    }, index=idx)


def _install_synthetic_market(monkeypatch, frames=None):
    import data_fetcher
    import funding_fetcher
    frames = frames or {}
    calls = {"candles": [], "funding": []}

    def fake_candles(symbol, timeframe, exchange_id="binanceus", start_date=None, end_date=None):
        calls["candles"].append((symbol, timeframe, exchange_id, start_date, end_date))
        df = frames.get((symbol, timeframe))
        if df is None:
            df = _synthetic_candles(freq={"1d": "1D", "4h": "4h"}[timeframe])
        if start_date is not None:
            start = pd.Timestamp(start_date)
            start = start.tz_convert("UTC").tz_localize(None) if start.tz is not None else start
            df = df[df.index >= start]
        return df.copy()

    def fake_funding(coin, start_date, end_date=None, source_box=None, **kw):
        calls["funding"].append((coin, start_date, end_date))
        lo = te.to_ms(start_date)
        hi = te.to_ms(end_date)
        first = ((lo + te.HOUR_MS - 1) // te.HOUR_MS) * te.HOUR_MS
        ts = np.arange(first, hi + 1, te.HOUR_MS, dtype=np.int64)
        if source_box is not None:
            source_box["source"] = "cache"
            source_box["venue_absent_hours"] = []
        return pd.DataFrame({"timestamp": ts, "rate": np.full(len(ts), FUNDING_RATE)})

    monkeypatch.setattr(data_fetcher, "load_cached_data", fake_candles)
    monkeypatch.setattr(funding_fetcher, "load_cached_funding", fake_funding)
    return calls


def _emulated_validator(monkeypatch, capabilities=(tg.GATE_VALIDATOR_CAPABILITY,)):
    from run_backtest import load_strategy_config_data
    seen = []

    def resolve(explicit, capability=tx.VALIDATOR_CAPABILITY):
        if capability not in capabilities:
            return None, f"validator_unavailable:emulation does not report {capability}"
        return {"path": "python-emulation"}, None

    def fake(validator, raw_cfg, strategy_id, private_dir, name):
        seen.append(name)
        assert CANARY not in json.dumps(raw_cfg)
        try:
            res = load_strategy_config_data(raw_cfg, "emulated", strategy_id, inject_user_defaults=True)
        except ValueError as exc:
            return {"ok": False, "inconclusive": False, "error": str(exc)}
        sc = next(s for s in raw_cfg["strategies"] if s["id"] == strategy_id)
        plan = res.get("regime_label_windows") or {}
        stop = {k: res.get(k) for k in ("stop_loss_atr_mult", "trailing_stop_atr_mult", "stop_loss_pct",
                                        "stop_loss_margin_pct", "trailing_stop_pct")}
        gate = {"regime_enabled": bool(res.get("regime_enabled")),
                "allowed_regimes": list(sc.get("allowed_regimes") or []),
                "gate_window": (plan.get("windows") or {}).get("gate"),
                "gate_classifier": (plan.get("classifiers") or {}).get("gate"),
                "gate_vocabulary": sorted((plan.get("vocabularies") or {}).get("gate") or []),
                "gate_on_failure": res.get("regime_gate_on_failure") or "open"}
        return {"ok": True, "report": {"schema": "tuning_validate/v1", "ok": True,
                                       "close_strategy": (res.get("close_strategies") or [None])[0],
                                       "stop": stop, "gate": gate}}

    monkeypatch.setattr(tx, "resolve_validator", resolve)
    monkeypatch.setattr(tx, "go_validate", fake)
    return seen


@pytest.fixture(scope="session")
def scheduler_bin(tmp_path_factory):
    explicit = os.environ.get(tx.VALIDATOR_ENV)
    if explicit:
        return explicit
    go = shutil.which("go")
    if not go:
        pytest.skip("no Go toolchain to build the scheduler validator")
    want = None
    with open(os.path.join(_REPO, "scheduler", "go.mod")) as fh:
        for line in fh:
            if line.startswith("go "):
                want = tuple(int(x) for x in line.split()[1].split(".")[:2])
    env = dict(os.environ, GOTOOLCHAIN="local")
    got = subprocess.run([go, "env", "GOVERSION"], capture_output=True, text=True, env=env).stdout.strip()
    m = re.match(r"go(\d+)\.(\d+)", got)
    if not m or (want and tuple(int(x) for x in m.groups()) < want):
        pytest.skip(f"local Go {got!r} is older than the scheduler's go.mod")
    out = tmp_path_factory.mktemp("gobin") / "go-trader"
    proc = subprocess.run([go, "-C", os.path.join(_REPO, "scheduler"), "build", "-o", str(out), "."],
                          capture_output=True, text=True, timeout=900, env=env)
    if proc.returncode != 0:
        pytest.skip(f"scheduler build failed: {proc.stderr[-400:]}")
    return str(out)


def _hl_strategy(sid="hl-sma-btc", **over):
    sc = {
        "id": sid, "type": "perps", "platform": "hyperliquid",
        "script": "shared_scripts/check_hyperliquid.py",
        "args": ["sma_crossover", "BTC/USDT", "1d", "--mode=paper"],
        "capital": 1000, "leverage": 2, "max_drawdown_pct": 40, "interval_seconds": 3600,
        "open_strategy": {"name": "sma_crossover", "params": {"fast_period": 3, "slow_period": 8}},
        "close_strategy": {"name": "tiered_tp_atr", "params": {"use_defaults": True}},
        "stop_loss_atr_mult": 2.0,
        "allowed_regimes": ["trending_up", "ranging"],
    }
    sc.update(over)
    return {k: v for k, v in sc.items() if v is not None}


def _config(strategies, regime=None, **root):
    cfg = {"config_version": 17,
           "discord": {"enabled": False, "token": CANARY, "channels": {}},
           "strategies": strategies}
    if regime is not None:
        cfg["regime"] = regime
    cfg.update(root)
    return cfg


def _write(path, payload):
    path.write_text(json.dumps(payload, indent=2))
    return str(path)


def _run_main(tmp_path, cfg, *extra, strategy="hl-sma-btc", overrides=None, name="run"):
    case = tmp_path / name
    case.mkdir()
    cfg_path = _write(case / "config.json", cfg)
    argv = ["--config", cfg_path, "--strategy", strategy, "--out-dir", str(case / "out"),
            "--json", str(case / "artifact.json"), "--cutoff", CUTOFF, "--jobs", "2"]
    if overrides is not None:
        argv += ["--overrides", _write(case / "overrides.json", overrides)]
    else:
        argv += ["--dimension", "gate"]
    argv += list(extra)
    before = open(cfg_path, "rb").read()
    rc = tl.main(argv)
    art = json.loads((case / "artifact.json").read_text())
    assert open(cfg_path, "rb").read() == before, "the input config must stay byte-identical"
    leftovers = [p for p in os.listdir(case / "out") if p.startswith(".tune_live_private")]
    assert leftovers == [], f"private run files left behind: {leftovers}"
    return rc, art, case


def _assert_no_canary(root):
    for dirpath, _, files in os.walk(root):
        for f in files:
            if f.endswith(".gz"):
                continue
            with open(os.path.join(dirpath, f), "rb") as fh:
                assert CANARY.encode() not in fh.read(), f"credential canary leaked into {f}"


def _args(dimension="gate", **over):
    base = dict(param=None, datasets=None, windows=["is", "oos"], step_frac=0.25,
                neighborhood_steps=0, splits=5, capital=1000.0, optimize_metric="sharpe_ratio",
                alpha=0.05, max_candidates=64, jobs=1, dry_run=True, verbose=False,
                dimension=dimension, funding="charge", cutoff=CUTOFF, scheduler_bin=None)
    base.update(over)
    return types.SimpleNamespace(**base)


def _by_labels(candidates):
    return {tuple(c["allowed_regimes"]): c for c in candidates}


COMPOSITE_INCUMBENT = ["trending_up_clean", "ranging_directional", "ranging_directional_up"]


def _assert_composite_fixture(s):
    assert s["status"] == "dry_run", (s.get("error"), s.get("reason"))
    inc = s["incumbent"]
    assert inc["allowed_regimes"] == COMPOSITE_INCUMBENT
    assert inc["canonical"] == ["ranging_directional", "trending_up_clean"]
    assert inc["effective"] == ["ranging_directional", "ranging_directional_down", "ranging_directional_up",
                                "trending_up_clean"]
    rows = _by_labels(s["candidates"])
    parent_off = rows[("trending_up_clean",)]
    assert parent_off["status"] == "valid" and parent_off["toggle"] == {"remove": "ranging_directional"}
    assert parent_off["removed"] == ["ranging_directional", "ranging_directional_down", "ranging_directional_up"]
    assert rows[("ranging_directional",)]["removed"] == ["trending_up_clean"]
    child_adds = [c for c in s["candidates"] if c.get("toggle") in (
        {"add": "ranging_directional_down"}, {"add": "ranging_directional_up"})]
    assert len(child_adds) == 2 and all(c["status"] == "incumbent_equivalent" for c in child_adds)
    quiet = rows[("ranging_directional", "ranging_quiet", "trending_up_clean")]
    assert quiet["added"] == ["ranging_quiet"] and quiet["removed"] == []
    valid = [c for c in s["candidates"] if c["status"] == "valid"]
    assert len(valid) == 7 and all(c["promotion_eligible"] for c in valid)
    assert all(c["allowed_regimes"] == sorted(c["allowed_regimes"]) for c in s["candidates"])
    assert s["family"] == {"distinct_valid_alternatives": 7, "windows": 2, "datasets": 1, "size": 14}


def test_gate_candidates_frozen_fixture_real_go(tmp_path, scheduler_bin):
    cfg = _config([_hl_strategy(allowed_regimes=COMPOSITE_INCUMBENT)], COMPOSITE_REGIME)
    rc, art, case = _run_main(tmp_path, cfg, "--dry-run", "--scheduler-bin", scheduler_bin)
    assert rc == 0 and art["schema_version"] == 4
    s = art["strategies"][0]
    assert s["dimension"] == "gate"
    _assert_composite_fixture(s)
    spec = json.loads((case / "out" / "suggest.hl-sma-btc.json").read_text())
    assert spec["harnesses"] == ["gate_ab"] and spec["correction"]["family_size"] == 14
    block = spec["gate_ab"]
    assert block["incumbent_allowed_regimes"] == COMPOSITE_INCUMBENT
    assert block["inference"] == gp.inference_settings(14, 0.05)
    assert len(block["candidates"]) == 7
    _assert_no_canary(case / "out")


def test_gate_candidates_frozen_fixture_and_grid_rules(tmp_path, monkeypatch, subtests):
    _emulated_validator(monkeypatch)
    cfg = _config([_hl_strategy(allowed_regimes=COMPOSITE_INCUMBENT)], COMPOSITE_REGIME)
    rc, art, _ = _run_main(tmp_path, cfg, "--dry-run")
    _assert_composite_fixture(art["strategies"][0])

    with subtests.test(case="last_label_removal_refused"):
        cfg = _config([_hl_strategy(allowed_regimes=["ranging"])], ADX_REGIME)
        rc, art, _ = _run_main(tmp_path, cfg, "--dry-run", name="last_label")
        s = art["strategies"][0]
        rows = {json.dumps(c.get("toggle")): c for c in s["candidates"]}
        removal = rows[json.dumps({"remove": "ranging"})]
        assert removal["status"] == "invalid" and removal["reasons"] == ["empty_allowed_set"]
        assert removal["allowed_regimes"] == []
        assert s["family"]["distinct_valid_alternatives"] == 2

    with subtests.test(case="explicit_grid_neighbor_rule"):
        grid = [
            ["trending_up_clean", "ranging_directional", "ranging_quiet", "ranging_directional_down"],
            ["ranging_quiet", "ranging_directional", "trending_up_clean"],
            ["ranging_quiet", "ranging_volatile", "ranging_directional", "trending_up_clean"],
            ["ranging_directional_up", "ranging_directional_down", "ranging_directional", "trending_up_clean"],
            ["trending_up_clean"],
            ["ranging_directional_up", "ranging_directional_down", "trending_up_clean"],
        ]
        cfg = _config([_hl_strategy(allowed_regimes=COMPOSITE_INCUMBENT)], COMPOSITE_REGIME)
        rc, art, case = _run_main(tmp_path, cfg, "--dry-run", name="grid",
                                  overrides={"hl-sma-btc": {"dimension": "gate", "gate_grid": grid}})
        s = art["strategies"][0]
        assert s["grid"] == "gate_grid"
        status = [c["status"] for c in s["candidates"]]
        assert status == ["valid", "duplicate", "invalid", "incumbent_equivalent", "valid", "invalid"]
        assert s["candidates"][0]["allowed_regimes"] == ["ranging_directional", "ranging_quiet", "trending_up_clean"]
        assert s["candidates"][2]["reasons"] == ["not_one_toggle_neighbor"]
        assert s["candidates"][5]["reasons"] == ["not_one_toggle_neighbor"]
        assert s["family"]["size"] == 2 * 2

    path = _write(tmp_path / "cfg_rules.json", _config([_hl_strategy()], ADX_REGIME))
    bad = [
        ("empty_grid", {"dimension": "gate", "gate_grid": []}, "gate_grid must be a non-empty list"),
        ("empty_set", {"dimension": "gate", "gate_grid": [[]]}, "gate_grid must be a non-empty list"),
        ("non_string", {"dimension": "gate", "gate_grid": [[1]]}, "gate_grid must be a non-empty list"),
        ("unknown_label", {"dimension": "gate", "gate_grid": [["sideways"]]}, "not in the gate vocabulary"),
        ("repeated_label", {"dimension": "gate", "gate_grid": [["ranging", "ranging"]]}, "repeats a label"),
        ("grid_without_dimension", {"gate_grid": [["ranging"]]}, "gate_grid needs dimension gate"),
        ("grid_on_exit", {"dimension": "exit", "gate_grid": [["ranging"]]}, "gate_grid needs dimension gate"),
        ("mixed_exit_grid", {"dimension": "gate", "exit_grid": [{}]}, "exit_grid needs dimension exit"),
        ("mixed_params", {"dimension": "gate", "params": {"fast_period": [3]}}, "entry search fields"),
        ("standalone_gate_key", {"gate": {"allowed_regimes": ["ranging"]}}, "standalone 'gate' override key"),
        ("cli_file_conflict", {"dimension": "exit"}, "conflicts"),
    ]
    for case_id, entry, needle in bad:
        with subtests.test(case=case_id):
            args = _args("gate" if case_id == "cli_file_conflict" else None)
            res = tl.tune_strategy(path, "hl-sma-btc", "BTC/USDT", "1d", "futures", load_registry("futures"),
                                   args, {"hl-sma-btc": entry}, str(tmp_path / "out_rules"))
            assert res["status"] == "override_error" and needle in res["error"], res
    with subtests.test(case="cli_param_mixed"):
        res = tl.tune_strategy(path, "hl-sma-btc", "BTC/USDT", "1d", "futures", load_registry("futures"),
                               _args("gate", param=["fast_period=3,4"]), {}, str(tmp_path / "out_rules"))
        assert res["status"] == "override_error" and "entry search fields" in res["error"]


def test_gate_admission_matches_between_support_and_runner(tmp_path, monkeypatch, subtests):
    def boom(*a, **k):
        raise AssertionError("a harness ran before admission refused")

    monkeypatch.setattr(tl, "run_gate_stage2", boom)
    monkeypatch.setattr(tl, "run_stage2", boom)
    monkeypatch.setattr(te, "pin_dataset", boom)
    _emulated_validator(monkeypatch)
    cases = [
        ("regime_off", _hl_strategy(), {"enabled": False, "period": 14}, "unsupported_gate_off"),
        ("no_regime_block", _hl_strategy(), None, "unsupported_gate_off"),
        ("empty_allowed", _hl_strategy(allowed_regimes=[]), ADX_REGIME, "unsupported_gate_off"),
        ("absent_allowed", _hl_strategy(allowed_regimes=None), ADX_REGIME, "unsupported_gate_off"),
        ("invert", _hl_strategy(invert_signal=True), ADX_REGIME, "unsupported_invert_signal"),
        ("closed_bar", _hl_strategy(closed_bar_decisions=True), ADX_REGIME, "unsupported_closed_bar_decisions"),
        ("regime_tf", _hl_strategy(), dict(ADX_REGIME, timeframe="4h"),
         "unsupported_regime_timeframe_mismatch:4h!=1d"),
        ("venue", _hl_strategy(platform="okx"), ADX_REGIME, "unsupported_exit_venue:okx/perps"),
        ("pct_stop", _hl_strategy(stop_loss_atr_mult=None, stop_loss_pct=5.0), ADX_REGIME,
         "unsupported_stop:stop_loss_pct"),
        ("htf", _hl_strategy(htf_filter=True), ADX_REGIME, "unsupported_htf_filter"),
    ]
    for case_id, sc, regime, reason in cases:
        with subtests.test(case=case_id):
            d = tmp_path / case_id
            d.mkdir()
            path = _write(d / "config.json", _config([sc], regime))
            got = tl.research_support(path, sc["id"], "gate")
            assert got["supported"] is False and got["reason"] == reason, got
            res = tl.tune_strategy(path, sc["id"], "BTC/USDT", "1d", "futures", load_registry("futures"),
                                   _args("gate", dry_run=False), {}, str(d / "out"))
            assert res["status"] == "unsupported" and res["reason"] == reason, res
    with subtests.test(case="dataset_timeframe"):
        d = tmp_path / "ds_tf"
        d.mkdir()
        path = _write(d / "config.json", _config([_hl_strategy()], ADX_REGIME))
        res = tl.tune_strategy(path, "hl-sma-btc", "BTC/USDT", "1d", "futures", load_registry("futures"),
                               _args("gate", dry_run=False, datasets=["BTC/USDT:4h"]), {}, str(d / "out"))
        assert res["status"] == "unsupported" and res["reason"] == "unsupported_dataset_timeframe:BTC/USDT:4h"
    with subtests.test(case="trade_feedback_default_response"):
        d = tmp_path / "default"
        d.mkdir()
        path = _write(d / "config.json", _config([_hl_strategy()]))
        default = tl.research_support(path, "hl-sma-btc")
        assert default == {"supported": True, "status": "supported", "reason": "",
                           "open_strategy": "sma_crossover", "dimension": "open"}
        proc = subprocess.run([sys.executable, os.path.join(_REPO, "shared_scripts", "strategy_tuner_schema.py"),
                               "--type", "perps", "--strategy", "sma_crossover", "--research-support",
                               "--config", path, "--strategy-id", "hl-sma-btc"],
                              capture_output=True, text=True, cwd=_REPO, timeout=300)
        research = json.loads(proc.stdout)["research"]
        assert research["supported"] is True and research["dimension"] == "open"
        assert set(research["dimensions"]) == {"open", "exit", "gate"}
        assert research["dimensions"]["gate"]["reason"] == "unsupported_gate_off"


def test_gate_validator_needs_the_gate_capability(tmp_path, monkeypatch):
    _emulated_validator(monkeypatch, capabilities=(tx.VALIDATOR_CAPABILITY,))
    rc, art, _ = _run_main(tmp_path, _config([_hl_strategy()], ADX_REGIME), "--dry-run")
    s = art["strategies"][0]
    assert s["status"] == "preflight_failed" and tg.GATE_VALIDATOR_CAPABILITY in s["error"]
    assert rc == 1


def _cells(payload):
    return {w: {c["dataset"]: c for c in block["cells"]} for w, block in payload.items()}


def test_real_gate_worker_run_scores_full_policies_on_pinned_inputs(tmp_path, monkeypatch):
    calls = _install_synthetic_market(monkeypatch)
    seen = _emulated_validator(monkeypatch)
    monkeypatch.setenv("GO_TRADER_OHLCV_CACHE_DB", str(tmp_path / "no-such-dir" / "cache.db"))
    real_stage2 = tl.run_gate_stage2
    captured = {}

    def stage2_after_pinning(spec_path, out_json, private_dir, jobs):
        import data_fetcher
        import funding_fetcher
        captured["spec"] = json.loads(open(spec_path).read())
        monkeypatch.setattr(data_fetcher, "load_cached_data",
                            lambda *a, **k: (_ for _ in ()).throw(AssertionError("cache read after pinning")))
        monkeypatch.setattr(funding_fetcher, "load_cached_funding",
                            lambda *a, **k: (_ for _ in ()).throw(AssertionError("funding read after pinning")))
        return real_stage2(spec_path, out_json, private_dir, jobs)

    monkeypatch.setattr(tl, "run_gate_stage2", stage2_after_pinning)
    sc = _hl_strategy(paused=True)
    rc, art, case = _run_main(tmp_path, _config([sc], ADX_REGIME), "--capital", "1500")
    s = art["strategies"][0]
    assert s["status"] == "ranked", s.get("error")
    assert s["stage1"] == {"ran": False, "skipped_reason": "gate_paired_full_policy"}
    assert s["family"] == {"distinct_valid_alternatives": 3, "windows": 2, "datasets": 1, "size": 6}
    assert s["correction"]["m"] == 6
    assert "incumbent" in seen and len(seen) == 4
    spec = captured["spec"]
    assert spec["gate_ab"]["inference"]["family_size"] == 6
    assert spec["gate_ab"]["inference"]["resamples"] >= 20 * 6 / 0.05 - 1

    windows = s["evidence"]["windows"]
    assert windows["is"]["end"] == windows["oos"]["start"] == "2026-01-01T00:00:00Z"
    assert windows["oos"]["end"] == CUTOFF
    warm = s["evidence"]["warmup_bars"]
    first_span = pd.Timestamp("2025-06-10") - pd.Timedelta(days=warm + 1)
    assert s["evidence"]["since"]["BTC/USDT 1d"] == first_span.strftime("%Y-%m-%dT%H:%M:%SZ")
    assert all(c[3] is not None and pd.Timestamp(c[3]).tz_localize(None) >= first_span for c in calls["candles"])

    rows = [r for r in s["ranked"] if r["key"] != "baseline"]
    assert len(rows) == 3
    for row in rows:
        ev = row["evidence"]["gate_ab"]
        assert ev["status"] == "ok"
        ident = ev["identity"]
        assert ident["capital"] == 1500.0 and ident["incumbent_allowed_regimes"] == ["trending_up", "ranging"]
        assert ident["candidate_allowed_regimes"] == row["allowed_regimes"]
        cells = _cells(ev["data"])
        assert set(cells) == {"is", "oos"}
        for w, by_ds in cells.items():
            assert list(by_ds) == ["BTC/USDT 1d"]
            cell = by_ds["BTC/USDT 1d"]
            assert cell["status"] == "ok", cell
            assert 0 < cell["p"] <= 1 and cell["n"] == cell["evidence"]["scored_bars"]
            rec = cell["reconciliation"]
            assert rec["ok"] and rec["gap"] <= 1e-9
            assert rec["sum_increments"] == pytest.approx(rec["settled_return_difference"], abs=1e-12)
            assert cell["evidence"]["funding"]["complete"] is True
            assert cell["evidence"]["funding"]["terminal_accrual"] == pytest.approx(24 * FUNDING_RATE)
            assert cell["evidence"]["gate_readiness"]["complete"] is True
            assert cell["diagnostic"]["primary"] is False
            assert cell["zero_change_bars"] >= 0
        is_cell, oos_cell = cells["is"]["BTC/USDT 1d"], cells["oos"]["BTC/USDT 1d"]
        assert is_cell["evidence"]["scored_last"] < oos_cell["evidence"]["scored_first"]
        pooled = {w: ev["data"][w]["pooled_effect"] for w in ("is", "oos")}
        assert pooled["is"] == pytest.approx(is_cell["effect"]) and pooled["oos"] == pytest.approx(oos_cell["effect"])
        assert row["completeness"]["complete"], row["completeness"]
        if row["verdict"] == "survivor":
            assert row["patch"]["gate"] == {"allowed_regimes": sorted(row["allowed_regimes"])}
        else:
            assert "patch" not in row
    stage2 = json.loads((case / "out" / "stage2.hl-sma-btc.json").read_text())
    tests = stage2["family_tests"]
    assert len(tests) == 6 and {t["harness"] for t in tests} == {"gate_ab"}
    assert all("--only" in r["reproduce"][0] for r in stage2["ranked"])

    base = s["evidence_baseline"]
    assert base["schema"] == tg.GATE_BASELINE_SCHEMA
    assert base["strategy"]["allowed_regimes"] == {"present": True, "value": ["trending_up", "ranging"]}
    assert base["strategy"]["regime_gate_on_failure"] == {"present": False, "value": None}
    assert base["root"]["regime"] == {"present": True, "value": ADX_REGIME}
    assert "paused" not in base["strategy"] and CANARY not in json.dumps(base)
    assert set(s["promotion_baseline"]) >= {"open_strategy", "open_strategy_present"}
    out = case / "out"
    assert sorted(p for p in os.listdir(out) if not p.startswith("evidence.")) == [
        "stage2.hl-sma-btc.json", "suggest.hl-sma-btc.json", "tune_live.progress.json"]
    evidence_dirs = [p for p in os.listdir(out) if p.startswith("evidence.")]
    assert len(evidence_dirs) == 1
    loaded = te.load_pinned(os.path.join(out, evidence_dirs[0], "pinned.json"), s["evidence"]["pinned_digest"])
    assert loaded["selection"] is None
    public = json.loads((out / "suggest.hl-sma-btc.json").read_text())
    assert public["gate_ab"]["baseline_input"]["published"] is False
    assert os.path.isfile(os.path.join(out, public["gate_ab"]["pinned_inputs"]))
    _assert_no_canary(out)


def test_real_gate_worker_run_on_span_and_composite_gate_windows(tmp_path, monkeypatch, subtests):
    _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)
    variants = [
        ("span", _hl_strategy(direction="short"), {"enabled": True, "windows": {"slow": "7d"}}, 3),
        ("composite", _hl_strategy(allowed_regimes=COMPOSITE_INCUMBENT), COMPOSITE_REGIME, 7),
    ]
    for case_id, sc, regime, n_valid in variants:
        with subtests.test(case=case_id):
            rc, art, case = _run_main(tmp_path, _config([sc], regime), name=case_id)
            s = art["strategies"][0]
            assert s["status"] == "ranked", s.get("error")
            assert s["family"]["distinct_valid_alternatives"] == n_valid
            rows = [r for r in s["ranked"] if r["key"] != "baseline"]
            assert len(rows) == n_valid
            for row in rows:
                assert row["completeness"]["complete"], row["completeness"]
                for w in ("is", "oos"):
                    (cell,) = row["evidence"]["gate_ab"]["data"][w]["cells"]
                    assert cell["status"] == "ok" and cell["reconciliation"]["ok"]
            _assert_no_canary(case / "out")


def _canned_payload(tail, cells_for):
    args = gp.build_parser().parse_args(tail)
    pinned = te.load_pinned(args.pinned_inputs, args.pinned_digest)
    windows = args.windows.split(",")
    datasets = [te_key(d) for d in args.datasets.split(",")]
    inference = json.loads(args.inference)
    identity = {
        "run_id": args.run_id, "strategy_id": args.strategy, "baseline_digest": args.baseline_digest,
        "baseline_defaults": "user", "pinned_digest": args.pinned_digest,
        "execution_context_digest": args.execution_context_digest, "capital": float(args.capital),
        "windows": {w: [pinned["windows"][w]["start"], pinned["windows"][w]["end"]] for w in windows},
        "datasets": datasets, "funding_mode": "charge", "fee_platform": "hyperliquid",
        "incumbent_allowed_regimes": json.loads(args.incumbent_allowed_regimes),
        "candidate_allowed_regimes": json.loads(args.candidate_allowed_regimes),
        "candidate_key": args.candidate_key, "inference_digest": gp.inference_digest(inference),
    }
    results = {w: {"cells": [c for c in (cells_for(json.loads(args.candidate_allowed_regimes), w, ds)
                                         for ds in datasets) if c is not None]} for w in windows}
    return {"schema": gp.RESULT_SCHEMA, "identity": identity, "inference": inference,
            "funding_mode": "charge", "results": results}


def te_key(cli):
    from eval_windows import dataset_key, parse_dataset_arg
    return dataset_key(*parse_dataset_arg(cli))


def _cell(ds, effect, p, diag_effect=0.0, status="ok", funding_incomplete=False):
    return {"dataset": ds, "status": status, "n": 120, "p": p, "effect": effect, "mean": effect / 120,
            "funding_incomplete": funding_incomplete, "funding_mode": "charge",
            "reconciliation": {"ok": True, "gap": 0.0},
            "evidence": {"source": "pinned", "funding": {"complete": True}, "gate_readiness": {"complete": True}},
            "diagnostic": {"primary": False, "entry_level_effect": diag_effect}}


def test_verdicts_follow_the_full_policy_series_and_keep_the_family(tmp_path, monkeypatch):
    _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)
    launched = []

    def cells_for(labels, window, ds):
        if labels == ["trending_up"]:
            return _cell(ds, 0.08, 0.0002)
        if labels == ["ranging"]:
            return _cell(ds, -0.03, 0.01, diag_effect=0.05)
        if window == "oos":
            return None
        return _cell(ds, 0.2, 0.0001)

    def fake_harness(harness, tail, out_json, timeout=None):
        assert harness == "gate_ab" and timeout == auto_suggest.GATE_WORKER_TIMEOUT_S
        assert not os.path.exists(out_json)
        assert out_json not in launched
        launched.append(out_json)
        return {"harness": harness, "argv_tail": tail, "status": "ok", "payload": _canned_payload(tail, cells_for)}

    monkeypatch.setattr(auto_suggest, "_run_harness", fake_harness)
    rc, art, case = _run_main(tmp_path, _config([_hl_strategy()], ADX_REGIME))
    s = art["strategies"][0]
    assert s["status"] == "ranked", s.get("error")
    assert len(launched) == 3
    rows = {tuple(r["allowed_regimes"]): r for r in s["ranked"] if r["key"] != "baseline"}
    helpful = rows[("trending_up",)]
    assert helpful["verdict"] == "survivor" and helpful["removed"] == ["ranging"]
    assert helpful["patch"] == {
        "strategy_id": "hl-sma-btc", "gate": {"allowed_regimes": ["trending_up"]},
        "field_changes": {"allowed_regimes": {"from": ["trending_up", "ranging"], "to": ["trending_up"]}},
        "effective_change": {"added": [], "removed": ["ranging"]}}
    diag_only = rows[("ranging",)]
    assert diag_only["verdict"] == "incumbent_stands" and "patch" not in diag_only
    missing = rows[("ranging", "trending_down", "trending_up")]
    assert missing["verdict"] == "inconclusive" and "patch" not in missing
    assert "missing_cell:oos:BTC/USDT 1d" in missing["completeness"]["reasons"]
    corr = s["correction"]
    assert corr["m"] == 6 and corr["tests_run"] == 5
    assert [r["key"] for r in s["survivors"]] == [helpful["key"]]
    assert "SURVIVOR" in tl.format_summary(art)


def test_incomplete_or_failed_gate_evidence_is_inconclusive(tmp_path, monkeypatch, subtests):
    _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)
    variants = {
        "funding_incomplete": lambda ds: _cell(ds, 0.2, 0.0001, funding_incomplete=True),
        "mixed_funding": lambda ds: _cell(ds, 0.2, 0.0001, status="funding_mixed", funding_incomplete=True),
        "missing_gate_readiness": lambda ds: _cell(ds, 0.2, None, status="missing_gate_readiness"),
        "missing_price_evidence": lambda ds: {"dataset": ds, "status": "missing_price_evidence", "n": None,
                                              "p": None, "effect": None},
        "insufficient_samples": lambda ds: _cell(ds, 0.2, None, status="insufficient_samples"),
        "duplicate_cell": "duplicate",
        "stale_identity": "stale",
        "worker_failed": "failed",
    }
    for name, make in variants.items():
        with subtests.test(case=name):
            def fake_harness(harness, tail, out_json, timeout=None, make=make):
                if make == "failed":
                    return {"harness": harness, "argv_tail": tail, "status": "failed"}

                def cells_for(labels, window, ds):
                    if callable(make):
                        return make(ds)
                    return _cell(ds, 0.2, 0.0001)

                payload = _canned_payload(tail, cells_for)
                if make == "duplicate":
                    payload["results"]["is"]["cells"].append(dict(payload["results"]["is"]["cells"][0]))
                if make == "stale":
                    payload["identity"]["run_id"] = "an-older-run"
                return {"harness": harness, "argv_tail": tail, "status": "ok", "payload": payload}

            monkeypatch.setattr(auto_suggest, "_run_harness", fake_harness)
            rc, art, _ = _run_main(tmp_path, _config([_hl_strategy()], ADX_REGIME), name=name)
            s = art["strategies"][0]
            assert s["status"] == "ranked", s.get("error")
            rows = [r for r in s["ranked"] if r["key"] != "baseline"]
            assert rows and all(r["verdict"] == "inconclusive" and "patch" not in r for r in rows), \
                [(r["verdict"], r.get("completeness")) for r in rows]
            assert s["survivors"] == []


def test_timed_out_gate_workers_are_reaped_and_inconclusive(tmp_path, monkeypatch):
    _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)
    monkeypatch.setattr(auto_suggest, "GATE_WORKER_TIMEOUT_S", 0.05)
    rc, art, case = _run_main(tmp_path, _config([_hl_strategy()], ADX_REGIME))
    s = art["strategies"][0]
    assert s["status"] == "ranked" and s["stage2_exit_code"] == 1
    rows = [r for r in s["ranked"] if r["key"] != "baseline"]
    assert len(rows) == 3
    for row in rows:
        assert row["verdict"] == "inconclusive" and "patch" not in row
        assert row["evidence"]["gate_ab"]["status"] == "failed"
        assert row["evidence"]["gate_ab"]["failure"] == "timeout"
        assert row["completeness"]["reasons"] == ["worker_status:failed"]
    assert s["correction"]["m"] == 6 and s["correction"]["tests_run"] == 0


def test_gate_run_destination_checks_run_before_the_first_write(tmp_path, monkeypatch):
    _emulated_validator(monkeypatch)
    cfg_path = _write(tmp_path / "config.json", _config([_hl_strategy()], ADX_REGIME))
    out_dir = tmp_path / "out"
    link = tmp_path / "alias.json"
    os.symlink(cfg_path, link)
    for target in (cfg_path, str(link)):
        with pytest.raises(SystemExit, match="aliases the input config"):
            tl.main(["--config", cfg_path, "--strategy", "hl-sma-btc", "--dimension", "gate",
                     "--out-dir", str(out_dir), "--json", target, "--dry-run"])
        assert not out_dir.exists()


def test_gate_label_from_the_signal_bar_opens_and_partial_closes_attach_once():
    from atr import ensure_atr_indicator
    from backtester import Backtester
    n, N = 90, 60
    idx = pd.date_range("2024-01-01", periods=n, freq="1D")
    price = np.concatenate([np.full(N + 1, 100.0), 100.0 + np.arange(1, n - N) * 2.0])
    df = pd.DataFrame({"open": price, "high": price * 1.01, "low": price * 0.99, "close": price,
                       "volume": 1000.0}, index=idx)
    df = ensure_atr_indicator(df)
    df["signal"] = 0
    df.loc[idx[N], "signal"] = 1
    gate = ["ranging"] * n
    gate[N - 1], gate[N], gate[N + 1] = "trending_down", "trending_up", "ranging"
    atr_labels = ["ranging"] * n
    atr_labels[N] = "trending_down"
    for name, labels in (("regime_w_gate", gate), ("regime_w_atr", atr_labels)):
        df[name] = labels
        df[name + "_ready"] = True
        df[name + "_bars"] = 50
        df[name + "_need"] = 29
    cols = {"gate": "regime_w_gate", "directional": "regime_w_gate", "atr": "regime_w_atr",
            "directional_named": False, "atr_named": True, "payload_row": "decision_bar", "gate_row": "decision_bar"}
    tiers = [{"atr_multiple": 0.5, "close_fraction": 0.5}, {"atr_multiple": 3.0, "close_fraction": 1.0}]

    def run(allowed):
        bt = Backtester(initial_capital=1000, platform="binanceus", regime_enabled=True, allowed_regimes=allowed,
                        regime_label_columns=cols,
                        close_strategies=[{"name": "tiered_tp_atr", "params": {"tp_tiers": tiers}}])
        return bt.run(df.copy(), strategy_name="fixture", symbol="BTC/USDT", timeframe="1d", save=False,
                      research_trace=True)

    opened = run(["trending_up"])
    trace = opened["research_trace"]
    decisions = trace["decisions"]
    assert len(decisions) == 1
    d = decisions[0]
    assert d["bar"] == str(idx[N + 1]) and d["decision_bar"] == str(idx[N])
    assert d["gate_label"] == "trending_up" and d["gate_ready"] is True and d["executed"] is True
    entries = trace["entries"]
    assert len(entries) == 1 and entries[0]["decision"] == d
    legs = entries[0]["legs"]
    assert len(legs) >= 2 and sorted(legs) == list(range(len(opened["trades"])))
    net = sum(t["pnl"] - t["entry_fee"] - t["exit_fee"] + t.get("funding_pnl", 0.0) for t in opened["trades"])
    assert entries[0]["net_usd"] == pytest.approx(net, abs=0.05)
    assert trace["equity"][-1] == pytest.approx(opened["final_capital"], abs=0.006)
    incr = gp.equity_increments(trace, 1000.0)
    assert incr.sum() == pytest.approx((trace["final_equity"] - 1000.0) / 1000.0, abs=1e-12)
    assert len(trace["equity"]) == n and trace["gate_labels"][N + 1] == "trending_up"
    for allowed in (["trending_down"], ["ranging"]):
        blocked = run(allowed)["research_trace"]
        assert blocked["entries"] == []
        assert [(x["gate_label"], x["executed"], x["regime_blocked"]) for x in blocked["decisions"]] == [
            ("trending_up", False, True)]


def test_settled_equity_includes_terminal_funding_and_the_final_close(tmp_path, monkeypatch):
    from backtester import Backtester
    n = 60
    idx = pd.date_range("2024-01-01", periods=n, freq="1D")
    price = 100.0 + np.arange(n) * 0.5
    df = pd.DataFrame({"open": price, "high": price * 1.002, "low": price * 0.998, "close": price,
                       "volume": 1000.0}, index=idx)
    df["signal"] = 0
    df.loc[idx[5], "signal"] = 1
    df["funding_accrual"] = 0.0
    df["funding_missing_hours"] = 0
    df["funding_mode"] = "charge"

    def run(accrual):
        bt = Backtester(initial_capital=1000, platform="hyperliquid", strategy_type="perps")
        return bt.run(df.copy(), strategy_name="fixture", symbol="BTC/USDT", timeframe="1d", save=False,
                      terminal_funding_accrual=accrual, research_trace=True)

    flat = run(0.0)
    charged = run(0.01)
    tf, tc = flat["research_trace"], charged["research_trace"]
    assert tf["entries"] and tf["entries"][0]["exit_reasons"] == ["end_of_data"]
    assert tc["equity"][:-1] == tf["equity"][:-1]
    held = charged["trades"][-1]["shares"]
    assert tf["equity"][-1] - tc["equity"][-1] == pytest.approx(held * price[-1] * 0.01, rel=1e-9)
    for res, t in ((flat, tf), (charged, tc)):
        assert t["equity"][-1] == t["final_equity"]
        assert t["final_equity"] == pytest.approx(res["final_capital"], abs=0.006)
        pre_booking = res["total_return_pct"] / 100.0
        settled = (t["final_equity"] - 1000.0) / 1000.0
        assert settled < pre_booking
        assert gp.equity_increments(t, 1000.0).sum() == pytest.approx(settled, abs=1e-12)

