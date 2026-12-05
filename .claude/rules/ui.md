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
  - "scheduler/di_*_report.go"
---

## UI

- `/tuning` never writes config;`ui_tuning.go`=`spawnPythonProcessWithEnv`,NEVER `runPython*`;`POST /api/tuning/apply`=sole promotion
- Exit/gate apply(`tuning_activation*.go`):typed v4 payload ONLY;daemon boundary commits ONLY paused+flat(roster+disk+owning store,live=strict venue read);record pre marked rename,ack pre marker clear;start/reload never activate unacked candidate;marker alone restores incumbent;held=paused,writes+unpause refused
- `uiPartitionParam`=sole `?partition=` resolver:unparseable=400,unowned=404;diagnostics filter `SourceRole` pre paging+total;cash flow `live_owned`;selected correlation/portfolio-risk NEVER untagged legacy
- Dashboard candles(`ui_candle_*`):published feed copies|ro archive|display-only trades;read/miss NEVER venue/Python/`mu`/requires feed;review:archive ONLY,recheck gen under `configWriteMu`(SKILL.md Dashboard Candle Sources)
- Attribution(`/api/attribution`,`ui_attribution.go`):ro,`uiPartitionParam`+drain+auth,1 tx/owning file:`ReadAttributionPartition`(partition ids ONLY);NEVER `mu`;file err=fail whole;nulls have reasons,`unsplit` balances;net=`diagnosticsNetFor`(ledger|labelled fallback)
- Edge check(`/api/strategies/edge`,`ui_edge_check.go`):ro,no pause,`uiPartitionParam`+drain+auth,1 bounded tx/owning file:`ReadEdgePartition`(own ro handle ONLY;deadline/row budget=503),ALL reads pre compute,fail whole;funding binds ONLY by producer evidence;test unresolved individually;verdict order+BY family/partition(SKILL.md Edge check)
- Improvement(`ui_improvement_*`):suggest-only,1 paid call/req,append-only events:`StateStore`;apply ONLY `POST /api/tuning/apply`
- Drift(`/api/drift/runs`,`ui_drift*.go`):ro;`spawnPythonProcessAllowlisted`(no creds/orders);`drift_runs/`;shared weight+429 lockout
