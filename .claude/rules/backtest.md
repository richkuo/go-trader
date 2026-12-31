---
paths:
  - "backtest/**"
  - "shared_strategies/**"
  - "shared_tools/**"
  - "docs/backtesting-registry.md"
  - "scheduler/ledger_*.go"
---

## Backtest

- `funding_fetcher.py`:`merge_asof` backward,DISJOINT `funding_coverage`;gaps in coverage:strict download ONLY;`funding_venue_gaps`=venue absent(charge 0);failed refill=NO write;`regime.py` ATR `simple`
- `ledger_compare.py`:sim tier close needs winning `resting_fill`;same costs
- Ledger read:`StateStore.ReadLedgerView` ONLY(own bounded ro txs:journal,then state;fail whole);v5+ derive+rederive;controls,engines verified ONLY by bound spans
- Harness add/deprecate:row in `docs/backtesting-registry.md`
- SL/TP race default=`ohlc_walk`
- HTF key=candle OPEN time:`.shift(1)` MUST precede `reindex` ffill
