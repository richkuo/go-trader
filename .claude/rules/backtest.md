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
- In-process ledger read:`StateStore.ReadLedgerView` ONLY(own ro handle,1 bounded tx,fail whole);v5+ derive+rederive;controls verified ONLY by v6 bound span chain
- Add/deprecate harness:update row in `docs/backtesting-registry.md`
- SL/TP race default=`ohlc_walk`
- HTF keyed by candle OPEN time:`.shift(1)` MUST precede `reindex` ffill
