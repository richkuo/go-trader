import copy
import importlib.util
import json
import os
import re
import sys

import pytest

REPO = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), ".."))
SCHEDULER = os.path.join(REPO, "scheduler")


def _load(module_name, *parts):
    spec = importlib.util.spec_from_file_location(module_name, os.path.join(REPO, *parts))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


OPEN_REGISTRY = _load("_parity_open_registry", "shared_strategies", "open", "registry.py")
CLOSE_REGISTRY = _load("_parity_close_registry", "shared_strategies", "close", "registry.py")


def _go_source(name):
    with open(os.path.join(SCHEDULER, name)) as fh:
        return fh.read()


def _go_block(source, header):
    start = source.index(header) + len(header)
    end = source.index("\n}\n", start)
    return source[start:end]


def _go_string_consts(source):
    return dict(re.findall(r'^\s*(\w+)\s*=\s*"([^"]*)"\s*$', source, re.M))


def go_no_edge_metadata():
    source = _go_source("edge_status.go")
    consts = _go_string_consts(source)
    block = _go_block(source, "var noEdgeStrategies = map[string]noEdgeEvidence{")
    out = {}
    for name, src, ref in re.findall(r'^\s*"(\w+)":\s*\{"(\w+)",\s*("[^"]*"|\w+)\},\s*$', block, re.M):
        out[name] = (src, ref.strip('"') if ref.startswith('"') else consts[ref])
    return out


def go_registered_platforms():
    block = _go_block(_go_source("init.go"), "var registeredOpenStrategyPlatforms = map[string][]string{")
    return {name: tuple(re.findall(r'"(\w+)"', plats))
            for name, plats in re.findall(r'^\s*"(\w+)":\s*\{([^}]*)\},\s*$', block, re.M)}


def go_short_names():
    block = _go_block(_go_source("init.go"), "var knownShortNames = map[string]string{")
    return dict(re.findall(r'^\s*"(\w+)":\s*"(\w+)",\s*$', block, re.M))


def go_bidirectional_perps():
    block = _go_block(_go_source("init.go"), "var bidirectionalPerpsStrategies = map[string]bool{")
    entries = re.findall(r'^\s*"(\w+)":\s*(true|false),\s*$', block, re.M)
    assert len(entries) == len([line for line in block.splitlines() if line.strip()]), (
        "unparsed line in bidirectionalPerpsStrategies")
    return {name: True for name, value in entries if value == "true"}


def go_v20_former_research_strategies():
    block = _go_block(_go_source("config_migration_v20.go"), "var v20FormerResearchStrategies = map[string]struct{}{")
    entries = re.findall(r'^\s*"(\w+)":\s*\{\},\s*$', block, re.M)
    assert len(entries) == len([line for line in block.splitlines() if line.strip()]), (
        "unparsed line in v20FormerResearchStrategies")
    return set(entries)


def go_fixed_interval_defaults():
    block = _go_block(_go_source("fixed_interval_strategies.go"),
                      "var fixedIntervalStrategyDefaults = map[string]int64{")
    entries = re.findall(r'^\s*"(\w+)":\s*([0-9_]+),\s*$', block, re.M)
    assert len(entries) == len([line for line in block.splitlines() if line.strip()]), (
        "unparsed line in fixedIntervalStrategyDefaults")
    return {name: int(value.replace("_", "")) for name, value in entries}


def python_fixed_interval_defaults():
    return {
        name: entry["default_params"]["expected_interval_ms"]
        for name, entry in OPEN_REGISTRY.STRATEGIES.items()
        if "expected_interval_ms" in entry["default_params"]
    }


def python_short_entries():
    return {name: True for name in OPEN_REGISTRY.short_entry_strategies()}


def go_close_owned_keys():
    block = _go_block(_go_source("config_migration.go"),
                      "var closeStrategyOwnedKeys = map[string]map[string]struct{}{")
    return {name: set(re.findall(r'"(\w+)":\s*\{\}', keys))
            for name, keys in re.findall(r'^\s*"(\w+)":\s*\{(.*)\},\s*$', block, re.M)}


def python_no_edge_metadata():
    return {
        name: (entry["edge_source"], entry["edge_ref"])
        for name, entry in OPEN_REGISTRY.STRATEGIES.items()
        if entry.get("edge_status") == OPEN_REGISTRY.EDGE_STATUS_NO_EDGE
    }


def python_registered_platforms():
    return {name: tuple(entry["platforms"]) for name, entry in OPEN_REGISTRY.STRATEGIES.items()}


def mapping_mismatches(go, py):
    problems = []
    for name in sorted(set(go) | set(py)):
        if name not in go:
            problems.append(f"{name}: in Python, missing from Go")
        elif name not in py:
            problems.append(f"{name}: in Go, missing from Python")
        elif go[name] != py[name]:
            problems.append(f"{name}: Go {go[name]!r} != Python {py[name]!r}")
    return problems


def test_go_no_edge_metadata_equals_python_registry():
    go, py = go_no_edge_metadata(), python_no_edge_metadata()
    assert len(py) == 73
    assert mapping_mismatches(go, py) == []
    assert OPEN_REGISTRY.DISCOVERY_HIDDEN_STRATEGIES == frozenset(py)
    for source, ref in py.values():
        assert source in OPEN_REGISTRY.VALID_EDGE_SOURCES
        assert os.path.isfile(os.path.join(REPO, ref)), ref


def test_metadata_parity_detects_a_removed_name_or_changed_field(subtests):
    go, py = go_no_edge_metadata(), python_no_edge_metadata()
    for side in ("go", "python"):
        with subtests.test(side=side):
            target = go if side == "go" else py
            removed = copy.deepcopy(target)
            removed.pop("awesome_oscillator")
            changed = copy.deepcopy(target)
            changed["rsi"] = ("unvalidated", changed["rsi"][1])
            moved = copy.deepcopy(target)
            moved["vortex_trend"] = (moved["vortex_trend"][0], "docs/research/fee-audit-m5.md")
            for mutated in (removed, changed, moved):
                pair = (mutated, py) if side == "go" else (go, mutated)
                assert len(mapping_mismatches(*pair)) == 1


def go_production_refused():
    source = _go_source("production_refusal.go")
    block = _go_block(source, "var productionRefusedStrategies = map[string]string{")
    consts = {
        "cumulativeVolumeDeltaStrategyName": _go_string_consts(_go_source("market_feed_trades.go"))[
            "cumulativeVolumeDeltaStrategyName"],
        "bitcoinLeadLagStrategyName": _go_string_consts(_go_source("bitcoin_lead_lag_feed.go"))[
            "bitcoinLeadLagStrategyName"],
        "volumeProfileReclaimStrategyName": _go_string_consts(_go_source("market_feed_profile.go"))[
            "volumeProfileReclaimStrategyName"],
    }
    out = {}
    for key, ref in re.findall(r'^\s*(\w+|"\w+"):\s*"([^"]*)",\s*$', block, re.M):
        out[key.strip('"') if key.startswith('"') else consts[key]] = ref
    assert len(out) == len([line for line in block.splitlines() if line.strip()]), "unparsed productionRefusedStrategies line"
    return out


def test_go_production_refusal_equals_python_registry():
    go = go_production_refused()
    py = {name: OPEN_REGISTRY.STRATEGIES[name]["edge_ref"] for name in OPEN_REGISTRY.production_refused_strategies()}
    assert py == {
        "cumulative_volume_delta_divergence": "backtest/candidates/cumulative_volume_delta_divergence_1638/REPORT.md",
        "bitcoin_lead_lag": "backtest/candidates/bitcoin_lead_lag_1640/REPORT.md",
        "macro_event_breakout": "backtest/candidates/macro_event_breakout_1654/REPORT.md",
        "volume_profile_reclaim": "backtest/candidates/volume_profile_reclaim_1665/REPORT.md",
        "perpetual_premium_reversion": "backtest/candidates/perpetual_premium_reversion_1639/REPORT.md",
        "order_book_imbalance": "backtest/candidates/order_book_imbalance_1635/REPORT.md",
        "inventory_market_making": "backtest/candidates/inventory_market_making_1636/REPORT.md",
        "sweep_absorption_ifvg": "backtest/candidates/sweep_absorption_ifvg_2010/REPORT.md",
    }
    assert go == py
    for name in py:
        assert OPEN_REGISTRY.STRATEGIES[name]["edge_status"] == OPEN_REGISTRY.EDGE_STATUS_NO_EDGE


def go_trade_flow_strategy_names():
    block = _go_block(_go_source("market_feed_trades.go"), "var tradeFlowStrategyNames = map[string]bool{")
    entries = re.findall(r'^\s*"(\w+)":\s*true,\s*$', block, re.M)
    assert len(entries) == len([line for line in block.splitlines() if line.strip()]), (
        "unparsed line in tradeFlowStrategyNames")
    return set(entries)


def test_trade_flow_strategy_set_is_one_set_in_go_the_check_script_and_the_backtester():
    market_payload = _load("_parity_market_payload", "shared_tools", "market_payload.py")
    py = set(market_payload.TRADE_FLOW_STRATEGIES)
    assert py == {"cumulative_volume_delta_divergence", "sweep_absorption_ifvg"}
    assert go_trade_flow_strategy_names() == py
    for name in py:
        assert OPEN_REGISTRY.STRATEGIES[name]["production_refused"] is True
    for rel in (("shared_scripts", "check_hyperliquid.py"), ("backtest", "run_backtest.py")):
        source = open(os.path.join(REPO, *rel)).read()
        assert "TRADE_FLOW_STRATEGIES" in source, rel
        assert '"cumulative_volume_delta_divergence"}' not in source, rel


def test_sweep_absorption_support_equals_the_go_parity_fixture():
    sys.path.insert(0, os.path.join(REPO, "shared_tools"))
    sys.path.insert(0, os.path.join(REPO, "shared_strategies", "open"))
    module = _load("_parity_sweep_absorption", "shared_strategies", "open", "sweep_absorption_ifvg.py")
    with open(os.path.join(SCHEDULER, "testdata", "sweep_absorption_support_parity.json")) as fh:
        doc = json.load(fh)
    assert doc["schema"] == "sweep_absorption_support_parity/1"
    defaults = OPEN_REGISTRY.STRATEGIES["sweep_absorption_ifvg"]["default_params"]
    assert defaults == module.DEFAULT_PARAMS
    for case in doc["cases"]:
        if "error_contains" in case:
            with pytest.raises(ValueError, match=re.escape(case["error_contains"])):
                module.support_for_params(case["params"])
            continue
        got = module.support_for_params(case["params"])
        assert {k: got[k] for k in case["support"]} == case["support"], case["name"]
        assert set(case["support"]) == set(got), case["name"]
    source = _go_source("sweep_absorption_ifvg.go")
    for key, value in (("session_start_hour_utc", 0), ("session_end_hour_utc", 8), ("sweep_window", 24),
                       ("max_sweep_bars", 6), ("gap_window", 12), ("confirm_window", 6), ("setup_expiry", 12),
                       ("expected_interval_ms", "300_000")):
        assert re.search(rf'\{{"{key}", {value}, ', source), key
        assert defaults[key] == int(str(value).replace("_", "")), key


def test_v20_auto_acknowledgement_exclusions_are_registered_no_edge_names():
    excluded = go_v20_former_research_strategies()
    assert "chande_momentum" in excluded
    assert excluded <= set(python_no_edge_metadata())


def test_go_fixed_interval_defaults_equal_python_registry():
    go, py = go_fixed_interval_defaults(), python_fixed_interval_defaults()
    assert py.get("chande_momentum") == 3_600_000
    assert go == py


def test_go_calendar_training_default_equals_python_registry():
    source = _go_source("calendar_conditioned_entry_config.go")
    match = re.search(r"^\s*calendarConditionedEntryDefaultTrainingBars\s*=\s*([0-9_]+)\s*$", source, re.M)
    assert match, "calendarConditionedEntryDefaultTrainingBars not found"
    py = OPEN_REGISTRY.STRATEGIES["calendar_conditioned_entry"]["default_params"]["training_bars"]
    assert int(match.group(1).replace("_", "")) == py


def go_premium_lookback_bounds():
    source = _go_source("market_feed_premium.go")
    out = {}
    for key, name in (("default", "perpetualPremiumDefaultLookback"), ("max", "perpetualPremiumMaxLookback")):
        match = re.search(rf"^\s*{name}\s*=\s*([0-9_]+)\s*$", source, re.M)
        assert match, f"{name} not found"
        out[key] = int(match.group(1).replace("_", ""))
    return out


def python_premium_lookback_bounds():
    entry = OPEN_REGISTRY.STRATEGIES["perpetual_premium_reversion"]
    maxima = [int(m.group(1)) for c in entry["constraints"]
              for m in [re.fullmatch(r"\s*lookback_samples\s*<=\s*([0-9]+)\s*", c)] if m]
    assert len(maxima) == 1, f"expected one lookback_samples upper bound in constraints, got {maxima}"
    return {"default": entry["default_params"]["lookback_samples"], "max": maxima[0]}


def test_go_premium_lookback_default_and_maximum_equal_python_registry():
    go, py = go_premium_lookback_bounds(), python_premium_lookback_bounds()
    assert py == {"default": 30, "max": 720}
    assert go == py


def refused_in_both_languages():
    return set(go_production_refused()) & set(OPEN_REGISTRY.production_refused_strategies())


def unpromoted_absence(problems, names):
    return [p for p in problems if not any(p == f"{n}: in Python, missing from Go" for n in names)]


def research_scalar_names():
    return {name for name in OPEN_REGISTRY.production_refused_strategies()
            if not OPEN_REGISTRY.STRATEGIES[name].get("quote")}


def test_go_bidirectional_perps_equal_python_short_entries():
    go, py = go_bidirectional_perps(), python_short_entries()
    assert py
    assert mapping_mismatches(go, py) == []
    assert research_scalar_names() and research_scalar_names() <= set(go)
    for name in OPEN_REGISTRY.quote_capabilities():
        assert name not in go and name not in py


def test_short_entry_parity_detects_a_removed_name(subtests):
    go, py = go_bidirectional_perps(), python_short_entries()
    for side in ("go", "python"):
        with subtests.test(side=side):
            target = go if side == "go" else py
            removed = copy.deepcopy(target)
            removed.pop("awesome_oscillator")
            pair = (removed, py) if side == "go" else (go, removed)
            assert unpromoted_absence(mapping_mismatches(*pair), refused_in_both_languages()) == [
                "awesome_oscillator: in Python, missing from Go" if side == "go"
                else "awesome_oscillator: in Go, missing from Python"
            ]


def _scratch_registry():
    return _load("_parity_scratch_open_registry", "shared_strategies", "open", "registry.py")


def _noop(df):
    return df


def test_register_requires_bool_short_entries(subtests):
    for value in ["missing", 1, 0, None, "true"]:
        with subtests.test(value=value):
            scratch_registry = _scratch_registry()
            kwargs = {"style": "other"} if value == "missing" else {"short_entries": value, "style": "other"}
            before = set(scratch_registry.STRATEGIES)
            with pytest.raises((TypeError, ValueError), match="short_entries"):
                scratch_registry.register("_scratch", "scratch", {}, **kwargs)(_noop)
            assert set(scratch_registry.STRATEGIES) == before


def test_register_rejects_inconsistent_short_entries(subtests):
    for index, case in enumerate([
        {"platforms": ("spot",), "short_entries": True},
        {"default_params": {"allow_short": True}, "short_entries": False},
        {"variants": {"futures": {"default_params": {"allow_short": True}}}, "short_entries": False},
    ]):
        with subtests.test(case=f"kwargs{index}"):
            scratch_registry = _scratch_registry()
            kwargs = {"default_params": {"allow_short": False}, "style": "other", **case}
            before = set(scratch_registry.STRATEGIES)
            with pytest.raises(ValueError, match="short_entries"):
                scratch_registry.register("_scratch", "scratch", **kwargs)(_noop)
            assert set(scratch_registry.STRATEGIES) == before


def test_register_stores_declared_short_entries(subtests):
    for short_entries in [True, False]:
        with subtests.test(short_entries=short_entries):
            scratch_registry = _scratch_registry()
            scratch_registry.register("_scratch", "scratch", {"allow_short": short_entries},
                                      short_entries=short_entries, style="other")(_noop)
            assert scratch_registry.STRATEGIES["_scratch"]["short_entries"] is short_entries
            assert ("_scratch" in scratch_registry.short_entry_strategies()) is short_entries


def test_go_registered_platforms_equal_python_registry():
    go, py = go_registered_platforms(), python_registered_platforms()
    assert len(py) == len(OPEN_REGISTRY.STRATEGIES)
    assert mapping_mismatches(go, py) == []


def test_every_registered_open_strategy_has_a_unique_short_name():
    short = go_short_names()
    assert set(OPEN_REGISTRY.STRATEGIES) <= set(short)
    values = list(short.values())
    assert len(values) == len(set(values))


def go_research_paper_route():
    source = _go_source("research_admission.go")
    consts = {}
    for text in (_go_source("hl_batch.go"), source):
        consts.update(re.findall(r'^\s*(?:const\s+)?(\w+)\s*=\s*"([^"]*)"\s*$', text, re.M))
    block = _go_block(source, "var researchPaperRouteStrategies = map[string]bool{")
    names = set()
    for line in block.splitlines():
        line = line.strip()
        if not line:
            continue
        m = re.match(r'^"(\w+)":\s*true,$', line)
        assert m, f"unparsed line in researchPaperRouteStrategies: {line!r}"
        names.add(m.group(1))
    script = re.search(r"^\s*researchRouteScript\s*=\s*(\w+|\"[^\"]*\")\s*$", source, re.M)
    assert script, "researchRouteScript is not declared as a constant"
    script_value = script.group(1).strip('"') if script.group(1).startswith('"') else consts[script.group(1)]
    feeds = re.search(r"^var researchRouteMarketFeeds = \[\]string\{([^}]*)\}$", source, re.M)
    assert feeds, "researchRouteMarketFeeds is not declared as a string slice"
    route = {"platform": consts["researchRoutePlatform"], "type": consts["researchRouteType"],
             "script": script_value, "market_feeds": re.findall(r'"(\w+)"', feeds.group(1))}
    hold = {"reason": consts["quoteEngineHoldReason"], "tracking_url": consts["quoteEngineHoldTrackingURL"]}
    return names, route, hold


def test_go_research_paper_route_and_quote_engine_hold_equal_python_registry():
    names, route, hold = go_research_paper_route()
    py = {name for name, entry in OPEN_REGISTRY.STRATEGIES.items() if entry.get("paper_route")}
    assert names == py == set(OPEN_REGISTRY.production_refused_strategies())
    assert route == OPEN_REGISTRY.RESEARCH_PAPER_ROUTE
    for name in py:
        assert OPEN_REGISTRY.research_paper_route(name) == route
    assert hold == OPEN_REGISTRY.QUOTE_ENGINE_HOLD


def test_go_native_close_names_mirror_python_close_registry():
    owned = go_close_owned_keys()
    assert set(owned) == set(CLOSE_REGISTRY.STRATEGIES) | {"tp_at_pct"}
    for name, entry in CLOSE_REGISTRY.STRATEGIES.items():
        missing = set(entry["default_params"]) - owned[name]
        assert missing == set(), (
            f"close strategy {name!r} has default_params {sorted(missing)} missing from "
            "closeStrategyOwnedKeys; legacy migrations would route those params to the open ref")
    assert set(owned) & set(OPEN_REGISTRY.STRATEGIES) == set()


def go_research_only_closes():
    block = _go_block(_go_source("quote_config.go"), "var researchOnlyCloseStrategies = map[string]bool{")
    names = set()
    for line in block.splitlines():
        line = line.strip()
        if not line:
            continue
        m = re.match(r"^(\w+|\"\w+\"):\s*true,$", line)
        assert m, f"unparsed line in researchOnlyCloseStrategies: {line!r}"
        names.add(m.group(1).strip('"'))
    consts = _go_string_consts(_go_source("quote_config.go"))
    return {consts.get(n, n) for n in names}


def test_go_research_only_closes_equal_python_close_registry():
    go = go_research_only_closes()
    py = CLOSE_REGISTRY.research_only_close_names()
    assert go == py == {"inventory_quote_exit"}
    for name in py:
        for platform in CLOSE_REGISTRY.VALID_PLATFORMS:
            assert name not in CLOSE_REGISTRY.build_close_registry(platform)
        with pytest.raises(ValueError, match="research-only"):
            CLOSE_REGISTRY.evaluate(name, {}, {}, {})


def go_quote_capabilities():
    block = _go_block(_go_source("quote_config.go"), "var quoteCapabilityStrategies = map[string]quoteCapabilitySpec{")
    out = {}
    for line in block.splitlines():
        line = line.strip()
        if not line:
            continue
        m = re.match(r'^"(\w+)":\s*\{Version:\s*(\w+),\s*Validate:\s*(\w+)\},$', line)
        assert m, f"unparsed line in quoteCapabilityStrategies: {line!r}"
        out[m.group(1)] = (m.group(2), m.group(3))
    return out


def go_quote_policy_spec():
    source = _go_source("quote_policy_spec.go")
    blocks = re.findall(r"^const quotePolicySpecJSON = `([^`]*)`$", source, re.M | re.S)
    assert len(blocks) == 1, "quotePolicySpecJSON must be declared exactly once"
    return json.loads(blocks[0])


def test_go_quote_capabilities_equal_python_registry():
    go = go_quote_capabilities()
    py = OPEN_REGISTRY.quote_capabilities()
    assert set(go) == set(py) == {"inventory_market_making"}
    assert go["inventory_market_making"] == ("quotePolicySpecVersion", "validateInventoryMarketMakingParams")
    version = re.search(r"^\s*quotePolicySpecVersion\s*=\s*(\d+)\s*$", _go_source("quote_policy_spec.go"), re.M)
    spec = go_quote_policy_spec()
    for name, entry in py.items():
        assert entry["spec"] == spec
        assert entry["spec_version"] == spec["version"] == int(version.group(1))
        assert entry["quote"] == OPEN_REGISTRY.QUOTE_CONTRACT == spec["capability"]
        assert entry["platforms"] == ["futures"] and entry["production_refused"] is True
        assert entry["default_params"] == {f["name"]: f["default"] for f in spec["params"]}
        assert name in OPEN_REGISTRY.build_registry("futures", include_hidden=True)
        assert name not in OPEN_REGISTRY.build_registry("futures")
        assert name not in OPEN_REGISTRY.build_registry("spot", include_hidden=True)
        assert name not in OPEN_REGISTRY.short_entry_strategies()


def test_quote_capabilities_refuse_every_scalar_path():
    loader = _load("_parity_quote_registry_loader", "backtest", "registry_loader.py")
    shim = loader.load_registry("futures")
    if os.path.join(REPO, "shared_tools") not in sys.path:
        sys.path.insert(0, os.path.join(REPO, "shared_tools"))
    composition = importlib.import_module("strategy_composition")
    for name in sorted(OPEN_REGISTRY.quote_capabilities()):
        with pytest.raises(ValueError, match="quote capability"):
            OPEN_REGISTRY.STRATEGIES[name]["fn"](None)
        with pytest.raises(ValueError, match="quote capability"):
            loader.refuse_quote_capability(shim, name)
        entry = dict(OPEN_REGISTRY.STRATEGIES[name], production_refused=False)
        with pytest.raises(ValueError, match="quote capability"):
            composition.admit_strategy_references([composition.StrategyReference("open", name)],
                                                  composition.GateMode(composition.GATE_MODE_PAPER, ""),
                                                  composition.Acknowledgement(None, None), lambda _n: entry)


def test_register_rejects_malformed_quote_metadata(subtests):
    for index, (case, match) in enumerate([
        ({"quote": {"input": "deadline_book_evidence"}}, "quote must be exactly"),
        ({"quote_spec": {}}, "quote_spec applies only"),
        ({"platforms": ("spot", "futures")}, "platforms"),
        ({"production_refused": False, "edge_status": None, "edge_source": None, "edge_ref": None},
         "production_refused"),
        ({"param_validator": None}, "param_validator"),
    ]):
        with subtests.test(case=f"kwargs{index}", match=match):
            scratch_registry = _scratch_registry()
            base = {"default_params": {}, "short_entries": False, "style": "other", "platforms": ("futures",),
                    "edge_status": "no_edge", "edge_source": "unvalidated", "edge_ref": "x.md",
                    "production_refused": True, "param_validator": lambda p: None,
                    "quote": dict(OPEN_REGISTRY.QUOTE_CONTRACT), "quote_spec": {"strategy": "_scratch_quote"}}
            if "quote_spec" in case and case["quote_spec"] == {}:
                base.pop("quote")
            kwargs = {**base, **case}
            before = set(scratch_registry.STRATEGIES)
            with pytest.raises(ValueError, match=match):
                scratch_registry.register("_scratch_quote", "scratch", **kwargs)(_noop)
            assert set(scratch_registry.STRATEGIES) == before

