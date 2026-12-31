---
paths:
  - "scheduler/*robinhood*.go"
  - "platforms/robinhood/**"
  - "shared_scripts/*robinhood*"
  - "shared_scripts/testdata/robinhood_*/**"
  - "scheduler/agent_info.go"
  - "scripts/*robinhood*"
  - "scripts/update_helpers.sh"
  - "scripts/migrate-service-layout.py"
  - "systemd/**"
---

## Robinhood

- Session:Go ONLY,owner-only dir beside config(`GO_TRADER_ROBINHOOD_SESSION_DIR`),never `$HOME`;scheduler login never answers device verify(`robinhood-<key>.verification` latch)
- Python child:no password/TOTP
- `robinhood_yahoo*.go`:1 read/raw series/cycle;rows=pinned `yfinance`;429=pause
