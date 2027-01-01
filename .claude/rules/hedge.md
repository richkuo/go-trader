---
paths:
  - "scheduler/hedge*.go"
  - "scheduler/config*.go"
  - "scheduler/db.go"
  - "scheduler/discord_commands.go"
  - "scheduler/hl_perps_step.go"
  - "scheduler/hl_write_auth.go"
  - "scheduler/hyperliquid_*.go"
  - "scheduler/inspect_cmd.go"
  - "scheduler/kill_switch_close.go"
  - "scheduler/main.go"
  - "scheduler/tuning_apply_typed.go"
  - "scheduler/manual*.go"
  - "scheduler/model_only_reconcile.go"
  - "scheduler/paper_close.go"
  - "scheduler/portfolio.go"
  - "scheduler/price_plan.go"
  - "scheduler/quote_config.go"
  - "scheduler/regime_side.go"
  - "scheduler/risk.go"
  - "scheduler/server.go"
  - "scheduler/settings_journal_projection.go"
  - "scheduler/shared_wallet_reconcile.go"
  - "scheduler/state*.go"
  - "scheduler/trade_*.go"
---

## Hedge

- `hyperliquidPublicTradeAlertRow`:hedge-leg rows private
- `hedge.go`:HL perps only;ONE reconciler(`hedgeTargetDecision`+`runHedgeSync`);ownership ONLY `Position.HedgeFor`;PnL via `RecordHedgeTradeResult`,never `RecordTradeResult`;fail-closed unwind+CRITICAL DM
