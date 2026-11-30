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
- Dashboard candles(`ui_candle_*`):published feed copies|ro archive|display-only trades;read/miss NEVER venue/Python/`mu`/requires feed;review:archive ONLY,recheck generation under `configWriteMu`(SKILL.md Dashboard Candle Sources)
- Attribution(`/api/attribution`,`ui_attribution.go`):ro,`uiPartitionParam`+drain+auth,1 tx/owning file:`ReadAttributionPartition`(partition ids ONLY);NEVER `mu`;file error=fail whole;nulls carry reasons,`unsplit` balances;net diagnostics=`diagnosticsNetFor`(ledger else labelled fallback)
- Edge check(`/api/strategies/edge`,`ui_edge_check.go`):ro,no pause control,`uiPartitionParam`+drain+auth,1 bounded tx/owning file:`ReadEdgePartition`(own ro handle ONLY;deadline/row budget=503),ALL reads before compute,fail whole;funding binds ONLY by producer evidence;test unresolved rows individually;verdict order+BY family/partition(SKILL.md Edge check)
- Improvement(`ui_improvement_*`):suggest-only,1 paid call/request,append-only events:`StateStore`;apply ONLY `POST /api/tuning/apply`
