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

import tune_evidence as te
import tune_live as tl
import tune_live_exit as tx
from registry_loader import load_registry

_REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
CANARY = "CANARY-TUNE-LIVE-SECRET-7731"
CUTOFF = "2026-03-01T00:00:00Z"
FUNDING_RATE = 0.00001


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


def _emulated_validator(monkeypatch):
    from run_backtest import load_strategy_config_data
    seen = []

    def fake(validator, raw_cfg, strategy_id, private_dir, name):
        seen.append(name)
        assert CANARY not in json.dumps(raw_cfg)
        try:
            res = load_strategy_config_data(raw_cfg, "emulated", strategy_id, inject_user_defaults=True)
        except ValueError as exc:
            return {"ok": False, "inconclusive": False, "error": str(exc)}
        close = (res.get("close_strategies") or [None])[0]
        stop = {k: res.get(k) for k in ("stop_loss_atr_mult", "trailing_stop_atr_mult", "stop_loss_pct",
                                        "stop_loss_margin_pct", "trailing_stop_pct")}
        stop.update(stop_loss_atr_mult_regime=False, trailing_stop_atr_mult_regime=False,
                    unified_regime_close=False)
        return {"ok": True, "report": {"schema": "tuning_validate/v1", "ok": True,
                                       "close_strategy": close, "stop": stop}}

    monkeypatch.setattr(tx, "resolve_validator", lambda explicit: ({"path": "python-emulation"}, None))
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
    }
    sc.update(over)
    return {k: v for k, v in sc.items() if v is not None}


def _config(strategies, **root):
    cfg = {"config_version": 17,
           "discord": {"enabled": False, "token": CANARY, "channels": {}},
           "strategies": strategies}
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
        argv += ["--dimension", "exit"]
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
            with open(os.path.join(dirpath, f), "rb") as fh:
                data = fh.read()
            if f.endswith(".gz"):
                continue
            assert CANARY.encode() not in data, f"credential canary leaked into {f}"


def test_exit_dry_run_real_go_validator_emits_the_full_v4_family(tmp_path, scheduler_bin):
    rc, art, case = _run_main(tmp_path, _config([_hl_strategy()]), "--dry-run",
                              "--scheduler-bin", scheduler_bin)
    assert rc == 0
    assert art["schema_version"] == 4
    s = art["strategies"][0]
    assert s["dimension"] == "exit" and s["status"] == "dry_run"
    valid = [c for c in s["candidates"] if c["status"] == "valid"]
    assert len(valid) == 15 and all(c["promotion_eligible"] for c in valid)
    assert [c["status"] for c in s["candidates"]].count("incumbent_equivalent") == 1
    assert len({c["identity"] for c in valid}) == 15
    assert s["family"]["size"] == 15 * 2 * 1 == s["searched_family_size"]
    spec_path = case / "out" / "suggest.hl-sma-btc.json"
    spec = json.loads(spec_path.read_text())
    assert spec["correction"]["family_size"] == 30
    assert len(spec["m6"]["candidate_close_variants"]) == 15
    assert "evidence_baseline" not in spec and "evidence_baseline" in s
    assert s["incumbent"]["provenance"] == {"ladder": {"source": "system_default"},
                                            "stop": {"source": "explicit"}}
    _assert_no_canary(case / "out")


def test_exit_patch_that_orphans_a_close_profile_is_never_promotable(tmp_path, scheduler_bin):
    profile = {"close_name": "tiered_tp_atr", "name": "mr",
               "match": {"styles": ["trend", "mean_reversion", "other"]},
               "tp_tiers": [{"atr_multiple": 1.0, "close_fraction": 0.5},
                            {"atr_multiple": 2.0, "close_fraction": 1.0}]}
    cfg = _config([_hl_strategy()], user_defaults={"close_profiles": [profile]})
    rc, art, _ = _run_main(tmp_path, cfg, "--dry-run", "--scheduler-bin", scheduler_bin, name="orphan")
    s = art["strategies"][0]
    assert s["status"] == "no_viable_alternatives"
    assert s["incumbent"]["provenance"]["ladder"] == {"source": "close_profile", "profile": "mr"}
    invalid = [c for c in s["candidates"] if c["status"] == "invalid"]
    assert len(invalid) == 15
    assert all(any("matches no eligible strategy" in r for r in c["reasons"]) for c in invalid)

    peer = _hl_strategy("hl-sma-eth", args=["sma_crossover", "ETH/USDT", "1d", "--mode=paper"])
    cfg = _config([_hl_strategy(), peer], user_defaults={"close_profiles": [profile]})
    rc, art, _ = _run_main(tmp_path, cfg, "--dry-run", "--scheduler-bin", scheduler_bin, name="peer")
    s = art["strategies"][0]
    assert s["status"] == "dry_run"
    assert len([c for c in s["candidates"] if c["status"] == "valid"]) == 15


def test_exit_dry_run_family_and_identities(tmp_path, monkeypatch):
    seen = _emulated_validator(monkeypatch)
    rc, art, case = _run_main(tmp_path, _config([_hl_strategy()]), "--dry-run",
                              "--datasets", "BTC/USDT:1d,ETH/USDT:1d")
    s = art["strategies"][0]
    assert s["family"] == {"distinct_valid_alternatives": 15, "windows": 2, "datasets": 2, "size": 60}
    spec = json.loads((case / "out" / "suggest.hl-sma-btc.json").read_text())
    assert spec["correction"]["family_size"] == 60
    assert spec["datasets"] == ["BTC/USDT:1d", "ETH/USDT:1d"]
    assert "incumbent" in seen and len(seen) == 16

    ladder = [{"atr_multiple": 1.5, "close_fraction": 0.4}, {"atr_multiple": 3.0, "close_fraction": 0.8},
              {"atr_multiple": 5.0, "close_fraction": 1.0}]
    grid = [
        {"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}}, "stop_loss_atr_mult": 2.0},
        {"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}}, "stop_loss_atr_mult": 2.5},
        {"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}}, "stop_loss_atr_mult": 2.5},
        {"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}},
         "stop_loss_atr_mult": 2.5000000001},
        {"close_strategy": {"name": "tiered_tp_atr_live", "params": {}}, "stop_loss_atr_mult": 2.0},
        {"close_strategy": {"name": "trailing_tp_ratchet", "params": {}}, "stop_loss_atr_mult": 2.0},
        {"close_strategy": {"name": "tiered_tp_atr_live_regime", "params": {}}, "stop_loss_atr_mult": 2.0},
    ]
    rc, art, _ = _run_main(tmp_path, _config([_hl_strategy()]), "--dry-run", name="grid",
                           overrides={"hl-sma-btc": {"dimension": "exit", "exit_grid": grid}})
    s = art["strategies"][0]
    by_status = {}
    for c in s["candidates"]:
        by_status.setdefault(c["status"], []).append(c)
    assert len(by_status["incumbent_equivalent"]) == 1
    assert len(by_status["duplicate"]) == 1
    invalid_reasons = sorted(r for c in by_status["invalid"] for r in c["reasons"])
    assert invalid_reasons == ["unsupported_exit_family:tiered_tp_atr_live_regime",
                               "unsupported_stop:stop_loss_atr_mult"]
    valid = by_status["valid"]
    assert len(valid) == 3
    near = [c for c in valid if c["spec"].get("stop_loss_atr_mult") in (2.5, 2.5000000001)]
    assert len(near) == 2 and near[0]["label"] == near[1]["label"]
    assert near[0]["identity"] != near[1]["identity"]
    assert s["family"]["size"] == 3 * 2


def _support(cfg_path, sid, dimension):
    return tl.research_support(cfg_path, sid, dimension)


def test_admission_refusals_match_between_support_query_and_runner(tmp_path, monkeypatch, subtests):
    def boom(*a, **k):
        raise AssertionError("a harness ran before admission refused")

    monkeypatch.setattr(tl, "walk_forward_optimize", boom)
    monkeypatch.setattr(tl, "run_stage2", boom)
    monkeypatch.setattr(tl, "run_exit_stage2", boom)
    monkeypatch.setattr(te, "pin_dataset", boom)
    _emulated_validator(monkeypatch)
    ratchet_tiers = [{"atr_multiple": 2.0, "trailing_mult_after": 1.5, "close_fraction": 0.0}]
    cases = [
        ("htf_open", "open", _hl_strategy(htf_filter=True), "unsupported_htf_filter"),
        ("htf_exit", "exit", _hl_strategy(htf_filter=True), "unsupported_htf_filter"),
        ("hurst_open", "open", _hl_strategy(hurst_gate={"enabled": True, "window_key": "medium"}),
         "unsupported_hurst_gate"),
        ("hurst_exit", "exit", _hl_strategy(hurst_gate={"enabled": True, "window_key": "medium"}),
         "unsupported_hurst_gate"),
        ("hedge", "exit", _hl_strategy(hedge={"enabled": True, "symbol": "ETH"}), "unsupported_hedge"),
        ("multi_close", "exit", _hl_strategy(close_strategy=None, close_strategies=[
            {"name": "tiered_tp_atr", "params": {}}, {"name": "atr_stop", "params": {}}]),
         "unsupported_multi_close"),
        ("pct_stop", "exit", _hl_strategy(stop_loss_atr_mult=None, stop_loss_pct=5.0),
         "unsupported_stop:stop_loss_pct"),
        ("venue", "exit", _hl_strategy(platform="okx"), "unsupported_exit_venue:okx/perps"),
        ("family", "exit", _hl_strategy(close_strategy={"name": "tiered_tp_pct", "params": {}}),
         "unsupported_exit_family:tiered_tp_pct"),
        ("regime_ratchet", "exit", _hl_strategy(
            close_strategy={"name": "trailing_tp_ratchet_regime", "params": {"use_defaults": True}},
            stop_loss_atr_mult=None), "unsupported_exit_family:trailing_tp_ratchet_regime"),
        ("ratchet_fixed_owner", "exit", _hl_strategy(
            close_strategy={"name": "trailing_tp_ratchet", "params": {"tp_tiers": ratchet_tiers}}),
         "unsupported_stop:stop_loss_atr_mult"),
        ("trade_through", "exit", _hl_strategy(resting_tp_trade_through=True),
         "unsupported_resting_tp_trade_through"),
    ]
    for case_id, dimension, sc, reason in cases:
        with subtests.test(case=case_id):
            d = tmp_path / case_id
            d.mkdir()
            path = _write(d / "config.json", _config([sc]))
            got = _support(path, sc["id"], dimension)
            assert got["supported"] is False and got["reason"] == reason, got
            res = tl.tune_strategy(path, sc["id"], "BTC/USDT", "1d", "futures", load_registry("futures"),
                                   types.SimpleNamespace(**{**vars(_args(dimension)), "dry_run": False}),
                                   {}, str(d / "out"))
            assert res["status"] == "unsupported" and res["reason"] == reason, res
    with subtests.test(case="pooled_sizing"):
        d = tmp_path / "pool"
        d.mkdir()
        a = _hl_strategy("hl-a", args=["sma_crossover", "BTC/USDT", "1d", "--mode=live"],
                         capital=None, margin_per_trade_usd=50)
        b = _hl_strategy("hl-b", args=["sma_crossover", "ETH/USDT", "1d", "--mode=live"],
                         capital=None, margin_per_trade_usd=50)
        path = _write(d / "config.json", _config([a, b]))
        got = _support(path, "hl-a", "exit")
        assert got["reason"] == "unsupported_pool_sizing", got
    with subtests.test(case="disabled_hedge_passes"):
        d = tmp_path / "hedge_off"
        d.mkdir()
        path = _write(d / "config.json", _config([_hl_strategy(hedge={"enabled": False, "symbol": "ETH"})]))
        assert _support(path, "hl-sma-btc", "exit")["supported"] is True
        assert _support(path, "hl-sma-btc", "open")["supported"] is True
    with subtests.test(case="schema_script_default_contract"):
        d = tmp_path / "schema"
        d.mkdir()
        path = _write(d / "config.json", _config([_hl_strategy(htf_filter=True)]))
        proc = subprocess.run([sys.executable, os.path.join(_REPO, "shared_scripts", "strategy_tuner_schema.py"),
                               "--type", "perps", "--strategy", "sma_crossover", "--research-support",
                               "--config", path, "--strategy-id", "hl-sma-btc"],
                              capture_output=True, text=True, cwd=_REPO, timeout=300)
        out = json.loads(proc.stdout)
        research = out["research"]
        assert research["supported"] is False
        assert research["status"] == "unsupported" and research["reason"] == "unsupported_htf_filter"
        assert research["dimensions"]["exit"]["reason"] == "unsupported_htf_filter"
        assert research["dimensions"]["gate"]["reason"] == "unsupported_htf_filter"


def _args(dimension="exit", **over):
    base = dict(param=None, datasets=None, windows=["is", "oos"], step_frac=0.25,
                neighborhood_steps=0, splits=5, capital=1000.0, optimize_metric="sharpe_ratio",
                alpha=0.05, max_candidates=64, jobs=1, dry_run=True, verbose=False,
                dimension=dimension, funding="charge", cutoff=CUTOFF, scheduler_bin=None)
    base.update(over)
    return types.SimpleNamespace(**base)


def test_overrides_dimension_rules(tmp_path, subtests):
    path = _write(tmp_path / "config.json", _config([_hl_strategy()]))
    cases = [
        ("cli_file_conflict", _args("open"), {"hl-sma-btc": {"dimension": "exit"}}, "conflicts"),
        ("exit_with_params", _args(None), {"hl-sma-btc": {"dimension": "exit", "params": {"fast_period": [3]}}},
         "entry search fields"),
        ("exit_with_cli_param", _args("exit", param=["fast_period=3,4"]), {}, "entry search fields"),
        ("open_with_exit_grid", _args(None), {"hl-sma-btc": {"exit_grid": [{}]}}, "needs dimension exit"),
        ("empty_exit_grid", _args(None), {"hl-sma-btc": {"dimension": "exit", "exit_grid": []}}, "non-empty"),
        ("gate_grid_without_gate", _args(None), {"hl-sma-btc": {"gate_grid": [["ranging"]]}},
         "gate_grid needs dimension gate"),
        ("standalone_gate_key", _args(None), {"hl-sma-btc": {"gate": {}}}, "standalone 'gate' override key"),
        ("unknown_key", _args(None), {"hl-sma-btc": {"dimensions": "exit"}}, "unknown keys"),
    ]
    for case_id, args, overrides, needle in cases:
        with subtests.test(case=case_id):
            res = tl.tune_strategy(path, "hl-sma-btc", "BTC/USDT", "1d", "futures",
                                   load_registry("futures"), args, overrides, str(tmp_path / "out"))
            assert res["status"] == "override_error" and needle in res["error"], res
    with subtests.test(case="malformed_exit_grid_entry"):
        res = tl.tune_strategy(path, "hl-sma-btc", "BTC/USDT", "1d", "futures", load_registry("futures"),
                               _args(None), {"hl-sma-btc": {"dimension": "exit", "exit_grid": [
                                   {"close_strategy": {"name": "tiered_tp_atr"}, "trailing_stop_atr_mult": 2.0}]}},
                               str(tmp_path / "out"))
        assert res["status"] == "override_error" and "incumbent stop owner" in res["error"]
    with subtests.test(case="exit_needs_protocol_windows"):
        res = tl.tune_strategy(path, "hl-sma-btc", "BTC/USDT", "1d", "futures", load_registry("futures"),
                               _args("exit", windows=["2024"]), {}, str(tmp_path / "out"))
        assert res["status"] == "override_error" and "['is', 'oos']" in res["error"]


def test_exit_baseline_is_the_raw_authored_projection(tmp_path, monkeypatch):
    _emulated_validator(monkeypatch)
    sc = _hl_strategy(paused=True, stop_loss_atr_mult=None, allowed_regimes=["trending_up", "ranging"])
    peer = _hl_strategy("hl-peer", args=["sma_crossover", "ETH/USDT", "1d", "--mode=paper"],
                        margin_per_trade_usd=None, capital=750)
    regime = {"enabled": True, "windows": {"slow": "7d"}}
    cfg = _config([sc, peer], regime=regime, default_stop_loss_atr_mult=1.5,
                  user_defaults={"close": {"tiered_tp_atr": {"tp_tiers": [
                      {"atr_multiple": 2.0, "close_fraction": 1.0}]}}})
    rc, art, case = _run_main(tmp_path, cfg, "--dry-run", "--capital", "2500")
    s = art["strategies"][0]
    base = s["evidence_baseline"]
    assert base["schema"] == tx.EVIDENCE_BASELINE_SCHEMA
    assert base["root"]["regime"] == {"present": True, "value": regime}
    assert base["root"]["default_stop_loss_atr_mult"] == {"present": True, "value": 1.5}
    assert base["strategy"]["stop_loss_atr_mult"] == {"present": False, "value": None}
    assert base["strategy"]["close_strategy"]["value"] == {"name": "tiered_tp_atr", "params": {"use_defaults": True}}
    assert "paused" not in base["strategy"]
    assert base["user_defaults"]["fields"]["close"]["present"] is True
    assert base["peers"][0]["capital"] == {"present": True, "value": 750}
    assert base["peers"][0]["margin_per_trade_usd"] == {"present": False, "value": None}
    assert base["run_capital"] == 2500.0
    assert CANARY not in json.dumps(base)
    assert set(s["promotion_baseline"]) == {
        "open_strategy", "open_strategy_present", "user_defaults", "user_defaults_present",
        "user_close_defaults", "user_close_defaults_present"}
    assert s["incumbent"]["provenance"] == {"ladder": {"source": "user_defaults.close"},
                                            "stop": {"source": "default_stop_loss_atr_mult"}}
    assert s["incumbent"]["spec"]["stop_loss_atr_mult"] == 1.5
    _assert_no_canary(case / "out")


def test_destination_checks_run_before_the_first_write(tmp_path, monkeypatch):
    _emulated_validator(monkeypatch)
    cfg_path = _write(tmp_path / "config.json", _config([_hl_strategy()]))
    os.chmod(cfg_path, 0o444)
    out_dir = tmp_path / "out"
    link = tmp_path / "alias.json"
    os.symlink(cfg_path, link)
    hard = tmp_path / "hard.json"
    os.link(cfg_path, hard)
    for target in (cfg_path, str(link), str(hard)):
        with pytest.raises(SystemExit, match="aliases the input config"):
            tl.main(["--config", cfg_path, "--strategy", "hl-sma-btc", "--dimension", "exit",
                     "--out-dir", str(out_dir), "--json", target, "--dry-run"])
        assert not out_dir.exists()
    bad = _write(tmp_path / "bad.json", _config([_hl_strategy("../escape")]))
    with pytest.raises(SystemExit, match="not a safe artifact file name"):
        tl.main(["--config", bad, "--out-dir", str(out_dir), "--dry-run"])
    assert not out_dir.exists()
    standalone = tmp_path / "elsewhere" / "result.json"
    rc = tl.main(["--config", cfg_path, "--strategy", "hl-sma-btc", "--dimension", "exit",
                  "--out-dir", str(out_dir), "--json", str(standalone), "--dry-run"])
    assert rc == 0 and json.loads(standalone.read_text())["schema_version"] == 4
    assert sorted(os.listdir(out_dir)) == ["suggest.hl-sma-btc.json", "tune_live.progress.json"]


def test_scored_exit_run_reads_only_pinned_inputs(tmp_path, monkeypatch, subtests):
    calls = _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)
    monkeypatch.setenv("GO_TRADER_OHLCV_CACHE_DB", str(tmp_path / "no-such-dir" / "cache.db"))
    ladder = [{"atr_multiple": 1.5, "close_fraction": 0.4}, {"atr_multiple": 3.0, "close_fraction": 0.8},
              {"atr_multiple": 5.0, "close_fraction": 1.0}]
    grid = [{"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": tx.scale_atr_multiples(ladder, 1.25)}},
             "stop_loss_atr_mult": 2.5},
            {"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}},
             "stop_loss_atr_mult": 1.5}]
    real_stage2 = tl.run_exit_stage2
    mutations = []

    def stage2_after_mutation(spec_path, out_json, private_dir, jobs):
        cfg_file = mutations[0]
        payload = json.loads(open(cfg_file).read())
        payload["strategies"][0]["stop_loss_atr_mult"] = 9.0
        os.chmod(cfg_file, 0o644)
        open(cfg_file, "w").write(json.dumps(payload))
        import data_fetcher
        import funding_fetcher
        monkeypatch.setattr(data_fetcher, "load_cached_data",
                            lambda *a, **k: (_ for _ in ()).throw(AssertionError("cache read after pinning")))
        monkeypatch.setattr(funding_fetcher, "load_cached_funding",
                            lambda *a, **k: (_ for _ in ()).throw(AssertionError("funding read after pinning")))
        return real_stage2(spec_path, out_json, private_dir, jobs)

    monkeypatch.setattr(tl, "run_exit_stage2", stage2_after_mutation)
    variants = [
        ("short_regime_off", _hl_strategy(direction="short", leverage=3, sizing_leverage=2,
                                          margin_per_trade_usd=40), {}),
        ("short_regime_on", _hl_strategy(direction="short",
                                         allowed_regimes=["trending_up", "trending_down", "ranging"]),
         {"regime": {"enabled": True, "period": 14, "adx_threshold": 20}}),
        ("short_regime_span", _hl_strategy(direction="short",
                                           allowed_regimes=["trending_up", "trending_down", "ranging"]),
         {"regime": {"enabled": True, "windows": {"slow": "7d"}}}),
    ]
    for case_id, sc, root in variants:
        with subtests.test(case=case_id):
            case = tmp_path / case_id
            case.mkdir()
            cfg_path = _write(case / "config.json", _config([sc], **root))
            mutations[:] = [cfg_path]
            overrides = _write(case / "overrides.json", {"hl-sma-btc": {"dimension": "exit", "exit_grid": grid}})
            tl.main(["--config", cfg_path, "--strategy", "hl-sma-btc", "--overrides", overrides,
                     "--out-dir", str(case / "out"), "--json", str(case / "artifact.json"),
                     "--cutoff", CUTOFF, "--capital", "1750", "--jobs", "2"])
            _install_synthetic_market(monkeypatch)
            art = json.loads((case / "artifact.json").read_text())
            s = art["strategies"][0]
            assert s["status"] == "ranked", s.get("error")
            assert s["stage1"] == {"ran": False, "skipped_reason": "short_direction_long_only_seeder"}
            assert s["family"]["size"] == 2 * 2 * 1
            windows = s["evidence"]["windows"]
            assert windows["is"]["end"] == windows["oos"]["start"] == "2026-01-01T00:00:00Z"
            assert windows["oos"]["end"] == CUTOFF and windows["oos"]["open_ended"] is True
            assert s["evidence"]["selection"]["end"] == windows["is"]["start"]
            rows = [r for r in s["ranked"] if r["key"] != "baseline"]
            assert len(rows) == 2
            assert any(r["completeness"]["complete"] for r in rows)
            for row in rows:
                m6 = row["evidence"]["m6"]
                ident = m6["identity"]
                assert ident["capital"] == 1750.0
                assert ident["regime_enabled"] is bool(root)
                assert ident["candidate_stops_selection"] == {"stop_loss_atr_mult": row["spec"]["stop_loss_atr_mult"]}
                cells = {w: m6["data"][w]["cells"] for w in ("is", "oos")}
                is_cell, oos_cell = cells["is"][0], cells["oos"][0]
                assert is_cell["evidence"]["source"] == oos_cell["evidence"]["source"] == "pinned"
                assert is_cell["evidence"]["scored_last"] < oos_cell["evidence"]["scored_first"]
                assert pd.Timestamp(oos_cell["evidence"]["scored_first"]) - pd.Timestamp(
                    is_cell["evidence"]["scored_last"]) == pd.Timedelta(days=1)
                for cell, end in ((is_cell, "2026-01-01T00:00:00Z"), (oos_cell, CUTOFF)):
                    fund = cell["evidence"]["funding"]
                    assert fund["complete"] is True and fund["settled_through"] == end
                    assert fund["terminal_accrual"] == pytest.approx(24 * FUNDING_RATE)
                    cov = fund["window_coverage"]
                    assert cov["expected_hours"] == cell["evidence"]["scored_bars"] * 24
                reasons = row["completeness"]["reasons"]
                if row["completeness"]["complete"]:
                    assert row["verdict"] != "incomplete_evidence"
                else:
                    assert all(r.startswith(("missing_p_value", "no_paired_sample")) for r in reasons), reasons
                    assert "patch" not in row
            assert not any(c[0] == "BTC/USDT" and c[4] is None for c in calls["candles"])
            out = case / "out"
            assert sorted(p for p in os.listdir(out) if not p.startswith("evidence.")) == [
                "stage2.hl-sma-btc.json", "suggest.hl-sma-btc.json", "tune_live.progress.json"]
            evidence_dirs = [p for p in os.listdir(out) if p.startswith("evidence.")]
            assert len(evidence_dirs) == 1
            pinned = os.path.join(out, evidence_dirs[0], "pinned.json")
            loaded = te.load_pinned(pinned, s["evidence"]["pinned_digest"])
            assert loaded["cutoff"] == CUTOFF
            _assert_no_canary(out)


def _pinned_fixture(tmp_path, monkeypatch, frames=None, windows=("is", "oos")):
    _install_synthetic_market(monkeypatch, frames)
    cutoff = te.to_ms(CUTOFF)
    wins = te.resolve_windows(list(windows), tl.M1_WINDOWS, cutoff, ["1d"])
    ev = tmp_path / "evidence"
    ev.mkdir()
    key = "BTC/USDT 1d"
    ds = te.pin_dataset("BTC/USDT", "1d", "2019-01-01", cutoff, str(ev), key, "binanceus", True)
    manifest = {"schema": te.PINNED_SCHEMA, "cutoff": CUTOFF, "windows": wins,
                "selection": {"end_ms": min(w["start_ms"] for w in wins.values())},
                "datasets": {key: ds}}
    path = str(ev / "pinned.json")
    digest = te.write_manifest(path, manifest)
    return te.load_pinned(path, digest), path, digest, key


def test_pinned_windows_are_half_open_and_settle_funding_at_both_boundaries(tmp_path, monkeypatch):
    future = _synthetic_candles(end="2026-06-01")
    pinned, path, digest, key = _pinned_fixture(tmp_path, monkeypatch, {("BTC/USDT", "1d"): future})
    ds = te.dataset(pinned, key)
    assert ds["candles"]["last"] < CUTOFF
    frames = {}
    for name in ("is", "oos"):
        w = pinned["windows"][name]
        full, scored, cov = te.window_frames(ds, w["start_ms"], w["end_ms"], 200)
        assert cov["complete"] and len(full) == len(scored) + 200
        funded, info = te.attach_pinned_funding(full, ds, scored, "charge")
        first = funded.loc[scored[0]]
        assert first["funding_accrual"] == 0.0
        assert funded.loc[scored[1]]["funding_accrual"] == pytest.approx(24 * FUNDING_RATE)
        assert info["terminal_accrual"] == pytest.approx(24 * FUNDING_RATE)
        assert info["settled_through"] == w["end"]
        frames[name] = scored
    assert frames["is"].intersection(frames["oos"]).empty
    assert frames["is"][-1] + pd.Timedelta(days=1) == frames["oos"][0]

    with pytest.raises(te.EvidenceError, match="overlap"):
        te.resolve_windows(["is", "2025H1"], tl.M1_WINDOWS, te.to_ms(CUTOFF), ["1d"])
    with pytest.raises(te.EvidenceError, match="after the closed-candle cutoff"):
        te.resolve_windows(["is"], tl.M1_WINDOWS, te.to_ms("2025-12-01T00:00:00Z"), ["1d"])
    with pytest.raises(te.EvidenceError, match="duplicate"):
        te.resolve_windows(["is", "is"], tl.M1_WINDOWS, te.to_ms(CUTOFF), ["1d"])
    with pytest.raises(ValueError, match="duplicate evidence dataset"):
        tl._parse_dataset_keys(["BTC/USDT:1d", "BTC/USDT:1d"])
    with open(ds["candles"]["abs_path"], "ab") as fh:
        fh.write(b"\0")
    with pytest.raises(te.EvidenceError, match="changed"):
        te.load_pinned(path, digest)
    with pytest.raises(te.EvidenceError, match="changed"):
        te.load_pinned(path, "0" * 64)


def test_pinned_gaps_are_incomplete_evidence(tmp_path, monkeypatch):
    gappy = _synthetic_candles(end="2026-03-01")
    gappy = gappy.drop(gappy.index[(gappy.index >= "2025-08-01") & (gappy.index < "2025-08-03")])
    pinned, _, _, key = _pinned_fixture(tmp_path, monkeypatch, {("BTC/USDT", "1d"): gappy})
    w = pinned["windows"]["is"]
    with pytest.raises(te.EvidenceError, match="missing 2 of"):
        te.require_window_evidence(pinned, key, w["start_ms"], w["end_ms"], 200, True)


def test_m6_pinned_arms_start_flat_after_warmup(tmp_path, monkeypatch):
    import exit_policy_ab as m6
    pinned, path, digest, key = _pinned_fixture(tmp_path, monkeypatch)
    captured = []
    real = m6.run_free_arm

    def capture(*a, **k):
        res = real(*a, **k)
        captured.append(res)
        return res

    monkeypatch.setattr(m6, "run_free_arm", capture)
    from run_backtest import load_strategy_config_data
    cfg = _config([_hl_strategy()])
    resolved = load_strategy_config_data(cfg, "fixture", "hl-sma-btc", inject_user_defaults=True)
    stops = m6._stops_from_kwargs(resolved)
    spec = {"open_name": "sma_crossover", "params": {"fast_period": 3, "slow_period": 8},
            "direction": "long", "incumbent_close": resolved["close_strategies"],
            "candidate_close": resolved["close_strategies"], "control_stops": stops,
            "candidate_stops": stops, "candidate_stop_only": False, "replayable": True,
            "comparison_mode": None, "capital": 1000.0, "funding_mode": "charge",
            "n_resamples": 200, "ci": 0.95, "seed": 1, "perps_sizing": resolved["perps_sizing"],
            "gate": {"allowed_regimes": None, "classifier": "adx", "period": 14, "adx_threshold": 20.0,
                     "windows_spec": None, "gate_window": "", "regime_label_windows": None,
                     "regime_gate_on_failure": "open", "regime_enabled": False},
            "regime_cfg": {"period": 14, "adx_threshold": 20.0, "classifier": "adx", "windows_spec": None},
            "pinned": pinned, "warmup_bars": 200}
    reg = load_registry("futures")
    for name in ("is", "oos"):
        w = pinned["windows"][name]
        captured.clear()
        res = m6.evaluate_dataset_window(reg, spec, "BTC/USDT", "1d", (w["start"], w["end"]), name)
        assert res["evidence"]["source"] == "pinned" and res["funding_incomplete"] is False
        start = pd.Timestamp(w["start"]).tz_localize(None)
        assert captured and all(pd.Timestamp(t["entry_date"]) >= start
                                for arm in captured for t in arm.get("trades") or [])
        assert res["paired_diag"]["schedule_entries"] > 0


def test_completeness_names_every_missing_or_stale_cell():
    identity = {"run_id": "r1", "capital": 1000.0}
    good_cell = {"dataset": "BTC/USDT 1d", "n": 5, "p": 0.04, "mean": 0.1, "funding_incomplete": False,
                 "evidence": {"source": "pinned", "funding": {"complete": True}}}

    def entry(cells_is, cells_oos, ident=None, status="ok"):
        return {"evidence": {"m6": {"status": status, "identity": ident or identity,
                                    "data": {"is": {"cells": cells_is}, "oos": {"cells": cells_oos}}}}}

    w, d = ["is", "oos"], ["BTC/USDT 1d"]
    assert tx.completeness(entry([good_cell], [good_cell]), w, d, identity) == []
    assert tx.completeness(entry([good_cell], [{**good_cell, "p": None}]), w, d, identity) == [
        "missing_p_value:oos:BTC/USDT 1d"]
    assert tx.completeness(entry([good_cell], []), w, d, identity) == ["missing_cell:oos:BTC/USDT 1d"]
    assert tx.completeness(entry([good_cell, good_cell], [good_cell]), w, d, identity) == [
        "duplicate_cell:is:BTC/USDT 1d"]
    assert tx.completeness(entry([good_cell], [good_cell], ident={"run_id": "old", "capital": 1000.0}),
                           w, d, identity) == ["identity_mismatch:run_id"]
    assert tx.completeness(entry([good_cell], [{**good_cell, "funding_incomplete": True}]), w, d, identity) == [
        "funding_unproven:oos:BTC/USDT 1d"]
    assert tx.completeness(entry([], [], status="failed"), w, d, identity) == ["worker_status:failed"]


def test_complete_survivor_carries_the_exact_exit_patch(tmp_path, monkeypatch):
    _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)

    def canned(spec_path, out_json, private_dir, jobs):
        spec = json.loads(open(spec_path).read())
        m6 = spec["m6"]
        pinned = te.load_pinned(m6["pinned_inputs"], m6["pinned_digest"])
        ranked = []
        for i, v in enumerate(m6["candidate_close_variants"]):
            cells = lambda: [{"dataset": "BTC/USDT 1d", "n": 9, "p": 0.001, "mean": 0.5,
                              "funding_incomplete": False,
                              "evidence": {"source": "pinned", "funding": {"complete": True}}}]
            data = {"is": {"cells": cells()}, "oos": {"cells": cells() if i == 0 else []}}
            ident = {"run_id": m6["run_id"], "baseline_digest": m6["baseline_digest"],
                     "baseline_defaults": "user", "pinned_digest": m6["pinned_digest"],
                     "execution_context_digest": m6["execution_context_digest"], "capital": m6["capital"],
                     "regime_enabled": False,
                     "windows": {w: [pinned["windows"][w]["start"], pinned["windows"][w]["end"]] for w in ("is", "oos")},
                     "datasets": ["BTC/USDT 1d"], "funding_mode": "charge",
                     "candidate_close": v["candidate_close"], "candidate_stops_selection": v["candidate_stops"]}
            ranked.append({"key": f"m6.{v['key']}", "verdict": "survivor", "candidate": {},
                           "evidence": {"m6": {"status": "ok", "data": data, "identity": ident}},
                           "limitations": []})
        return {"correction": {"m": spec["correction"]["family_size"]}, "ranked": ranked, "_exit_code": 0}

    monkeypatch.setattr(tl, "run_exit_stage2", canned)
    ladder = [{"atr_multiple": 1.5, "close_fraction": 0.4}, {"atr_multiple": 3.0, "close_fraction": 0.8},
              {"atr_multiple": 5.0, "close_fraction": 1.0}]
    grid = [{"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}}, "stop_loss_atr_mult": 2.5},
            {"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}}, "stop_loss_atr_mult": 3.0}]
    rc, art, _ = _run_main(tmp_path, _config([_hl_strategy(direction="short")]),
                           overrides={"hl-sma-btc": {"dimension": "exit", "exit_grid": grid}})
    s = art["strategies"][0]
    assert s["status"] == "ranked"
    rows = {r["key"]: r for r in s["ranked"]}
    assert rows["x1"]["verdict"] == "incomplete_evidence"
    assert rows["x1"]["completeness"]["reasons"] == ["missing_cell:oos:BTC/USDT 1d"]
    assert "patch" not in rows["x1"]
    patch = rows["x0"]["patch"]
    assert patch["exit"] == {"close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": ladder}},
                             "stop_loss_atr_mult": 2.5}
    assert "open_strategy" not in patch
    assert patch["field_changes"]["stop_loss_atr_mult"] == {"from": 2.0, "to": 2.5, "effective_from": 2.0}
    assert {m["field"] for m in patch["made_explicit"]} == {"close_strategy.params.tp_tiers",
                                                            "close_strategy.params.use_defaults"}
    assert [r["key"] for r in s["survivors"]] == ["x0"]


def test_private_files_are_removed_when_a_worker_fails(tmp_path, monkeypatch):
    _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)
    monkeypatch.setattr(tl, "run_exit_stage2",
                        lambda *a, **k: (_ for _ in ()).throw(RuntimeError("worker crashed")))
    rc, art, case = _run_main(tmp_path, _config([_hl_strategy(direction="short")]))
    s = art["strategies"][0]
    assert s["status"] == "stage2_failed" and "worker crashed" in s["error"]


def test_open_dimension_keeps_the_open_spec(tmp_path, monkeypatch):
    path = _write(tmp_path / "config.json", {
        "config_version": 15, "strategies": [{
            "id": "spot-sma-btc", "type": "spot", "platform": "binanceus",
            "args": ["sma_crossover", "BTC/USDT", "1d"],
            "open_strategy": {"name": "sma_crossover", "params": {"fast_period": 18, "slow_period": 50}}}]})
    rc = tl.main(["--config", path, "--strategy", "spot-sma-btc", "--out-dir", str(tmp_path / "out"),
                  "--json", str(tmp_path / "a.json"), "--dry-run"])
    assert rc == 0
    art = json.loads((tmp_path / "a.json").read_text())
    s = art["strategies"][0]
    assert art["schema_version"] == 4 and s["dimension"] == "open" and s["status"] == "dry_run"
    spec = json.loads((tmp_path / "out" / "suggest.spot-sma-btc.json").read_text())
    assert spec["harnesses"] == ["m1_noise", "m1", "m3", "m5"]
    assert spec["correction"]["family_size"] == s["searched_family_size"] == 20
    assert "m6" not in spec


def test_stage1_selects_on_the_pinned_selection_slice_with_per_stack_contexts(tmp_path, monkeypatch):
    _install_synthetic_market(monkeypatch)
    _emulated_validator(monkeypatch)
    captured = {}
    real = tl.walk_forward_optimize

    def spy(df, *a, **k):
        captured["last"] = df.index[-1]
        captured["first"] = df.index[0]
        captured["kwargs"] = k
        return real(df, *a, **k)

    monkeypatch.setattr(tl, "walk_forward_optimize", spy)
    monkeypatch.setattr(tl, "run_exit_stage2", lambda spec, out, private, jobs: {
        "correction": {}, "ranked": [], "_exit_code": 0})
    sc = _hl_strategy(leverage=3, sizing_leverage=2, margin_per_trade_usd=40)
    rc, art, _ = _run_main(tmp_path, _config([sc]), "--capital", "1750")
    s = art["strategies"][0]
    assert s["stage1"]["ran"] is True and s["stage1"]["n_folds"] > 0
    assert captured["last"] < pd.Timestamp("2025-06-10")
    assert s["stage1"]["selection_end"] == "2025-06-10T00:00:00Z"
    assert s["stage1"]["funding_settled_through"] == "2025-06-10T00:00:00Z"
    kw = captured["kwargs"]
    assert kw["flat_start"] is True and kw["initial_capital"] == 1750.0
    assert kw["terminal_funding_accrual"] == pytest.approx(24 * FUNDING_RATE)
    stacks, contexts = kw["close_stack_grid"], kw["stack_contexts"]
    assert len(stacks) == len(contexts) == 16
    for stack, ctx in zip(stacks, contexts):
        assert ctx["stop_loss_atr_mult"] == stack["stop_loss_atr_mult"] and ctx["trailing_stop_atr_mult"] is None
        for key in ("leverage", "max_drawdown_pct", "stop_platform", "strategy_type", "perps_sizing"):
            assert ctx[key] == contexts[0][key]
    assert contexts[0]["leverage"] == 3.0
    assert contexts[0]["perps_sizing"]["sizing_leverage"] == 2.0
    assert contexts[0]["perps_sizing"]["margin_per_trade_usd"] == 40.0
    assert set(s["stage1"]["selected"]) <= {c["key"] for c in s["candidates"] if c["status"] == "valid"}


REGIME_TIERS = [
    {"trend_regime": {"trending_up": {"atr_multiple": 2.0, "close_fraction": 0.5},
                      "trending_down": {"atr_multiple": 1.5, "close_fraction": 0.5},
                      "ranging": {"atr_multiple": 1.0, "close_fraction": 0.5}}},
    {"close_fraction": 1.0, "trend_regime": {"trending_up": {"atr_multiple": 4.0},
                                             "trending_down": {"atr_multiple": 3.0},
                                             "ranging": {"atr_multiple": 2.0}}},
]
STOP_OWNER_FIXTURES = [
    ("trailing_owner_ratchet", [_hl_strategy(
        close_strategy={"name": "trailing_tp_ratchet", "params": {"use_defaults": True}},
        stop_loss_atr_mult=None, trailing_stop_atr_mult=2.5)], {}, "trailing_stop_atr_mult", 2.5),
    ("inherited_default_stop", [_hl_strategy(stop_loss_atr_mult=None)], {}, "stop_loss_atr_mult", 1.0),
    ("regime_keyed_tiers_gate_on", [_hl_strategy(
        close_strategy={"name": "tiered_tp_atr_regime", "params": {"tp_tiers": REGIME_TIERS}},
        allowed_regimes=["trending_up", "ranging"])],
     {"regime": {"enabled": True, "period": 14, "adx_threshold": 20}}, "stop_loss_atr_mult", 2.0),
    ("regime_gate_off_dormant_labels", [_hl_strategy(allowed_regimes=["trending_up"])],
     {"regime": {"enabled": False, "period": 21}}, "stop_loss_atr_mult", 2.0),
    ("regime_span_gate_on", [_hl_strategy(allowed_regimes=["trending_up", "ranging"])],
     {"regime": {"enabled": True, "windows": {"slow": "7d"}}}, "stop_loss_atr_mult", 2.0),
]


def _assert_owner_fixture(s, key, value):
    assert s["status"] == "dry_run", (s.get("reason"), s.get("error"), s.get("candidates", [{}])[0].get("reasons"))
    assert s["incumbent"]["spec"][key] == value
    valid = [c for c in s["candidates"] if c["status"] == "valid"]
    assert len(valid) == 15
    assert sorted({c["spec"][key] for c in valid}) == sorted({round(value * f, 10) for f in tx.EXIT_SCALE_FACTORS})
    assert all(set(c["spec"]) == {"close_strategy", key} for c in valid)


def test_exit_stop_owner_and_regime_fixtures_real_go(tmp_path, scheduler_bin, subtests):
    for case_id, strategies, root, key, value in STOP_OWNER_FIXTURES:
        with subtests.test(case=case_id):
            rc, art, _ = _run_main(tmp_path, _config(strategies, **root), "--dry-run",
                                   "--scheduler-bin", scheduler_bin, name=case_id)
            _assert_owner_fixture(art["strategies"][0], key, value)


def test_exit_stop_owner_and_regime_fixtures_emulated(tmp_path, monkeypatch, subtests):
    _emulated_validator(monkeypatch)
    for case_id, strategies, root, key, value in STOP_OWNER_FIXTURES:
        with subtests.test(case=case_id):
            rc, art, _ = _run_main(tmp_path, _config(strategies, **root), "--dry-run", name=case_id)
            _assert_owner_fixture(art["strategies"][0], key, value)
