import json
import re
import os
import types

import numpy as np
import pandas as pd
import pytest

import auto_suggest
import tune_live as tl
from registry_loader import load_registry


def _synthetic_df(start="2019-01-01", end="2026-03-01", freq="1D"):
    idx = pd.date_range(start, end, freq=freq)
    n = len(idx)
    base = 100 + np.cumsum(np.sin(np.arange(n) / 9.0)) + np.arange(n) * 0.01
    return pd.DataFrame({
        "open": base, "high": base * 1.02, "low": base * 0.98,
        "close": base + np.cos(np.arange(n) / 5.0),
        "volume": np.full(n, 1000.0),
    }, index=idx)


def _write_config(tmp_path, cfg):
    p = tmp_path / "config.json"
    p.write_text(json.dumps(cfg, indent=2))
    return str(p)


def _sma_config(params=None, sid="spot-sma-btc"):
    return {
        "config_version": 15,
        "strategies": [{
            "id": sid, "type": "spot", "platform": "binanceus",
            "args": ["sma_crossover", "BTC/USDT", "1d"],
            "open_strategy": {"name": "sma_crossover",
                              "params": params if params is not None
                              else {"fast_period": 18, "slow_period": 50}},
        }],
    }


def _make_args(**over):
    base = dict(
        param=None, datasets=None, windows=["is", "oos"], step_frac=0.25,
        neighborhood_steps=0, splits=5, capital=1000.0,
        optimize_metric="sharpe_ratio", alpha=0.05, max_candidates=64, jobs=1,
        dry_run=False, verbose=False,
    )
    base.update(over)
    return types.SimpleNamespace(**base)


def _canned_stage2(spec_path, out_json, out_dir, jobs, funding_mode="charge",
                   survivor_key="cand_0"):
    with open(spec_path) as fh:
        spec = json.load(fh)
    ranked = []
    for c in spec["candidates"]:
        verdict = "survivor" if c["key"] == survivor_key else "incumbent_stands"
        ranked.append({"key": c["key"], "verdict": verdict,
                       "candidate": c["candidate"], "evidence": {},
                       "limitations": []})
    return {
        "correction": {"method": "benjamini_hochberg", "alpha": 0.05,
                       "m": spec["correction"]["family_size"],
                       "tests_run": len(spec["candidates"]),
                       "effective_threshold": 0.01, "n_survivors": 1},
        "ranked": ranked, "_exit_code": 0,
    }


def test_earliest_stage2_start_and_unknown_window():
    assert tl.earliest_stage2_start(["is", "oos"], tl.M1_WINDOWS) == "2025-06-10"
    assert tl.earliest_stage2_start(["2023", "is"], tl.M1_WINDOWS) == "2023-01-01"
    with pytest.raises(ValueError, match="unknown stage-2 window"):
        tl.earliest_stage2_start(["is", "nope"], tl.M1_WINDOWS)


def test_param_changes_and_build_patch():
    changes = tl.param_changes({"fast_period": 10, "slow_period": 50},
                               {"fast_period": 18, "slow_period": 50})
    assert changes == {"fast_period": 10}
    patch = tl.build_patch("s", "sma_crossover", {"fast_period": 10, "slow_period": 50},
                           {"fast_period": 18, "slow_period": 50})
    assert patch["strategy_id"] == "s"
    assert patch["open_strategy"] == {"name": "sma_crossover",
                                      "params": {"fast_period": 10, "slow_period": 50}}
    assert patch["param_changes"] == {"fast_period": 10}


def test_build_candidate_carries_close_direction_stops_and_gate_lookback(subtests):
    with subtests.test("test_build_candidate_carries_close_direction_stops_and_gate_lookback"):
        case = "test_build_candidate_carries_close_direction_stops"
        resolution = {
            "strategy_type": "perps", "direction": "both",
            "close_strategies": [{"name": "tiered_tp_atr", "params": {}}],
            "stop_loss_atr_mult": 2.0, "regime_enabled": True,
            "allowed_regimes": ["trending_up"],
        }
        cand = tl.build_candidate("tema_cross_bd", {"short_period": 5}, resolution)
        assert cand["direction"] == "both", case
        assert cand["type"] == "perps", case
        assert cand["close_strategies"][0]["name"] == "tiered_tp_atr", case
        assert cand["stop_loss_atr_mult"] == 2.0, case
        assert cand["allowed_regimes"] == ["trending_up"], case
        assert cand["regime_period"] == 14, case
        assert cand["regime_adx_threshold"] == 20.0, case

        case = "test_build_candidate_threads_live_adx_lookback"
        resolution = {
            "regime_enabled": True, "allowed_regimes": ["trending_up"],
            "regime_period": 21, "regime_adx_threshold": 25.0,
        }
        cand = tl.build_candidate("sma_crossover", {"fast_period": 9}, resolution)
        assert cand["allowed_regimes"] == ["trending_up"], case
        assert cand["regime_period"] == 21, case
        assert cand["regime_adx_threshold"] == 25.0, case
        import eval_windows as ew
        assert ew.validate_candidate(dict(cand)), case

        case = "test_build_candidate_composite_gate_owns_lookback"
        spec = {"primary": {"classifier": "composite", "period": 14}}
        resolution = {
            "regime_enabled": True, "allowed_regimes": ["trending_up"],
            "regime_period": 21, "regime_adx_threshold": 25.0,
            "regime_windows_spec": spec,
        }
        cand = tl.build_candidate("sma_crossover", {"fast_period": 9}, resolution)
        assert cand["allowed_regimes"] == ["trending_up"], case
        assert cand["regime_windows_spec"] == spec, case
        assert "regime_period" not in cand, case
        assert "regime_adx_threshold" not in cand, case
    with subtests.test("test_build_candidate_dormant_gate_not_copied"):
        resolution = {
            "strategy_type": "perps", "direction": "long",
            "allowed_regimes": ["trending_up"], "regime_enabled": False,
            "regime_windows_spec": {"primary": {"classifier": "adx", "period": 14}},
        }
        cand = tl.build_candidate("sma_crossover", {"fast_period": 9}, resolution)
        assert "allowed_regimes" not in cand
        assert "regime_windows_spec" not in cand
        assert "regime_period" not in cand
        assert "regime_adx_threshold" not in cand


def test_unsupported_reason():
    for resolution, expected in [
    ({"stop_loss_atr_mult_regime": {"x": 1}}, "unsupported_stop:stop_loss_atr_mult_regime"),
    ({"stop_loss_pct": 0.05}, "unsupported_stop:stop_loss_pct"),
    ({"regime_directional_policy": {"x": 1}}, "unsupported_regime_directional_policy"),
    ({"profile_allocation": {"x": 1}}, "unsupported_profile_allocation"),
    ({"invert_signal": True}, "unsupported_invert_signal"),
    ({"risk_per_trade_pct": 1.0}, "unsupported_risk_per_trade_pct"),
    ({"allow_scale_in": True}, "unsupported_allow_scale_in"),
    ({"atr_method": "wilder"}, "unsupported_atr_method:wilder"),
    ({"regime_gate_on_failure": "closed"}, None),
    ({"stop_loss_atr_mult": 2.0}, None),
    ({"atr_method": "simple"}, None),
    ({"regime_gate_on_failure": "open"}, None),
    ({}, None),
    ]:
        assert tl.unsupported_reason(resolution) == expected, f"test_unsupported_reason[{resolution}]"


def test_baseline_params_byte_match_load_strategy_config(tmp_path):
    from run_backtest import load_strategy_config
    cfg = _sma_config(params={"fast_period": 18, "slow_period": 47})
    path = _write_config(tmp_path, cfg)
    resolved = load_strategy_config(path, "spot-sma-btc", inject_user_defaults=True)
    res = tl.tune_strategy(path, "spot-sma-btc", "BTC/USDT", "1d", "spot",
                           load_registry("spot"), _make_args(dry_run=True), {},
                           str(tmp_path))
    assert res["baseline_params"] == resolved["open_strategy"]["params"]


_PROMOTION_BASELINE_KEYS = (
    "open_strategy", "open_strategy_present",
    "user_defaults", "user_defaults_present",
    "user_close_defaults", "user_close_defaults_present",
)


def _assert_complete_promotion_baseline(baseline):
    assert isinstance(baseline, dict)
    assert set(baseline) == set(_PROMOTION_BASELINE_KEYS)
    assert isinstance(baseline["open_strategy_present"], bool)
    assert isinstance(baseline["user_defaults_present"], bool)
    assert isinstance(baseline["user_close_defaults_present"], bool)


def test_full_main_writes_versioned_artifact_progress_and_searched_family_size(tmp_path, monkeypatch):
    monkeypatch.setattr(tl, "load_cached_data", lambda *a, **k: _synthetic_df())
    monkeypatch.setattr(tl, "run_stage2", _canned_stage2)
    path = _write_config(tmp_path, _sma_config())
    out = str(tmp_path / "art.json")
    rc = tl.main(["--config", path, "--strategy", "spot-sma-btc",
                  "--out-dir", str(tmp_path), "--json", out, "--jobs", "1"])
    assert rc == 0
    art = json.loads((tmp_path / "art.json").read_text())
    assert art["schema_version"] == 4
    s = art["strategies"][0]
    assert s["status"] == "ranked"
    assert s["baseline_params"] == {"fast_period": 18, "slow_period": 50}
    _assert_complete_promotion_baseline(s["promotion_baseline"])
    assert s["promotion_baseline"]["open_strategy"] == {
        "name": "sma_crossover",
        "params": {"fast_period": 18, "slow_period": 50},
    }
    assert s["promotion_baseline"]["open_strategy_present"] is True
    assert s["promotion_baseline"]["user_defaults"] is None
    assert s["promotion_baseline"]["user_defaults_present"] is False
    assert s["promotion_baseline"]["user_close_defaults"] is None
    assert s["promotion_baseline"]["user_close_defaults_present"] is False
    surv = s["survivors"]
    assert surv and "patch" in surv[0]
    assert surv[0]["patch"]["open_strategy"]["name"] == "sma_crossover"
    prog = json.loads((tmp_path / "tune_live.progress.json").read_text())
    assert prog["schema_version"] == 4
    assert prog["phase"] == "done"

    case = "test_stage2_spec_family_size_is_searched_N_not_survivor_count"
    n = s["searched_family_size"]
    assert n == 20, case
    assert s["n_candidates"] < n, case
    spec = json.loads((tmp_path / "suggest.spot-sma-btc.json").read_text())
    assert spec["correction"]["family_size"] == n, case
    assert spec["harnesses"] == ["m1_noise", "m1", "m3", "m5"], case


def test_promotion_baseline_raw_fidelity_with_user_defaults(tmp_path):
    open_block = {
        "name": "sma_crossover",
        "params": {"fast_period": 18},
    }
    user_defaults = {
        "close": {
            "trailing_tp_ratchet": {
                "tp_tiers": [
                    {"atr_multiple": 2.0, "trailing_mult_after": 1.5,
                     "close_fraction": 0.5},
                ],
            },
        },
    }
    cfg = {
        "config_version": 15,
        "user_defaults": user_defaults,
        "strategies": [{
            "id": "spot-sma-btc", "type": "spot", "platform": "binanceus",
            "args": ["sma_crossover", "BTC/USDT", "1d"],
            "open_strategy": open_block,
            "close_strategy": {
                "name": "trailing_tp_ratchet",
                "params": {"use_defaults": True},
            },
            "trailing_stop_atr_mult": 3.0,
        }],
    }
    path = _write_config(tmp_path, cfg)
    file_cfg = json.loads((tmp_path / "config.json").read_text())

    res = tl.tune_strategy(path, "spot-sma-btc", "BTC/USDT", "1d", "spot",
                           load_registry("spot"), _make_args(dry_run=True), {},
                           str(tmp_path))
    baseline = res["promotion_baseline"]
    _assert_complete_promotion_baseline(baseline)
    assert baseline["open_strategy"] == file_cfg["strategies"][0]["open_strategy"]
    assert baseline["user_defaults"] == file_cfg["user_defaults"]
    assert baseline["open_strategy_present"] is True
    assert baseline["user_defaults_present"] is True
    assert baseline["open_strategy"]["params"] == res["baseline_params"]
    defaults = load_registry("spot").STRATEGY_REGISTRY["sma_crossover"]["default_params"]
    eff = tl.effective_params(res["baseline_params"], defaults)
    assert "slow_period" in eff and "slow_period" not in res["baseline_params"]
    assert res["close_strategies"][0]["params"].get("tp_tiers") is not None
    assert baseline["user_defaults"] == user_defaults


def test_promotion_baseline_presence_matrix(tmp_path):
    from run_backtest import load_strategy_config

    def _load(subdir, cfg, sid, **kw):
        d = tmp_path / subdir
        d.mkdir()
        return load_strategy_config(_write_config(d, cfg), sid,
                                    include_promotion_baseline=True, **kw)

    kwargs = _load("args", {
        "config_version": 15,
        "strategies": [{
            "id": "spot-args", "type": "spot", "platform": "binanceus",
            "args": ["sma_crossover", "BTC/USDT", "1d"],
        }],
    }, "spot-args")
    b = kwargs["promotion_baseline"]
    _assert_complete_promotion_baseline(b)
    assert b["open_strategy"] is None and b["open_strategy_present"] is False
    assert b["user_defaults"] is None and b["user_defaults_present"] is False
    assert kwargs["open_strategy"]["name"] == "sma_crossover"

    b = _load("empty_ud", {
        "config_version": 15,
        "user_defaults": {},
        "strategies": [{
            "id": "spot-empty-ud", "type": "spot",
            "args": ["sma_crossover", "BTC/USDT", "1d"],
            "open_strategy": {"name": "sma_crossover", "params": {}},
        }],
    }, "spot-empty-ud")["promotion_baseline"]
    assert b["user_defaults"] == {} and b["user_defaults_present"] is True

    b = _load("null_open", {
        "config_version": 15,
        "strategies": [{
            "id": "spot-null-open", "type": "spot",
            "args": ["sma_crossover", "BTC/USDT", "1d"],
            "open_strategy": None,
        }],
    }, "spot-null-open")["promotion_baseline"]
    assert b["open_strategy"] is None and b["open_strategy_present"] is True

    kwargs = _load("empty_name", {
        "config_version": 15,
        "strategies": [{
            "id": "spot-empty-name", "type": "spot",
            "args": ["sma_crossover", "BTC/USDT", "1d"],
            "open_strategy": {"name": "", "params": {"fast_period": 18}},
        }],
    }, "spot-empty-name")
    b = kwargs["promotion_baseline"]
    assert b["open_strategy"] == {"name": "", "params": {"fast_period": 18}}
    assert kwargs["open_strategy"]["name"] == "sma_crossover"

    legacy = {
        "trailing_tp_ratchet": {
            "tp_tiers": [
                {"atr_multiple": 2.0, "trailing_mult_after": 1.5,
                 "close_fraction": 0.5},
            ],
        },
    }
    b = _load("legacy", {
        "config_version": 15,
        "user_close_defaults": legacy,
        "strategies": [{
            "id": "hl-legacy", "type": "perps", "platform": "hyperliquid",
            "args": ["tema_cross_bd", "BTC", "1h"],
            "open_strategy": {"name": "tema_cross_bd", "params": {}},
            "trailing_stop_atr_mult": 3.0,
            "close_strategy": {
                "name": "trailing_tp_ratchet",
                "params": {"use_defaults": True},
            },
        }],
    }, "hl-legacy", inject_user_defaults=True)["promotion_baseline"]
    assert b["user_defaults"] is None and b["user_defaults_present"] is False
    assert b["user_close_defaults"] == legacy
    assert b["user_close_defaults_present"] is True


def test_promotion_baseline_deepcopy_no_alias(tmp_path, subtests):
    with subtests.test("test_promotion_baseline_deepcopy_no_alias"):
        case_path = tmp_path / "test_promotion_baseline_deepcopy_no_alias"
        case_path.mkdir()
        from run_backtest import load_strategy_config
        path = _write_config(case_path, _sma_config(
            params={"fast_period": 18, "slow_period": 50}))
        kwargs = load_strategy_config(path, "spot-sma-btc",
                                      include_promotion_baseline=True)
        baseline = kwargs["promotion_baseline"]
        baseline["open_strategy"]["params"]["fast_period"] = 999
        baseline["open_strategy"]["name"] = "mutated"
        assert kwargs["open_strategy"]["params"]["fast_period"] == 18
        assert kwargs["open_strategy"]["name"] == "sma_crossover"
        res = tl.tune_strategy(path, "spot-sma-btc", "BTC/USDT", "1d", "spot",
                               load_registry("spot"), _make_args(dry_run=True), {},
                               str(case_path))
        res["promotion_baseline"]["open_strategy"]["params"]["fast_period"] = 111
        assert res["baseline_params"]["fast_period"] == 18
    with subtests.test("test_promotion_baseline_opt_in_spread_contract"):
        case_path = tmp_path / "test_promotion_baseline_opt_in_spread_contract"
        case_path.mkdir()
        from run_backtest import load_strategy_config
        path = _write_config(case_path, _sma_config())
        kwargs = load_strategy_config(path, "spot-sma-btc")
        assert "promotion_baseline" not in kwargs
        kwargs_flag = load_strategy_config(path, "spot-sma-btc",
                                           include_promotion_baseline=True)
        assert "promotion_baseline" in kwargs_flag
        _assert_complete_promotion_baseline(kwargs_flag["promotion_baseline"])


def test_constraint_invalid_combos_dropped_on_skip_path(tmp_path, monkeypatch, subtests):
    monkeypatch.setattr(tl, "run_stage2", _canned_stage2)
    monkeypatch.setattr(tl, "load_cached_data",
                        lambda *a, **k: (_ for _ in ()).throw(
                            AssertionError("short skips stage 1 — no data fetch")))
    cases = [
        ("explicit_grid", {"fast_period": 18, "slow_period": 50},
         _make_args(param=["fast_period=30,45,60", "slow_period=40,50"]),
         "3 constraint-invalid", 4),
        ("auto_neighborhood", {"fast_period": 40, "slow_period": 50},
         _make_args(neighborhood_steps=1, step_frac=0.25), "constraint-invalid", None),
    ]
    for case_id, params, args, note, family in cases:
        with subtests.test(case=case_id):
            case_dir = tmp_path / case_id
            case_dir.mkdir()
            cfg = {"config_version": 15, "strategies": [{
                "id": "hl-sma-short", "type": "perps", "platform": "hyperliquid",
                "args": ["sma_crossover", "BTC/USDT", "1d"], "direction": "short",
                "open_strategy": {"name": "sma_crossover", "params": params},
            }]}
            path = _write_config(case_dir, cfg)
            res = tl.tune_strategy(path, "hl-sma-short", "BTC/USDT", "1d", "spot",
                                   load_registry("spot"), args, {}, str(case_dir))
            assert res["status"] == "ranked"
            assert any(note in n for n in res["notes"])
            assert res["n_candidates"] == res["searched_family_size"]
            if family is not None:
                assert res["searched_family_size"] == family
                assert res["n_candidates"] == family
            spec = json.loads((case_dir / "suggest.hl-sma-short.json").read_text())
            for c in spec["candidates"]:
                p = c["candidate"]["params"]
                assert p["fast_period"] < p["slow_period"]


def _hl_perps_both_config(tmp_path):
    cfg = {"config_version": 15, "strategies": [{
        "id": "hl-sma-both", "type": "perps", "platform": "hyperliquid",
        "args": ["sma_crossover", "BTC/USDT", "1d"], "direction": "both",
        "open_strategy": {"name": "sma_crossover", "params": {"fast_period": 18, "slow_period": 50}},
        "close_strategy": {"name": "tiered_tp_atr", "params": {"tp_tiers": [
            {"atr_multiple": 2.0, "close_fraction": 1.0}]}},
    }]}
    return _write_config(tmp_path, cfg)


def test_stage1_funding_fetch_error_is_stage1_error(tmp_path, monkeypatch):
    monkeypatch.setattr(tl, "load_cached_data", lambda *a, **k: _synthetic_df())

    def _raise(*a, **k):
        raise ConnectionError("boom")

    def _fail_search(*a, **k):
        raise AssertionError("stage-1 search ran")

    monkeypatch.setattr("funding_fetcher.load_cached_funding", _raise)
    monkeypatch.setattr(tl, "walk_forward_optimize", _fail_search)
    res = tl.tune_strategy(
        _hl_perps_both_config(tmp_path), "hl-sma-both", "BTC/USDT", "1d", "spot",
        load_registry("spot"), _make_args(), {}, str(tmp_path))
    assert res["status"] == "stage1_error"
    assert "boom" in res["error"]


def test_stage1_leading_gap_records_trimmed_start(tmp_path, monkeypatch):
    monkeypatch.setattr(tl, "load_cached_data", lambda *a, **k: _synthetic_df())

    def _late_only(coin, start_date, end_date=None, **kwargs):
        hours = pd.date_range("2025-06-08", "2025-06-09", freq="1h", tz="UTC")
        ms = (hours.as_unit("ns").asi8 // 1_000_000).astype("int64")
        return pd.DataFrame({"timestamp": ms, "rate": 0.0})

    def _fail_search(*a, **k):
        raise AssertionError("stage-1 search ran")

    monkeypatch.setattr("funding_fetcher.load_cached_funding", _late_only)
    monkeypatch.setattr(tl, "walk_forward_optimize", _fail_search)
    res = tl.tune_strategy(
        _hl_perps_both_config(tmp_path), "hl-sma-both", "BTC/USDT", "1d", "spot",
        load_registry("spot"), _make_args(), {}, str(tmp_path))
    assert res["status"] == "stage1_error"
    assert "continuous funding history" in res["error"]
    assert "funding fetch failed" not in res["error"]
    bars = int(res["error"].split("leaves only ", 1)[1].split(" ", 1)[0])
    assert bars < tl.MIN_STAGE1_BARS
    kept = res["error"].split("the kept start is ", 1)[1].rstrip(".")
    assert kept != "None"
    pd.Timestamp(kept)


def test_disjoint_slice_no_data_refuses(monkeypatch):
    small = pd.DataFrame(
        {"open": 100.0, "high": 101.0, "low": 99.0, "close": 100.0, "volume": 1000.0},
        index=pd.date_range("2025-05-20", "2026-01-01", freq="1D"))
    monkeypatch.setattr(tl, "load_cached_data", lambda *a, **k: small)
    with pytest.raises(ValueError, match="disjoint slice leaves only"):
        tl.run_stage1("sma_crossover", {"fast_period": [10, 20]},
                      {"direction": "long"}, "BTC/USDT", "1d", "spot",
                      "2025-06-10", 5, 1000.0, "sharpe_ratio", False)


def test_config_strategy_entries_trade_timeframe_and_ordered_subset(tmp_path):
    cfg = {"config_version": 15, "regime": {"enabled": True, "timeframe": "1d"},
           "strategies": [{"id": "s", "type": "spot",
                           "args": ["sma_crossover", "BTC/USDT", "4h"],
                           "open_strategy": {"name": "sma_crossover", "params": {}}}]}
    path = _write_config(tmp_path, cfg)
    entries = tl.config_strategy_entries(path, None)
    assert entries == [("s", "BTC/USDT", "4h", "spot")], \
        "test_config_strategy_entries_uses_trade_timeframe_not_regime"

    cfg = _sma_config(sid="first")
    second = dict(cfg["strategies"][0])
    second["id"] = "second"
    second["args"] = ["sma_crossover", "ETH/USDT", "1h"]
    cfg["strategies"].append(second)
    path = _write_config(tmp_path, cfg)

    entries = tl.config_strategy_entries(path, ["second", "first"])

    assert entries == [
        ("second", "ETH/USDT", "1h", "spot"),
        ("first", "BTC/USDT", "1d", "spot"),
    ], "test_config_strategy_entries_accepts_ordered_strategy_subset"


def test_main_auto_resolves_mixed_registry_per_strategy(tmp_path, monkeypatch):
    cfg = _sma_config(sid="spot-one")
    perps = dict(cfg["strategies"][0])
    perps.update({
        "id": "perps-one",
        "type": "perps",
        "platform": "hyperliquid",
        "args": ["breakout", "ETH", "1h"],
        "open_strategy": {"name": "breakout", "params": {}},
    })
    cfg["strategies"].append(perps)
    path = _write_config(tmp_path, cfg)
    loaded = []
    tuned = []

    def fake_load_registry(registry):
        loaded.append(registry)
        return types.SimpleNamespace(name=registry)

    def fake_tune(config_path, sid, symbol, timeframe, registry, reg_mod,
                  args, overrides, out_dir):
        tuned.append((sid, registry, reg_mod.name))
        return {"strategy_id": sid, "status": "dry_run"}

    monkeypatch.setattr(tl, "load_registry", fake_load_registry)
    monkeypatch.setattr(tl, "tune_strategy", fake_tune)
    rc = tl.main(["--config", path, "--out-dir", str(tmp_path),
                  "--json", str(tmp_path / "mixed.json"), "--dry-run"])

    assert rc == 0
    assert loaded == ["spot", "futures"]
    assert tuned == [
        ("spot-one", "spot", "spot"),
        ("perps-one", "futures", "futures"),
    ]


def test_unsupported_live_shapes_are_skipped_and_a_dormant_regime_is_not(tmp_path, subtests):
    cases = [
        ("regime_timeframe_mismatch", {
            "config_version": 15,
            "regime": {"enabled": True, "timeframe": "1d", "period": 14},
            "strategies": [{"id": "hl-sma", "type": "perps", "platform": "hyperliquid",
                            "args": ["sma_crossover", "BTC/USDT", "4h"],
                            "allowed_regimes": ["trending_up"],
                            "open_strategy": {"name": "sma_crossover", "params": {}}}]},
         "hl-sma", "4h", "unsupported", "unsupported_regime_timeframe_mismatch", True),
        ("regime_disabled_stale_timeframe", {
            "config_version": 15,
            "regime": {"enabled": False, "timeframe": "1d"},
            "strategies": [{"id": "s", "type": "spot",
                            "args": ["sma_crossover", "BTC/USDT", "4h"],
                            "open_strategy": {"name": "sma_crossover", "params": {}}}]},
         "s", "4h", "dry_run", None, False),
        ("wilder_atr_method", {
            "config_version": 15, "atr_method": "wilder",
            "strategies": [{"id": "hl-sma", "type": "perps", "platform": "hyperliquid",
                            "args": ["sma_crossover", "BTC/USDT", "1d"],
                            "open_strategy": {"name": "sma_crossover", "params": {}}}]},
         "hl-sma", "1d", "unsupported", "unsupported_atr_method:wilder", False),
        ("stop_owner", {
            "config_version": 15,
            "strategies": [{"id": "hl-sma", "type": "perps", "platform": "hyperliquid",
                            "args": ["sma_crossover", "BTC/USDT", "1d"],
                            "open_strategy": {"name": "sma_crossover", "params": {}},
                            "stop_loss_pct": 0.05}]},
         "hl-sma", "1d", "unsupported", "unsupported_stop:stop_loss_pct", False),
    ]
    for case_id, cfg, sid, tf, status, reason, prefix in cases:
        with subtests.test(case=case_id):
            case_dir = tmp_path / case_id
            case_dir.mkdir()
            path = _write_config(case_dir, cfg)
            res = tl.tune_strategy(path, sid, "BTC/USDT", tf, "spot",
                                   load_registry("spot"), _make_args(dry_run=True), {},
                                   str(case_dir))
            assert res["status"] == status
            if prefix:
                assert res["reason"].startswith(reason)
            elif reason is not None:
                assert res["reason"] == reason


def test_override_grid_counts_toward_searched_family(tmp_path, monkeypatch):
    monkeypatch.setattr(tl, "load_cached_data", lambda *a, **k: _synthetic_df())
    monkeypatch.setattr(tl, "run_stage2", _canned_stage2)
    path = _write_config(tmp_path, _sma_config())
    args = _make_args(param=["fast_period=10,12,14", "slow_period=40,60"])
    res = tl.tune_strategy(path, "spot-sma-btc", "BTC/USDT", "1d", "spot",
                           load_registry("spot"), args, {}, str(tmp_path))
    assert res["status"] == "ranked"
    assert res["searched_family_size"] == 7
    assert res["neighborhood"]["fast_period"] == [10, 12, 14]


def test_family_size_covers_baseline_against_real_bh_guard(tmp_path, monkeypatch):
    def stage2_with_real_guard(spec_path, out_json, out_dir, jobs, funding_mode="charge"):
        spec = json.loads(open(spec_path).read())
        fam = spec["correction"]["family_size"]
        n_cand = len(spec["candidates"])
        assert fam >= n_cand, f"family_size {fam} < candidate count {n_cand}"
        auto_suggest.apply_family_correction(
            [{"p": 0.5} for _ in range(n_cand)], 0.05, family_size=fam)
        ranked = [{"key": c["key"], "verdict": "incumbent_stands",
                   "candidate": c["candidate"], "evidence": {}, "limitations": []}
                  for c in spec["candidates"]]
        return {"correction": {"m": fam, "tests_run": n_cand, "n_survivors": 0},
                "ranked": ranked, "_exit_code": 0}
    monkeypatch.setattr(tl, "run_stage2", stage2_with_real_guard)
    cfg = {"config_version": 15, "strategies": [{
        "id": "hl-rsi-short", "type": "perps", "platform": "hyperliquid",
        "args": ["rsi", "BTC/USDT", "1d"], "direction": "short",
        "open_strategy": {"name": "rsi", "params": {"period": 14}},
    }]}
    path = _write_config(tmp_path, cfg)
    args = _make_args(param=["period=10,20,28"])
    res = tl.tune_strategy(path, "hl-rsi-short", "BTC/USDT", "1d", "spot",
                           load_registry("spot"), args, {}, str(tmp_path))
    assert res["status"] == "ranked"
    assert res["searched_family_size"] >= res["n_candidates"]


_LAUNCH_CONTRACT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "testdata",
                                "tune_live_launch_contract.json")


def _launch_contract_cases():
    with open(_LAUNCH_CONTRACT) as fh:
        doc = json.load(fh)
    assert doc["schema"] == "tune_live_launch_contract/v1"
    return doc["cases"]


@pytest.mark.parametrize("case", _launch_contract_cases(), ids=lambda c: c["name"])
def test_launch_contract_matches_scheduler_fixture(case):
    args = types.SimpleNamespace(dimension=None, param=None)
    sid = "spot-a"
    if case.get("omit_entry"):
        worker_input = {}
    elif case["go"]["accept"]:
        worker_input = {sid: case["go"]["persisted"]}
    else:
        worker_input = {sid: case["entry"]}
    want = case["worker"]
    if want["accept"]:
        dimension, _ = tl.resolve_dimension(sid, args, worker_input)
        assert dimension == want["dimension"]
        if want.get("raw_entry_also_accepted"):
            raw_dimension, _ = tl.resolve_dimension(sid, args, {sid: case["entry"]})
            assert raw_dimension == want["dimension"]
    else:
        with pytest.raises(ValueError, match=re.escape(want["error"])):
            tl.resolve_dimension(sid, args, worker_input)
