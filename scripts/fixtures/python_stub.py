import json
import os
import sys

CONTRACTS = {
    "check_hyperliquid.py --update-stop-loss": "hl_update_stop_loss_v1",
    "fetch_hl_user_fills.py": "hl_user_fills_v1",
    "strategy_tuner_schema.py --improvement-allowlist": "improvement_allowlist_v1",
    "tune_live.py": "tune_live_v1",
    "run_backtest.py": "run_backtest_v1",
    "ledger_drift_run.py plan": "ledger_drift_plan_v1",
    "ledger_drift_run.py compare": "ledger_drift_compare_v1",
    "llm_strategy_feedback.py": "trade_mark_analysis_v1",
    "llm_strategy_improvement.py": "strategy_improvement_analysis_v1",
}

argv = sys.argv[1:]
if "--probe-only" in argv:
    name = os.path.basename(sys.argv[0])
    contract = CONTRACTS.get(name) or next((CONTRACTS[key] for key in (f"{name} {arg}" for arg in argv) if key in CONTRACTS), None)
    print(json.dumps({"contract": contract, "probe": True} if contract else {"ok": True}))
    sys.exit(0)
if "--market-stdin" in argv:
    sys.stdin.read()
print(json.dumps({
    "strategy": "vwap", "symbol": "ETH", "timeframe": "1h", "signal": 0, "price": 100.0,
    "indicators": {}, "mode": "paper", "platform": "hyperliquid", "timestamp": "2026-01-01T00:00:00Z",
    "regime": "ranging", "score": 0.0, "classifier": "adx", "metrics": {"adx": 10.0},
    "windows": {"default": {"regime": "ranging", "score": 0.0, "classifier": "adx", "metrics": {"adx": 10.0}}},
    "atr": 1.0, "candles": [],
}))
