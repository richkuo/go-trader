---
paths:
  - "scheduler/*feed*.go"
  - "scheduler/hyperliquid_*.go"
  - "scheduler/binanceus_*.go"
  - "scheduler/venue_*.go"
  - "scheduler/tuning_activation_guard.go"
  - "scheduler/main.go"
  - "scheduler/agent_info.go"
  - "scheduler/config*.go"
  - "scheduler/egress*.go"
  - "scheduler/probe*.go"
  - "scheduler/server.go"
  - "shared_scripts/**"
  - "platforms/hyperliquid/**"
  - "scripts/*feed*"
  - "scripts/fixtures/shared_feed_*"
  - "scripts/update_helpers.sh"
  - "scripts/migrate-service-layout.py"
  - "scripts/hl_request_ledger/**"
---

## Market feed

- `market_feed_*.go`:`role: feed` runs pre-`LoadConfig`(no DB/lock/probe)
  - Seal bytes immutable;missed/evicted/pre-start key=`unavailable`,NEVER current data;sealer never takes `mu`
  - Consumer(`websocket|shared`):1 sealed stdin `marketSnapshot`,paper funding=seal;missing frame=error,NEVER private fetch;1 deadline/cycle,non-nil degraded snapshot,primary>backup;ready backup fills ONLY missing|unready candle key,never by lookback
  - `/info` ONLY `hlInfoPost`,weight held pre-send(shared:durable,no heap fallback),refund ONLY `settle`;candle window>5000 rows NEVER sent;429=host pause,no retry,`rate_limited` til post-pause fetch,never unhealthy
  - `hyperliquid_{read,order}*.go`:1 op+engine/operation,no Python fallback;unreadable=error,never empty
  - `binanceus_*.go`:1 reader/price batch,NEVER split,pinned per cycle|command,no Python fallback;unpriced=omitted+logged;429|418=no send til `Retry-After` ends;budget/process:status+summary stop at half,candles leave 2 batches;no-price cycle waits 30s;candles(`venue_candles.go`):1 read/key/cycle,late=dropped
  - IBKR options `go`:1 clock+read plan/cycle;wait ONLY in loop tail,off `mu`;NEVER settle pre-ready
  - Orders:1 send/action,unknown=hold;risk send needs saved `hl_send_intents` row,failed save NEVER blocks stop/cancel/reduce;preflight+weight pre-cancel
  - Key ready ONLY after verified full history(lookback|venue edge)+REST deadline refresh,except `feedClosedFrameReuse`(closed-bar-only readers,host pause refuses,seal v9 `forming_bar_omitted`);WS seal/repair incremental-only
  - Funding range=`funding_skew` readers ONLY(union by coin+key,retained config kept);seal v10 proof,consumer+check hold on missing proof,earlier frame,stale read,boundary past `records_through_ms`;coverage id equal at prepare+freeze+publish
  - Funding checkpoint:validated pages ONLY,boundary recheck,never in a seal;complete records survive scalar/transient failure;conflict|missing anchor invalidates
  - REST order:candles(fixed admission)>mids>due funding+accounting>cold pages(residual room ONLY;deferral!=refusal);workers joined pre-freeze
  - Weight recovery DM ONLY if each refused required input passed OWN validation;removed=retired
  - Correction:outside `feedMu`,closed bars only,never `LastRecvAt`/seals/readiness
  - Weight file(not SQLite):no `flock` wait under mutex;never unlink locks;stopped owner holds `weight_reserve`(cap=ceiling-max reserve of ANY owner),lowered ONLY by same key(register|full-policy reload|`feed-weight-release`)
- `shared_scripts/`:check scripts take `--regime-payload-json`,probed at start.Lot gate(floor,never full close):live partial=deciding engine,no lot=no gate;HL perps paper(+opens/adds)=Go,sub-min/no lot=HOLD+no write+quiet cycle
