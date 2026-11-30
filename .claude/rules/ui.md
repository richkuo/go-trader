---
paths:
  - "scheduler/ui_*.go"
  - "scheduler/server.go"
  - "scheduler/static/**"
  - "scheduler/executor.go"
  - "scheduler/trade_feedback*.go"
  - "scheduler/trade_review*.go"
  - "scheduler/candle_archive_cmd.go"
  - "scheduler/tuning_*.go"
---

## UI

- `/tuning` never writes config;`ui_tuning.go`=`spawnPythonProcessWithEnv`,NEVER `runPython*`;`POST /api/tuning/apply`=sole promotion.
- Exit/gate apply(`tuning_activation*.go`):typed v4 payload ONLY;daemon boundary commits ONLY paused+flat(roster+disk+owning store,live=strict venue read);record before marked rename,ack before marker clear;startup/reload never activate an unacked candidate;marker alone restores incumbent;held=paused,writes+unpause refused
- `uiPartitionParam`=sole `?partition=` resolver:unparseable=400,unowned=404;diagnostics filter `SourceRole` pre paging+total;cash flow `live_owned`;selected correlation/portfolio-risk NEVER untagged legacy
- Dashboard candles(`ui_candle_*`):published feed copies|read-only archive|trades(display only),NEVER venue/Python/`mu`/feed requirement on a read or miss;review=archive only,generation rechecked under `configWriteMu`(SKILL.md Dashboard Candle Sources)
- Attribution(`/api/attribution`,`ui_attribution.go`):read-only,`uiPartitionParam`+drain+auth,1 read tx/owning file via `ReadAttributionPartition`(partition ids only),NEVER `mu`;fail whole on file error;nulls carry reasons,`unsplit` balances;diagnostics net=`diagnosticsNetFor`(ledger else labelled fallback)
- Edge check(`/api/strategies/edge`,`ui_edge_check.go`):read-only,no pause control,`uiPartitionParam`+drain+auth,1 bounded read tx/owning file via `ReadEdgePartition` on own ro handle,NEVER writer's(deadline+budget per row read=503),ALL reads before compute,fail whole;funding binds ONLY by producer evidence,unresolved rows tested per row;verdict order+BY family per partition(SKILL.md Edge check)
- Improvement(`ui_improvement_*`):suggest-only,1 paid call/request,append-only events via `StateStore`,apply ONLY `POST /api/tuning/apply`
