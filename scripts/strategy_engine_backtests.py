#!/usr/bin/env python3
"""Backtest the same strategies on the Python and the Go engine and stop at the first difference. GO_TRADER_SCHEDULER_BIN names the binary."""
import argparse
import json
import os
import pathlib
import sys
import tempfile

import pandas as pd

ROOT = pathlib.Path(__file__).resolve().parent.parent
for folder in ("scripts", "shared_tools", "backtest"):
    sys.path.insert(0, str(ROOT / folder))

import strategy_engine as engine  # noqa: E402
from atr import ensure_atr_indicator  # noqa: E402
from backtester import Backtester  # noqa: E402
from optimizer import walk_forward_optimize  # noqa: E402
from registry_loader import load_registry  # noqa: E402
from strategy_engine_cases import _candles  # noqa: E402

HOUR = 3_600_000
RUNS = [("futures", name) for name in ("dual_thrust", "squeeze_momentum", "regime_adaptive_htf", "delta_neutral_funding", "chart_pattern", "camarilla_pivot_reversal",
                                       "vwap_reversion", "stoch_rsi")] + [("spot", name) for name in ("sma_crossover", "momentum", "rsi", "amd_ifvg", "pairs_spread")]


def frame(seed: int, bars: int, zone) -> pd.DataFrame:
    df = pd.DataFrame(_candles(seed, bars, HOUR, 100.0, 0.008), columns=["timestamp", "open", "high", "low", "close", "volume"])
    df.index = pd.to_datetime(df.pop("timestamp"), unit="ms", utc=zone)
    df["funding_rate"] = [0.00005 + 0.0001 * ((i // 200) % 3 - 1) for i in range(bars)]
    return df


def on(name: str):
    os.environ[engine.ENGINE_ENV] = name


def backtest(platform: str, name: str, df: pd.DataFrame) -> dict:
    registry = load_registry(platform)
    params = dict(registry.get_strategy(name)["default_params"])
    kwargs = {"platform": "binanceus", "strategy_type": "spot"}
    signals = ensure_atr_indicator(registry.apply_strategy(name, df.copy(), params))
    if platform == "futures":
        kwargs = {"platform": "hyperliquid", "strategy_type": "perps", "direction": "both", "stop_loss_atr_mult": 1.5,
                  "open_strategy": {"name": name, "params": params}, "close_strategies": [{"name": "tiered_tp_atr", "params": {}}]}
    return Backtester(initial_capital=1000.0, **kwargs).run(signals, strategy_name=name, symbol="ETH", timeframe="1h", params=params, save=False)


def take_identities(value, found: list):
    """Remove each engine record from a result and collect it."""
    if isinstance(value, dict):
        if "strategy_engine" in value:
            found.append(value["strategy_engine"])
        return {k: take_identities(v, found) for k, v in value.items() if k != "strategy_engine"}
    if isinstance(value, (list, tuple)):
        return [take_identities(v, found) for v in value]
    return value


def same(label: str, run) -> dict:
    results = {}
    for name in engine.ENGINES:
        on(name)
        found: list = []
        result = take_identities(run(), found)
        assert found and all(i["engine"] == name and (name == "python" or i["binary_sha256"]) for i in found), (label, name, found)
        results[name] = json.dumps(result, sort_keys=True, default=str)
    assert results["python"] == results["go"], f"{label}: the engines give different results"
    return result


def refused(kind, words: str, call) -> None:
    try:
        call()
    except kind as exc:
        assert words in str(exc), str(exc)
    else:
        raise AssertionError(f"not refused: {words}")


def main() -> None:
    trades = 0
    for zone in (True, None):
        df = frame(1 if zone else 2, 2000, zone)
        for platform, name in RUNS:
            trades += same(f"{platform} {name}", lambda: backtest(platform, name, df)).get("total_trades", 0)
    assert trades > 500, trades
    tuned = same("walk forward", lambda: walk_forward_optimize(frame(3, 1500, None).drop(columns="funding_rate"), "sma_crossover",
                                                                    {"fast_period": [5, 10, 15, 20], "slow_period": [30, 50, 70]}, n_splits=2, timeframe="1h", verbose=False))
    assert tuned, "the tuning run gives no result"
    go = engine.go_engine()
    assert go.next_id <= len(RUNS) * 2 + 8, f"{go.next_id - 1} frames were sent, so a parameter set does not reuse its frame"

    on("python")
    parser = argparse.ArgumentParser()
    engine.add_engine_arguments(parser)
    strategy = {"id": "a", "platform": "hyperliquid", "type": "perps", "args": ["rsi", "ETH", "1h", "--mode=paper"]}
    config = {"strategy_engine": "go", "strategies": [strategy, {**strategy, "id": "live", "args": ["rsi", "ETH", "1h", "--mode=live"]}, {**strategy, "id": "own", "strategy_engine": "shadow"}]}
    assert [engine.configured_engine(config, sid) for sid in ("a", "live", "own", "absent")] == ["go", "python", "python", "python"]
    del os.environ[engine.ENGINE_ENV]
    refused(engine.MixedEngines, "select them separately", lambda: engine.select_engine(parser.parse_args([]), config, ["a", "live"]))
    refused(engine.MixedEngines, "--allow-mixed-engines", lambda: engine.select_engine(parser.parse_args(["--engine", "python"]), config, ["a"]))
    assert engine.select_engine(parser.parse_args(["--engine", "python", "--allow-mixed-engines"]), config, ["a"]) == "python"
    assert engine.select_engine(parser.parse_args([]), config, ["a"]) == "go" == engine.current_engine()
    refused(engine.MixedEngines, "saved evidence uses the python", lambda: engine.require_same_engine("saved evidence", engine.evidence_engine({"trades": []})))
    refused(engine.EngineUnavailable, "has no Go version", lambda: load_registry("futures").apply_strategy("inventory_market_making", df, {}))
    refused(ValueError, "fast_period", lambda: load_registry("spot").apply_strategy("sma_crossover", df, {"fast_period": 90, "slow_period": 20}))
    with tempfile.TemporaryDirectory() as folder:
        os.environ[engine.BINARY_ENV] = os.path.join(folder, "absent")
        refused(engine.EngineUnavailable, "go -C scheduler build", engine.GoEngine)
    print(f"ok: {trades} trades")


if __name__ == "__main__":
    main()
