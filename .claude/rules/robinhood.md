---
paths:
  - "scheduler/*robinhood*"
  - "platforms/robinhood/**"
  - "shared_scripts/*robinhood*"
  - "shared_scripts/testdata/robinhood_*/**"
  - "scheduler/agent_info.go"
  - "scripts/*robinhood*"
  - "scripts/update_helpers.sh"
  - "scripts/*migrate*"
  - "systemd/**"
---

## Robinhood

- Session:Go ONLY,0700 dir beside config(`GO_TRADER_ROBINHOOD_SESSION_DIR`),never `$HOME`;auto login never answers verify(`.verification` latch)
- Python:no password/TOTP
- `robinhood_marks.go`:session quote,else proven Yahoo quote;never logs in
- `robinhood_yahoo*.go`:1 read/series/cycle;rows=`yfinance`;429=pause
- Options:new leg basis=config,quote|model,leg keeps it,lost=hold,no login;`*_option_calendar.json` generated,outside=refuse
