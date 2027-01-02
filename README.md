# go-trader — AI-Enabled Crypto Trading Bot

[![GitHub release](https://img.shields.io/github/v/release/richkuo/go-trader)](https://github.com/richkuo/go-trader/releases/latest)
[![Discord](https://img.shields.io/badge/Discord-Join-5865F2?logo=discord&logoColor=white)](https://discord.com/invite/44BykmWZsP)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

A Go + Python hybrid trading system. A single Go binary (~8MB idle RAM) orchestrates 50+ strategies across spot, options, perpetual futures, and CME futures. The binary does the reads, orders and checks of Hyperliquid (paper and live; checks need the websocket or shared market feed) and Robinhood, plus the checks of Binance US paper spot and IBKR paper options. It spawns short-lived Python scripts for TopStep, OKX, Deribit, Luno, custom scripts and setups that Go cannot run. Both paper and live execution are supported per strategy for spot, perps and futures. Options strategies run as paper only on every platform: no venue order path exists for options, so config load refuses a `type: options` strategy with `--mode=live`.

Supported platforms: Binance US, Deribit, IBKR/CME, Hyperliquid, TopStep, Robinhood (crypto + paper stock options), OKX (spot + perps + paper options), Luno (unmaintained; see the platform table). Deribit and OKX are unmaintained: their code stays available to existing configs, but the project no longer maintains them or runs automated venue-specific execution tests for them ([issue 2077](https://github.com/richkuo/go-trader/issues/2077)). Per-platform Discord/Telegram channels post hourly summaries plus immediate trade alerts. When a new release ships, a host deployment DMs the configured owner — reply **yes** and it pulls, rebuilds, and restarts itself. A Docker deployment updates by pulling a new image instead.

Join the Discord: [https://discord.gg/44BykmWZsP](https://discord.gg/44BykmWZsP)

---

## Getting Started

**Quick flow for a new server:** tell any AI agent (Claude Code, Codex, Cursor, OpenClaw, Hermes, or similar):

```
install https://github.com/richkuo/go-trader and init.
```

### AI Agent Setup (Recommended)

Give your AI agent [SKILL.md](SKILL.md) (raw: `https://raw.githubusercontent.com/richkuo/go-trader/main/SKILL.md`) — it clones the repo, installs deps, walks through configuration, builds the binary, and starts the service. For non-Claude agents see [AGENTS.md](AGENTS.md), the full agent guide that `scripts/agent_guide.py` generates from `CLAUDE.md` and `.claude/rules/`. go-trader does not need a specific agent platform; agent stacks such as [OpenClaw](https://openclaw.ai) or [Hermes](https://hermes-agent.nousresearch.com/) are optional. With one of them, just say "Set up go-trader".

### Interactive Setup (go-trader init)

```bash
./go-trader init
```

Walks asset/strategy/platform/capital/risk/Discord choices and writes `scheduler/config.json`. Defaults to a minimal BTC spot starter; risk prompts appear only when live trading is selected. Scripted: `./go-trader init --json '{"assets":["BTC"],"enableSpot":true,"spotStrategies":["sma_crossover"],"spotCapital":1000,"spotDrawdown":10}' --output config.json`

### Docker (macOS, Windows, Linux)

Run go-trader in a container with no Go, Python or uv on your computer. The guide covers install, paper-only setup, the dashboard, backups, upgrades and recovery: **[docs/DOCKER.md](docs/DOCKER.md)**.

```bash
git clone https://github.com/richkuo/go-trader.git && cd go-trader/docker
cp env.example .env && cp go-trader.env.example go-trader.env   # set GO_TRADER_TAG and STATUS_AUTH_TOKEN
docker compose run --rm cli init
docker compose up -d
```

On a Linux server, the systemd service below stays the main production setup.

### Manual Setup

```bash
git clone https://github.com/richkuo/go-trader.git && cd go-trader
curl -LsSf https://astral.sh/uv/install.sh | sudo env UV_INSTALL_DIR=/usr/local/bin UV_NO_MODIFY_PATH=1 sh    # uv for every account (SKILL.md Prerequisites)
uv sync --no-dev                                    # Python deps from lockfile (service host; dev checkout: uv sync)

VER=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
cd scheduler && go build -ldflags "-X main.Version=$VER" -o ../go-trader . && cd ..

./go-trader init                                    # or --json '{...}', or copy config.example.json
./go-trader --config scheduler/config.json --once   # smoke-test one cycle (exit 1 when no price was available)

export DISCORD_BOT_TOKEN="your-token"
sudo bash scripts/install-service.sh                # systemd install + enable + start
curl -s localhost:8099/status | python3 -m json.tool
```

### Running multiple instances

Use `systemd/go-trader@.service`. Code under `/opt/go-trader-<name>/`; **runtime config outside the tree** at `/var/lib/go-trader/<name>/config.json` (#1056) so `rsync`/`git clean` cannot clobber live config. `StateDirectory=go-trader/%i` keeps that path writable under `ProtectSystem=strict`.

```bash
sudo mkdir -p /opt/go-trader-paper-testing/scheduler /var/lib/go-trader/paper-testing
sudo cp go-trader /opt/go-trader-paper-testing/
sudo cp scheduler/config.json /var/lib/go-trader/paper-testing/config.json
sudo ln -s /var/lib/go-trader/paper-testing/config.json /opt/go-trader-paper-testing/scheduler/config.json
sudo chown -R go-trader:go-trader /opt/go-trader-paper-testing /var/lib/go-trader/paper-testing
sudo bash scripts/install-service.sh systemd/go-trader@.service paper-testing
```

Existing in-tree deploy: **stop the service**, then `scripts/migrate-config-out-of-tree.sh --instance <name>` (refuses while daemon is live). `NO_START=1` enables without starting. Detail: [SKILL.md](SKILL.md).

Hand-made unit (for example `go-trader-live.service` run as root from a workspace): `sudo python3 scripts/migrate-service-layout.py plan --unit <unit> --instance <name>` checks a move to this layout, and `apply` makes it with state transfer, proofs and automatic recovery; `rollback` returns it. Updates never run it. Detail: [SKILL.md](SKILL.md) § Run And Install Service.

**Folding paper deployments into one paper service.** Paper and live never share a service: the fold refuses any target that runs a `--mode=live` strategy. To build a new combined paper service, stop every unit named in the run, then `bash scripts/merge-paper-instance.sh --new-target <name> --status-port <n> --source <id>=<instance>...` (dry run) and, once it prints `VERDICT: READY`, the same command with `--apply`; it creates `go-trader@<name>` and enables nothing. `--live <instance>` instead names an existing paper-only service (the flag name is historical). Every state file stays where it is: the target config gains `paper_db_file` for `--paper`, every paper id gets a `-paper` suffix (numbered on a name clash) with `storage_strategy_id` keeping the stored identity, and a systemd drop-in grants each folded database directory.

`--source <id>=<instance>` folds a deployment into its **own** partition `paper:<id>` instead of the shared paper one: it adds a `paper_sources` entry with that id and the deployment's database, aliases each strategy as `<base>-paper-<id>` and stamps `paper_source=<id>`. `--paper` and `--source` may be combined and `--source` may repeat, so several deployments fold in one run, each keeping its own risk limits, latch and state file. `--diff` previews the whole plan from the config files alone, with no unit stopped. Every folded deployment's `leaderboard_summaries` entries are kept.

The script holds every database's locks for the run, verifies the merged config with one release's own `inspect --all --json` and `storage-inspect --json`, and never opens a database for writing. Back up every state file first, then `daemon-reload`, disable each folded unit, start the target unit, verify the boot `[storage]` lines and the first cycle, and only then retire the folded status ports. `--rollback` takes the same `--paper` and `--source` arguments as the apply it undoes, restores the config and drop-ins, never touches a database, and must run newest merge first. See `scheduler/config.live-paper.example.json` and SKILL.md § Storage Ownership, whose cutover checklist names the exact recovery boundary.

---

## Architecture

```
Go scheduler (always running, ~8MB idle)
  ↓ each cycle, checks HL (websocket/shared feed), Robinhood, Binance US/IBKR paper in Go, the rest in Python
  ↓ receives JSON signals, executes paper/live trades, manages risk
  ↓ persists to scheduler/state.db, serves localhost:8099/status
  ↓ posts Discord/Telegram summaries and trade alerts

Python adapters: binanceus, deribit, ibkr, hyperliquid, topstep, robinhood, okx, luno
```

One deployment is one systemd instance: one config, one SQLite state file, one Go daemon. Live and paper run as separate instances today. One instance may also hold both modes, with portfolio risk partitioned by live and paper scope.

```mermaid
flowchart TB
    subgraph Instance["go-trader instance (systemd unit)"]
        CFG["config.json<br/>StateDirectory"]
        DB[("state.db<br/>SQLite")]
        subgraph Daemon["Go scheduler daemon"]
            LOOP["Cycle loop<br/>due strategies, six-phase cycle<br/>Go checks: Hyperliquid (websocket/shared feed),<br/>Robinhood, Binance US paper spot, IBKR paper options<br/>Go orders: Hyperliquid, Robinhood"]
            RISK["Portfolio risk per scope<br/>drawdown latch, kill switch,<br/>daily loss, notional and exposure caps"]
            EXEC["Executor<br/>confirmed-fill gate, booking"]
            PROT["Protection<br/>on-chain SL/TP, trailing,<br/>liquidation clamp"]
            RECON["Reconciliation<br/>shared wallet, cashflow, fills"]
            MIRROR["Replay mirror<br/>live decisions to paper"]
            FEED["Market feed (market_feed=websocket, or shared from role=feed services over Unix sockets:<br/>websocket primary, REST backup with a request and venue weight budget)<br/>one HL websocket, history repair,<br/>sealed per-evaluation snapshot"]
            OPS["Operator surfaces<br/>Discord bot, loopback dashboard,<br/>owner DMs"]
        end
        subgraph Py["One-shot Python subprocesses (per cycle, where Go does not run)"]
            CHECK["check_&lt;platform&gt;.py<br/>candles, regime, open/close signals<br/>(HL: one batch per symbol+timeframe;<br/>market_feed=websocket: sealed Go snapshot on stdin)"]
            XQ["check_&lt;platform&gt;.py execute<br/>live orders via adapter"]
            REG["check_regime.py / check_price.py"]
        end
    end
    EXCH["Exchanges<br/>Hyperliquid, Binance US, OKX, Deribit,<br/>IBKR, TopStep, Robinhood, Luno"]
    DISC["Discord / Telegram"]
    LOG["replay_log_path<br/>shared decision log"]

    CFG --> LOOP
    FEED --> LOOP
    FEED -->|candles, mids| EXCH
    LOOP -->|spawn, parse JSON| CHECK
    LOOP --> REG
    LOOP --> RISK --> EXEC
    EXEC -->|live only| XQ
    EXEC --> PROT
    PROT -->|reduce-only orders| XQ
    CHECK -->|public data| EXCH
    XQ -->|signed orders, fills| EXCH
    RECON --> EXCH
    LOOP --> RECON
    EXEC --> DB
    RISK --> DB
    LOOP --> MIRROR
    MIRROR <--> LOG
    OPS --> DISC
    RISK -->|alerts, reset prompt| OPS
    DB --> OPS
```

Paper instances run the same daemon without `--mode=live`: the execute subprocess is never spawned, fills are modeled, and protection is virtual.

Python provides quant libraries (pandas, numpy, scipy, CCXT); Go provides memory efficiency. Peak ~220MB for ~30s during checks, then back to ~8MB idle.

---

## Strategies & Platforms

`go-trader init` offers the strategies of `shared_strategies/` as they were when the binary was built. Common picks: spot entries include `chart_pattern` (the starter default), `anchored_vwap`, `anchored_vwap_channel`, `anchored_vwap_reversion`, `liquidity_sweeps`, `atr_band_revert`, `momentum_pro`, `mean_reversion_pro`, `regime_adaptive_htf`; futures/perps also include `bear_pullback_st`, `vwap_rejection_st`, `delta_neutral_funding`, `breakout`. Options use `vol_mean_reversion`, `momentum_options`, `protective_puts`, `covered_calls` (plus `wheel` on Robinhood; `go-trader init` skips `covered_calls` and `butterfly` on Robinhood because they never buy the shares a Robinhood short call needs); new trades are scored vs. existing positions (strike distance, expiry spread, Greek balance). Each evaluator proposes one structure (a single leg, a strangle or straddle, or a butterfly) and its legs are kept or dropped together: a structure enters only when its lowest leg score is at least 0.3, every leg passes the cash, collateral and coverage checks, no leg repeats an open contract, and the strategy holds at most 4 option rows after it (a quantity-2 leg is one row); Go enforces the same cap and refuses the whole structure on any failed leg. A legacy book that already holds 4 or more option rows takes no new entry until rows close or expire. Accepted entry legs, their cash and their trade rows are written together by the next state save. Option keys keep the exact strike (`BTC-call-sell-101.5-2026-12-18`); a stale Python tree after a Go-only rebuild sends no `structure_contract` marker, so every entry is refused with a script-failure alert, which is one more reason to update only with `bash scripts/update.sh --restart`. When market data is missing, the options check opens nothing and reports an error instead of using a default volatility or premium; `vol_mean_reversion` and `butterfly` also need a measured volatility rank, and theta harvest still closes eligible sold legs that cycle. Options book in contracts: a Robinhood contract is 100 shares, a new IBKR BTC or ETH contract is 0.1 coin (the CME Micro size; an older unstamped IBKR leg keeps 1 coin and every stored size stays), and Deribit and OKX use 1 unit, so a short put reserves strike × size × contracts of cash (strike × 100 × contracts on Robinhood), a Robinhood short call needs 100 free held shares per contract (the wheel gets them from a put assignment), and at expiry every leg writes one closing option trade and one loss-control result. Deribit, OKX and IBKR settle expiry in cash only (no coin delivery, so a fresh wheel there stays in the put phase); Robinhood delivers shares for an in-the-money sold put or a covered call at the settlement price, and uncovered call units get no strike proceeds. Bought legs take their intrinsic in cash on every platform. Startup warns about each legacy coin long that an earlier delivery left in a cash-platform options book. (Older strategies like `sma_crossover`, `rsi`, `macd`, `mean_reversion`, `momentum`, `bollinger_bands`, `triple_ema`, `tema_cross` etc. are flagged edge-deprecated after a fee-audit re-screen — #1275 — and hidden from discovery, but still load for existing configs/backtests.)

| Platform | Type | Assets | Live env vars | Paper data |
|---|---|---|---|---|
| Binance US | Spot | BTC, ETH, SOL | — | CCXT public |
| Deribit (unmaintained) | Options | BTC, ETH | — (paper only) | Public ticker marks only; a missing quote opens no leg |
| IBKR/CME | Options | BTC, ETH (others refused) | — (paper only) | 0.1-coin contracts; entry and marks use Black-Scholes on BinanceUS spot and the same 14-day measured volatility (no volatility opens no leg and fails the mark); expiries from a paper CME Micro weekday calendar; expiry cutoff 16:00 Europe/London; cash settlement at the BinanceUS one-minute close VWAP from 15:30 to 16:00 London, read from 16:05 London |
| Hyperliquid | Perps | any HL-listed | `HYPERLIQUID_SECRET_KEY` | SDK public |
| TopStep | Futures | ES, NQ, MES, MNQ, CL, GC | `TOPSTEP_API_KEY` / `_SECRET` / `_ACCOUNT_ID` | yfinance |
| Robinhood | Crypto | BTC, ETH, SOL, DOGE, … | `ROBINHOOD_USERNAME` / `_PASSWORD` / `_TOTP_SECRET` (live strategies log in, and so does the balance read of any strategy with `capital_pct`) | Yahoo, read in Go; live checks, and paper checks in a process that is logged in, price from the Robinhood mark; timeframes `1m`, `2m`, `5m`, `15m`, `30m`, `1h`/`60m`, `90m`, `2h`, `4h`, `6h`, `8h`, `12h` (from Yahoo `1h`), `1d`, `1w`, `1M`/`1mo` |
| Robinhood | Stock options | SPY, QQQ, AAPL, … | — (paper only) | Yahoo, read in Go; Black-Scholes from measured realized volatility, or Robinhood quotes when the credentials are set and the config has a live strategy with the built-in check or a Robinhood strategy with `capital_pct`; options never log in |
| OKX (unmaintained) | Spot + Perps + Options | BTC, ETH, SOL | `OKX_API_KEY` / `_SECRET` / `_PASSPHRASE` (`OKX_SANDBOX=1` for demo); options paper only | CCXT public; options price only from a listed option ticker |
| Luno (unmaintained) | Spot | BTC, ETH, … | None for orders: the generated `luno-` spot strategy uses the shared spot checker and has no Luno order route. Optional `LUNO_API_KEY` / `LUNO_API_SECRET` give the Luno adapter data access | Binance US candles through the shared spot checker |

**Luno is unmaintained** ([issue 2078](https://github.com/richkuo/go-trader/issues/2078)). Existing `luno` configurations still load and run with the same behavior, and the scheduler and the backtester keep the modeled 1% Luno fee. The project no longer maintains or specifically tests Luno: no test checks the Luno fee entry, the Luno adapter or a Luno backtest fee case. No Luno fix is planned.

**Hyperliquid perps direction** — per-strategy `direction: "long" | "short" | "both"`. `long` (default) opens longs only; `short` opens shorts only; `both` flips on reversals. Bidirectional/short-focused strategies (`triple_ema_bidir`, `bear_pullback_st`, `vwap_rejection_st`, `chart_pattern`, `anchored_vwap`, `anchored_vwap_channel`, `anchored_vwap_reversion`, `liquidity_sweeps`, `momentum_pro`, `mean_reversion_pro`, `rsi_bb_combo`, `consolidation_range`, `atr_band_revert`, `mtf_confluence`, `funding_skew`, `regime_adaptive`) require `"short"` or `"both"`. Legacy `allow_shorts` migrates automatically. `donchian_breakout` is deprecated (hidden from discovery, still loadable via explicit config).

**Coin sharing on Hyperliquid** — multiple HL strategies (including `type: "manual"`) can share a coin/wallet with per-strategy SQLite bookkeeping over one on-chain position. Peers must share `margin_mode` + `leverage`; reduce-only SL/TP are sized per strategy. Sub-accounts are the only path to fully independent direction/leverage/margin.

---

## Configuration Reference

### `scheduler/config.json`

Generate via `./go-trader init` or `--json`. Skeleton:

```json
{
  "config_version": 20,
  "interval_seconds": 3600,
  "db_file": "scheduler/state.db",
  "log_dir": "logs",
  "auto_update": "daily",
  "status_port": 8099,
  "risk_free_rate": 0.04,
  "default_stop_loss_atr_mult": 1.0,
  "portfolio_risk": {
    "max_drawdown_pct": 25,
    "max_notional_usd": 0,
    "warn_threshold_pct": 60
  },
  "regime": {
    "enabled": false,
    "period": 14,
    "adx_threshold": 20
  },
  "discord": {
    "enabled": true,
    "token": "",
    "owner_id": "",
    "channels": { "spot": "CHANNEL_ID", "options": "CHANNEL_ID", "hyperliquid": "CHANNEL_ID", "topstep": "CHANNEL_ID", "robinhood": "CHANNEL_ID", "okx": "CHANNEL_ID", "luno": "CHANNEL_ID" },
    "trade_alert_channels": { "hyperliquid": "TRADE_CHANNEL_ID" }
  },
  "platforms": {
    "hyperliquid": { "risk": { "max_drawdown_pct": 50 } }
  },
  "strategies": [ ... ]
}
```

`config_version` migrates on startup (current **19**: v19 renames the per-regime stop fields to `stop_loss_atr_mult_regime` / `trailing_stop_atr_mult_regime`, after v18's `trail_stop_atr_regime` rename). Configs older than **13** are rejected at load — start the pre-upgrade binary once to migrate first.

Go is the default for each part that has a Go version, so these parts start no Python process:

- Hyperliquid checks, reads, orders, stops, cancels and closes, live and paper
- Binance US prices, paper spot checks and the candles of trade diagnostics
- IBKR paper options checks, marks and settlement reads
- Robinhood crypto, live and paper: login, checks, regime labels, account reads, orders, closes and the candles of trade diagnostics, with no setting to go back to Python
- Robinhood paper stock options: checks, marks, settlement and regime labels, with no setting to go back to Python
- Strategy lists and metadata: `go-trader init`, exit profiles, the entry style of opening trades, the close strategy lists on Discord and the dashboard, and the defaults in the dashboard strategy settings, with no setting to go back to Python

The momentum warning (`di_momentum_alert`) and its outcome records still calculate in Python by default. Set `"support_jobs": {"di_momentum": "go"}` and send SIGHUP to calculate them in Go. The results are the same.

The entry review (`llm_entry_analysis`) also runs in Python by default. Set `"support_jobs": {"model_calls": "go"}` and send SIGHUP to run it in Go for Hyperliquid, Binance US and Robinhood. Other platforms keep Python. The same key also selects the engine of the two analyses that you start from the dashboard; these still use Python to check the setup before the paid call and to validate the answer.

The strategy lists are built into the binary. After a local edit under `shared_strategies/`, run `uv run --no-sync python scripts/strategy_catalog_file.py --write`, rebuild the binary and restart it. Until then these readers show the old data.

Go had not sent a real Hyperliquid order when it became the default. Watch the first live order, and give each process its own API wallet.

To use Python again, set one of these values and send SIGHUP: `"hyperliquid_client": {"reads": "python"}` for reads and orders, `"hyperliquid_client": {"orders": "python"}` for orders only, `"binanceus_client": {"reads": "python"}`, or `"strategy_engine": "python"` at the root or on one strategy. A setup that Go cannot serve keeps Python and gives the reason at startup. See [SKILL.md](SKILL.md), "Go defaults".

`./go-trader hl-read-compare --symbol <coin> --since-ms <unix ms>` and `./go-trader binanceus-read-compare [--checks]` compare the two engines and send no order.

### Split live, paper and paper-source state files

| Field | Description | Default |
|-------|-------------|---------|
| `db_file` | Primary state file. In the split layout it owns the live scope, process metadata, the live-only wallet and cash-flow tables, and shared regime history. Restart-required | `scheduler/state.db` |
| `paper_db_file` | Optional second file owning the paper scope's books, risk row, kill-switch events and correlation snapshot. Omit it and the single-file layout is unchanged. It must resolve to a different physical file than `db_file` — relative paths, symbolic links and hard links are all checked, and an alias exits with code 80. Restart-required | absent |
| `paper_sources` | Folds several paper deployments into one process. Each entry carries `id` (`[a-z0-9][a-z0-9_-]{0,31}`, never `live`, `paper` or `primary`), `db_file`, and an optional `label` and `portfolio_risk` override. Every path must resolve to a different physical file than every other state file. Restart-required | absent |
| `paper_source` (per strategy) | The `paper_sources` id this paper strategy belongs to. It selects the strategy's risk partition (`paper:<id>`) and therefore its limits, latch, correlation model and state file. Refused on a live strategy and on an id no entry declares. Restart-required | absent |
| `storage_strategy_id` (per strategy) | The row identifier this strategy owns inside its file; defaults to `id`. Must be unique **within one file**; the same value in two different files is the supported alias. Set it to the previous `id` to rename a strategy with no stored rewrite and no book reset. Restart-required | `id` |

Every file is locked before any migration or startup write, so a second scheduler — `--once` included — refuses to run. `./go-trader storage-inspect` prints a read-only ownership report for every file and is the discovery command for backups. Back up and restore **all** of them together — `db_file`, `paper_db_file` and each `paper_sources[].db_file`, with their `-wal` and `-shm` sidecars — while the service is stopped, restoring in the order primary, paper, then sources by id. `scripts/update.sh` excludes the same list from its rsync.

### Portfolio Risk

| Field | Description | Default |
|-------|-------------|---------|
| `portfolio_risk.max_drawdown_pct` | Kill switch — halt trading in that mode when its portfolio drops this % from peak. Live and paper strategies keep separate peaks, latches and ledgers, so one mode can never halt the other | 25 |
| `portfolio_risk.max_notional_usd` | Cap on total gross notional — holds new opens when exceeded; closes/SL keep running (0 = disabled) | 0 |
| `portfolio_risk.warn_threshold_pct` | Warning when drawdown reaches this % of `max_drawdown_pct` | 60 |
| `portfolio_risk.daily_max_loss_usd` / `daily_max_loss_pct` | Hard daily loss limit — holds new entries (not closes) until UTC rollover; both may be set, lower resolved USD wins (0 = disabled) | 0 |
| `portfolio_risk.max_same_direction_notional_usd` / `max_asset_concentration_pct` | Blocks new same-direction/single-asset opens once the cap would be exceeded (0 = disabled) | 0 |
| `portfolio_risk.paper` | Optional override block with the same fields, applied to paper strategies only. Omitted or zero fields inherit the parent; `paper.max_notional_usd` is restart-required | absent |
| `risk_free_rate` | Annualized rate for Sharpe calculations | 0.04 |
| `status_port` | HTTP status port (+5 fallback on collision); override with `--status-port` | 8099 |
| `di_momentum_reach.artifact_path` | Clean absolute path of a reach artifact from `backtest/di_momentum_reach_study.py`; adds frozen historical reach levels (past observations only) to momentum warnings, the authenticated status views and the dashboard chart. Restart-required (SKILL.md § Momentum Warning, Historical reach) | absent |
| `di_momentum_outcome` | `{horizon_bars, pullback_atr, retention_days}`, all required, no shipped value; records the further move in ATR and the stop touch after each adverse momentum warning from verified closed candles and serves the token-protected `GET /api/di-momentum/outcomes?partition=<p>` report. Restart-required (SKILL.md § Momentum Warning, Outcome records) | absent |
| `support_jobs.di_momentum` | Engine of the momentum warning and outcome calculations: `"python"` or `"go"` (no Python process). Both give the same values. Hot-reloadable (SKILL.md § Momentum Warning, Calculation engine) | `"python"` |
| `support_jobs.model_calls` | Engine of the paid model calls: the entry reviews (`llm_entry_analysis`, `"go"` for Hyperliquid, Binance US and Robinhood) and both dashboard analyses. Hot-reloadable (SKILL.md § LLM review, § Anthropic API provider) | `"python"` |
| `dashboard_candles.archive_dir` | Read-only candle archive for the dashboard chart, the tuner preview and trade review (clean absolute path). Without it, trade review cannot save marks and charts show feed bars or trade-built bars only. Also `refresh_seconds` (30 to 86400) and `max_generation_bytes` (1 MiB to 16 GiB). Restart-required (SKILL.md § Dashboard Candle Sources) | absent |
| `default_stop_loss_atr_mult` | Fleet-wide HL perps fallback when all five `stop_loss_*` / `trailing_stop_*` fields omitted; `0` opts out | 1.0 |

### Regime Detection

Optional ADX+DI 3-state gate (`trending_up` / `trending_down` / `ranging`) from the strategy's OHLCV. `allowed_regimes` blocks new entries when the current regime isn't whitelisted (closes always pass). `regime.enabled` and `regime.windows` require restart; `allowed_regimes` and per-strategy window selectors are SIGHUP-reloadable when flat. Options strategies don't emit a regime label yet.

```json
{
  "regime": { "enabled": true, "period": 14, "adx_threshold": 20 },
  "strategies": [{ "id": "hl-momentum-btc", "allowed_regimes": ["trending_up", "trending_down"] }]
}
```

`regime.period` defaults to 14; `regime.adx_threshold` to 20 (below → `ranging`).

**Multi-window regime (#792).** Optional `regime.windows` runs independent ADX classifiers per named horizon (value = ADX period in bars). Empty `windows` → legacy single-window from `regime.period`. Three per-strategy selectors (empty/`default` → `regime.period`):

| Selector | Consumer |
|---|---|
| `regime_gate_window` | Entry gate (`allowed_regimes`) |
| `regime_atr_window` | Regime-aware SL/TP multipliers (stamped at open) |
| `regime_directional_window` | `regime_directional_policy` resolver |

OHLCV fetch scales to the longest window. `go-trader inspect <id>` shows resolved selectors and stamped windows on open positions.

**Time-span windows (#2176).** A window can name a time span instead of a bar count, so one window keeps the same horizon on every candle interval. Use a string (`"slow": "7d"`) or an object with `span` (`"medium": {"classifier": "composite", "span": "2d"}`). A span is a positive whole number followed by `m`, `h`, `d` or `w` (a day is 24 hours, a week 7 days); months and years are refused. An object sets exactly one of `period` or `span`, and unknown or `null` window fields fail the load. The scheduler resolves each span to `ceil(span / timeframe)` bars on the strategy's regime timeframe (`regime.timeframe` when set, else the strategy's `args[2]` timeframe): `7d` is 2016 bars at `5m`, 336 at `30m` and 168 at `1h`. A span that resolves to fewer than 2 bars is refused. Spans run only on Hyperliquid candle routes: the load refuses a span when any regime-enabled non-options strategy uses another data source, and refuses a span whose full candle demand (warm-up for both classifier views, margins and closed-bar padding) plus the 50-bar fetch margin passes the 4998-bar Hyperliquid response limit. Integer and `period` windows behave as before. `go-trader inspect <id>` shows the configured span and the resolved bars. On SIGHUP a period-to-span change that resolves to the same periods and candle demand on every consuming timeframe applies in place (same bundle key and history) and does not change directional certification; any other window change, and a `regime.timeframe` change while spans are configured, needs a restart. A span directional window counts as certified only with a certificate entry whose `window` matches the resolved period and thresholds.

**Regime-aware ATR multipliers (HL perps).** With `regime.enabled`, swap scalar stop/TP fields for `*_regime` siblings (`stop_loss_atr_mult_regime`, `trailing_stop_atr_mult_regime`, `tiered_tp_atr_regime`, `tiered_tp_atr_live_regime`). `{"use_defaults": true}` expands a baseline table; explicit form requires all three ADX labels. Regime is frozen at open for stops; live TP regime refs re-resolve each tick. (Renamed #1475; pre-v19 spellings `stop_loss_atr_regime`/`trail_stop_atr_regime` migrate on load.)

**Regime history.** The scheduler stores regime labels and changes for every processed bundle, also while `regime.transitions.enabled` is off. Changes seen with alerts off are stored as suppressed, and an alert never sends for a change from before it was enabled. `regime.history_retention_days` sets how long rows stay. `GET /api/regime/history` serves the rows on the loopback status server with `status_token`.

### Correlation Tracking

Opt-in via `correlation.enabled: true`. Warns when a single asset exceeds `max_concentration_pct` (default 60) of gross exposure or `max_same_direction_pct` (default 75) of strategies on an asset share a direction.

### Auto-Update & DM Upgrades

`auto_update`: `"off"` (default), `"daily"`, or `"heartbeat"`. When an update is found, channels are notified; with `discord.owner_id` set, reply **yes** to a DM to run `scripts/update.sh` and restart. Post-upgrade, new config fields may be collected via DM (10-minute window per field). Discord user ID: right-click username → **Copy User ID** (Developer Mode: Settings → Advanced).

### Discord Settings

| Field | Description |
|---|---|
| `discord.enabled` | Toggle Discord notifications |
| `discord.token` | Leave blank — set `DISCORD_BOT_TOKEN` env var |
| `discord.owner_id` | Owner DM for upgrades + config migration (`DISCORD_OWNER_ID`) |
| `discord.channels` | Map keyed by `spot` / `options` / `<platform>` / `<platform>-paper` |
| `discord.trade_alert_channels` | Optional per-type trade-alert routing; SIGHUP-reloadable |
| `discord.slash_commands` | `false` (default): no slash commands; the daemon removes its `go-trader-` commands once per start. `true`: a background worker registers and maintains them, and trading never waits for it. Restart-required. Use one bot application and token per instance. Turn it on before you update if you resolve live holds with slash commands (SKILL.md § Discord Slash Commands) |
| `telegram.trade_alert_channels` | Same override for Telegram |

### Summary Frequency

Top-level `summary_frequency` map keyed by channel name. Trades always post immediately.

```json
{ "summary_frequency": { "spot": "hourly", "hyperliquid": "every", "topstep": "30m" } }
```

Values: `every` / `per_check` / `always`, `hourly`, `daily`, Go durations (`30m`, `2h`), or `""` (legacy defaults). Wall-clock based, persisted in SQLite.

### Strategy Entry

| Field | Description | Default |
|---|---|---|
| `id` | Unique identifier (e.g. `hl-momentum-btc`) | required |
| `type` | `spot` / `options` / `perps` / `futures` / `manual` | required |
| `platform` | `binanceus` / `deribit` / `ibkr` / `hyperliquid` / `topstep` / `robinhood` / `okx` / `luno` | required |
| `script`, `args` | Python entry-point + argv (auto-filled for `manual`) | required |
| `capital` | Virtual starting capital in USD. May be omitted only when every member of one supported 2+ live perps wallet uses shared-wallet pool budgeting with `margin_per_trade_usd` | 1000 |
| `max_drawdown_pct` | Per-strategy CB; peak-relative (spot/options/futures), margin-relative (perps) | spot 5, options 10, perps 5 |
| `circuit_breaker` | Set `false` to disable both CB arms; latched CB still drains. Paper strategies arm no breaker unless root `paper_circuit_breakers` is `true` (alerts need `notify_paper_circuit_breakers`) | enabled (live) |
| `llm_entry_analysis` | `{enabled, model, max_debate_rounds, timeout_s, notify_dm, notify_channel}` — post-open LLM multi-agent entry commentary (advisory only; never touches the trade). Digest defaults to DM (`notify_dm` on); the shared channel is opt-in (`notify_channel` off) | disabled |
| `di_momentum_alert` | `{enabled, profiles:[{name, timeframe, period, adx_threshold}]}` — advisory DI/ADX momentum warning for an open Hyperliquid perps or `manual` position on closed candles; warns when momentum turns against the position and once when it recovers; never changes a trade or stop. Needs `market_feed` `websocket` or `shared`; on a `manual` strategy the args symbol must equal `symbol`; example profiles `30m_28` (30m, 28, ADX 18) and `5m_24` (5m, 24, ADX 20); see SKILL.md Momentum Warning | disabled |
| `live_atr_stop` | `{policy, max_widen_ratio}` — opt-in for Hyperliquid perps and live Hyperliquid `manual` strategies with a fixed or trailing ATR stop. The stop follows the ATR of the latest closed bar instead of keeping the entry-ATR distance. `tighten_only` (the default when a block is present) only moves the stop closer; `bounded_widen` may also widen it, needs `max_widen_ratio` above 1 and at most 2, and a liquidation clamp turns widening off for that position. `frozen` or an absent block keeps today's behavior. A missed or unconfirmed update holds the stop and alerts; restart-required | absent |
| `regime_override_allowed` | Opt-in. Lets an operator set a temporary regime label for this strategy with `./go-trader regime-override set\|clear\|show <id>` (set and clear need a running daemon and a Discord `confirm`). Needs `regime.enabled` and a decision that reads the regime label. The measured regime keeps recording; the override only changes this strategy's decisions and can expire after a time limit | false |
| `interval_seconds` | Check interval (0 → global) | 0 |
| `htf_filter` | Higher-timeframe trend filter (50-EMA on the default higher timeframe). Missing, short or unusable higher-timeframe candles hold new entries and additions while closes and protection continue, and repeated failures alert; restart-required | false |
| `strategy_engine` | HL perps and `manual`: `"go"` (no Python child) or `"python"`. The root key of the same name is the default of each one, live and paper. A live strategy also takes `"shadow"`: Python decides and Go is compared in the background. Needs `market_feed` `websocket` or `shared`; a check that Go does not support runs Python. A Binance US paper spot strategy and an IBKR options strategy use the same key, need `binanceus_client.reads` `"go"` and do not need `market_feed`. Robinhood has no engine setting; see SKILL.md Go Strategy Engine | `"go"` |
| `closed_bar_decisions` | Binance.US spot, OKX spot/perps, HL perps — signal, entry ATR and entry sizing use the last closed bar (as the backtester does); protection keeps current prices; restart-required | false |
| `resting_tp_trade_through` | HL perps paper only — a tier take-profit books only after a completed bar since entry traded one tick past the venue-rounded limit (the backtester models the same rule with `--resting-tp-trade-through`); live is unchanged; JSON `true`/`false` only; restart-required | false |
| `open_strategy` | Co-located ref `{name, params}` overriding entry; falls back to `args[0]` | null |
| `close_strategy` | Single `{name, params}` close evaluator ref | null |
| `leverage` | Perps — exchange leverage (also sizing if `sizing_leverage` omitted) | 1 |
| `sizing_leverage` | Perps — order sizing multiplier | `leverage` |
| `margin_per_trade_usd` | Live HL/OKX perps — per-open margin cap. In shared-wallet pool mode, notional = `min(cap, account equity − deployed wallet margin) × leverage`, with each position reserved at the larger of entry-price or mark-price margin | omitted |
| `stop_loss_pct` / `stop_loss_margin_pct` / `stop_loss_atr_mult` / `trailing_stop_pct` / `trailing_stop_atr_mult` | HL perps — at most one positive value; live OKX perps arm an exchange stop only when one is set (no regime ATR stops; needs `check_okx.py`); all omitted → `default_stop_loss_atr_mult × entry_atr`; `0` opts out. `trailing_stop_pct: 0` beside a positive `stop_loss_pct`, `stop_loss_margin_pct` or `trailing_stop_atr_mult` is refused at load; beside a positive `stop_loss_atr_mult` it is valid and the fixed ATR stop arms | omitted |
| `trailing_stop_min_move_pct` | HL and OKX perps trailing stop debounce (HL OID cap 1000) | 0.5 |
| `margin_mode` | HL perps — `isolated` / `cross`; from flat only | `isolated` |
| `direction` | Perps — `long` / `short` / `both` | `long` |
| `allowed_regimes` | Whitelist for new entries; requires `regime.enabled` | (no gate) |
| `regime_gate_window` / `regime_atr_window` / `regime_directional_window` | Multi-window selectors | legacy |
| `theta_harvest` | Early-exit config for sold options | null |

Shared-wallet pool budgeting is enabled structurally: configure at least two live Hyperliquid or OKX perps strategies on the same process account, omit `capital`, `capital_pct`, and `initial_capital` from every member, and set a positive `margin_per_trade_usd` on every member. Mixed pooled/allocated members are rejected. Missing account balance data blocks opens/adds/flips but never blocks closes. Portfolio risk may reuse the immediately preceding real pooled balance for one failed risk evaluation; without that snapshot it suppresses only equity drawdown while perps-margin protection stays active. Flip release uses the position's stored leverage so it exactly cancels reservation after config changes. Operator TOTAL counts a freshly fetched wallet balance even when per-member ledger attribution fails. Switching back to allocated capital requires a restart and reseeds the virtual cash book once while preserving pool-era gains/losses. If a `capital_pct` balance cannot resolve during that restart, the strategy stays manage-only so exits and protection continue, and a later restart retries the transition. Restart never auto-clears a pooled wallet's portfolio kill switch.

### Custom Strategy Parameters

Per-strategy `params` merges under built-in defaults (config wins; runtime data wins over config).

```json
{ "id": "ts-st-es", "type": "futures", "platform": "topstep",
  "script": "shared_scripts/check_topstep.py",
  "args": ["supertrend", "ES", "5m", "--mode=paper"],
  "params": {"multiplier": 2.0, "atr_period": 10} }
```

### Theta Harvesting (Options)

`profit_target_pct` (% premium captured), `stop_loss_pct` (% premium lost), `min_dte_close` (force-close inside N days).

Harvest acts only on a leg with a successful mark in the running process that is at most 1.5 strategy intervals old and before the expiry cutoff, so the first options cycle after a restart closes nothing. Marks come from the strategy's platform: Robinhood in Go (a leg keeps the source of its entry: Robinhood quotes when the config set that basis, see the platform table, with no new mark while the login is lost; else Black-Scholes on measured inputs), Deribit from the exact instrument, OKX from the Deribit source labelled `deribit_proxy`, IBKR from `shared_scripts/fetch_option_marks.py --platform=ibkr` (Black-Scholes on BinanceUS spot and the entry's 14-day measured volatility, source `binanceus_black_scholes_hv14`; no spot strategy is needed). An IBKR leg stops marking at 16:00 Europe/London on its expiry date and settles from 16:05 London at the dated BinanceUS 15:30–16:00 London one-minute VWAP (`binanceus_spot_vwap_1530_1600_london`). An expired leg with no valid settlement price stays open as `settlement pending` and books nothing until the price arrives (SKILL.md § Option marks and settlement).

```json
{ "theta_harvest": { "enabled": true, "profit_target_pct": 60, "stop_loss_pct": 200, "min_dte_close": 3 } }
```

---

**Dashboard partition selector.** The dashboard toolbar shows a partition selector whenever the process owns two or more partitions, which a live plus default-paper deployment already meets, folded sources or not. The selector lists live, the default paper partition and each folded source. The selection is carried on every panel read as `?partition=live|paper|paper:<source id>`, so the strategy list, overview, leaderboard, diagnostics, trade attribution, edge check, dead-strategy count, portfolio risk and correlation all show one partition at a time. Diagnostics pages and totals are filtered in the owning state file, so the count matches the rows you can page through. Cash flow stays live-owned and reports itself unavailable for a paper partition; the close-evaluator catalogue is shared by every partition. The selector stays hidden when the process owns one partition.

## Manual Trading on Hyperliquid

Hand-placed positions (or TradingView alerts) tracked for P&L, stops/TPs, and Discord summaries — declare `type: "manual"` and use:

```bash
./go-trader manual-open  hl-manual-btc                                          # defaults: --side long --margin 50
./go-trader manual-open  hl-manual-btc --side long  --notional 500 --atr 250
./go-trader manual-open  hl-manual-btc --side short --size 0.05 --record-only --fill-price 64500
./go-trader manual-open  hl-manual-btc --limit-price 68000 --side long --margin 50
./go-trader manual-open  hl-manual-btc --limit-price 68000 --tif Gtc --expire-after 4h
./go-trader manual-cancel <limit-order-id>
./go-trader manual-clear-limit-row <order-oid> --flattened     # discard an off-book row you closed by hand
./go-trader manual-clear-send-intent <intent-id> --flattened   # close an unresolved Go order record after you checked the venue
./go-trader manual-update-sl hl-manual-btc --trigger 66000
./go-trader manual-cancel-sl hl-manual-btc
./go-trader manual-close hl-manual-btc [--qty 0.025]
./go-trader force-close hl-tcross-eth-live [--qty 0.025]                 # live HL perps strategy close
```

Sizing: mutually exclusive `--size` / `--notional` / `--margin` (default `--margin 50` when omitted). `--side` defaults to `long`. Omitting `--atr` auto-fetches ATR(14); leverage-aware fallback if fetch fails. SL + tiered TPs placed inline so the position is never naked.

**Close defaults (#1115/#1135):** with `regime.enabled` and a resolvable per-regime trail, manual defaults to `trailing_tp_ratchet_regime` (regime trail owns the SL); otherwise `tiered_tp_atr_live` + scalar **2.0×ATR** SL (#1121). Override via `close_strategy`, stop fields, or `user_defaults.manual` (hot-reloadable via SIGHUP). Fleet close ladders live under `user_defaults.close`; standalone `*_atr_mult_regime` defaults live under `user_defaults.regime_atr`. `user_defaults.close_profiles` (#2175) lets the defaults differ by strategy style (`mean_reversion`, `trend`, `other`) and candle timeframe: strategies with `close.params.use_defaults: true` take the first matching profile's tiers; explicit strategy values still win.

Operator guardrails, refusals, and the queueing model: [SKILL.md](SKILL.md) § Manual Trading.

`manual-update-sl` / `manual-cancel-sl` queue daemon-side cancel-then-place edits — rejected when automated ATR/regime/trailing protection would re-pin next cycle. `force-close` is for live Hyperliquid `type=perps` strategy positions; it submits the reduce-only close and queues the fill for the scheduler to adopt into state/trades. `--dry-run` previews without exchange calls. Limit opens are post-only (ALO) by default or GTC with `--tif Gtc`; scheduler polls fills each cycle.

---

## Backfilling Hyperliquid Fees

```bash
./go-trader backfill hl-fees --strategy hl-btc-momentum               # dry-run
./go-trader backfill hl-fees --all --apply                            # apply (stop daemon first)
./go-trader backfill trade-ledger --all --apply                       # shared-wallet gross-PnL migration
```

Full backfill procedure, skip reasons, and the cash-replay gate: [SKILL.md](SKILL.md).

`--apply` refuses while another `go-trader` process holds the same DB. Trade-ledger backfill is idempotent — run once after adopting the gross-PnL convention.

---

## Trade Diagnostics

```bash
./go-trader diagnostics                              # all strategies
./go-trader diagnostics --strategy hl-btc-momentum
```

Per-trade quality report over closed positions: MFE/MAE/capture ratio, win rate
and NET PnL split by regime-at-open and direction, with sample-size-gated
findings and the exact backtest command to validate each one. Read-only against
the state DB; never blocks or alters a close. Net PnL is the position's whole
ledger (opening and closing fees and booked funding); an old row with no
position ledger keeps its own recorded result and the report says how many do.

A background worker reads the candles of each trade. Go reads them for Binance
US, Robinhood coins and Hyperliquid, and Python for the other platforms, for
Robinhood stock and when the reads of a venue are set to `"python"`. For Binance
US and Robinhood coins MFE, MAE and capture ratio are saved only when no candle
of the trade is missing (SKILL.md § Trade Diagnostics).

The dashboard's **Trade attribution** panel (`GET /api/attribution`) groups
closed positions by strategy, exit reason, entry regime or entry style and shows
wins, losses, booked net, entry and exit quality, slippage, fees, funding and an
unsplit remainder that reconciles every group to booked net. A value it cannot
prove shows as unavailable with its reason (SKILL.md § Trade attribution).

The dashboard's **Edge check** panel (`GET /api/strategies/edge`) lists, for
each configured strategy, the booked return on opening notional after fees and
bound funding, and one verdict for its partition: below or above a threshold
you choose (0 to 200 basis points), inconclusive, not enough data (fewer than
30 closed positions or 10 close days), evidence incomplete (too many excluded
positions, or closes or costs it cannot assign), or unsupported. Strategies
below the threshold are listed first. The panel changes nothing; pause a
strategy from its Controls panel (SKILL.md § Edge check).

The dashboard's **Backtest Drift** panel (`GET/POST /api/drift/runs`,
`GET /api/strategies/<id>/drift`) compares each Hyperliquid perps strategy's
in-process booked ledger against a deterministic backtest over frozen market
manifests (`backtest_drift.frozen_inputs_dir`) or shared-weight-budgeted venue
history, showing per-strategy strict or approximate verdicts, refusal/mismatch
reasons, net drift in USD and basis points of opening notional, and the full
comparison report. It is read-only and never alters config, state, or orders
(SKILL.md § Backtest drift runs).

---

## Build & Deploy

Canonical path: `scripts/update.sh` — pre-update snapshot → `git pull --ff-only` (or `--rsync-from`, which keeps the deployment `.git` frozen) → `uv sync --no-dev` → version-stamped `go build` → pre-swap `probe` → atomic binary swap → optional restart with `/health` verify and full snapshot recovery (code, git HEAD and index, `.venv`, binary, unit, journal, and egress controller, followed by an owner `probe` and `/health` check) on failure at any phase. `probe` checks each Python operation that the config can use, and a broken optional tool also stops the update. At a start only the operations that trading needs can refuse; a broken optional tool is disabled with a reason, and a config that trades only in Go starts without Python. These checks do not detect a Go/Python release mismatch — always deploy with `scripts/update.sh` rather than hand-rolled rebuilds.

```bash
sudo bash scripts/update.sh --restart                              # systemd (default)
bash scripts/update.sh --restart --restart-mode signal             # bare-process (pidfile + run.sh)
bash scripts/update.sh --rsync-from /path/to/staged-build --restart
bash scripts/update.sh --all --restart                             # batch all instances
sudo bash scripts/update.sh --clear-recovery                       # clear an incomplete-recovery marker after inspection
```

When your own account owns the deployment tree, run `bash scripts/update.sh --restart` without `sudo`; the script calls `sudo` itself only for the systemd steps. As root, the update refuses a tree whose owning account runs any unit without the `go-trader@.service` sandbox (SKILL.md § Auto-Update, "Root on a tree another account owns").

Optional: `sudo bash scripts/shared-feed-convert.sh plan --consumer <unit>` starts a checked, reversible conversion to the shared market feed. Updates never run it. See SKILL.md § Shared market feed.

| Change | Action |
|--------|--------|
| Go or Python source | `sudo bash scripts/update.sh --restart` |
| Config (hot-reloadable subset) | `systemctl kill -s HUP go-trader` |
| Config (roster, script/args/type/platform, `regime` block) | `systemctl restart go-trader` |
| Service file | `systemctl daemon-reload && systemctl restart go-trader` |

Restart modes, batch discovery, and graceful drain: [SKILL.md](SKILL.md).

### Egress proxy mode (optional, Linux)

To send all exchange traffic through one proxy (for example a remote proxy or a Gluetun sidecar) and block every direct connection, set `GO_TRADER_EGRESS_PROXY=http://user:pass@proxy.example:3128` (also `https`, `socks5`, `socks5h`) in the service environment file, optionally add `"egress": {"proxy_required": true}` to the config, and run `sudo bash scripts/egress-install.sh host --deployment main --unit go-trader.service`.
A root-owned egress controller then runs the service in a network namespace whose only exit is a relay to that proxy, so Go, Python, native libraries and every child process can reach venues only through it; without the controller the service refuses to start in this mode.
Manual venue commands run through `sudo /usr/local/libexec/go-trader-egress/main/go-trader-egress-controller launch --manifest /etc/go-trader/egress/main.json -- manual-open ...`, and updates stay `sudo bash scripts/update.sh --restart`.
With `"notifications_direct": true` (and `--notify-user`), Discord, Telegram and issue reports go direct through a separate notification broker, so they keep working while the proxy is down.
While the proxy is down the bot cannot close positions; only protection already resting on the exchange keeps working.
Docker: `docker/compose.egress.yaml` (docs/DOCKER.md § Egress proxy mode). Full mechanism: [SKILL.md](SKILL.md) § Egress Proxy Mode.

---

## Monitoring

```bash
systemctl status go-trader
curl -s localhost:8099/status            # live prices + P&L
curl -s localhost:8099/health
open http://localhost:8099/dashboard     # charts, trades, equity, regime badge, tuner, reports
open http://localhost:8099/tuning        # research-run tuning page (suggest-only)
journalctl --namespace=+go-trader -u go-trader -n 50
./go-trader inspect <strategy-id>        # resolved config + SL/TP provenance
./go-trader inspect --all --json
./go-trader agent-info                   # capabilities, schema, env vars, live state
```

**Logs live in their own journal namespace.** Both shipped units set `LogNamespace=go-trader`, so every go-trader unit logs to a separate journal with its own size cap, and none of its lines go to `/var/log/syslog`. A plain `journalctl -u go-trader` shows only systemd's start and stop lines. Add `--namespace=go-trader` for the go-trader output alone, or `--namespace=+go-trader` to merge it with the default journal (systemd's own lines for the unit and anything logged before the move). `scripts/install-service.sh` and `scripts/update.sh --restart` install `systemd/journald@go-trader.conf` as `/etc/systemd/journald@go-trader.conf`: `SystemMaxUse=2G`, `ForwardToSyslog=no`, persistent storage. That file is managed by go-trader and replaced on a difference (the old copy is kept as `.prev`). Put local settings in `/etc/systemd/journald@go-trader.conf.d/*.conf` and apply them with `sudo systemctl restart systemd-journald@go-trader.service`. Journal namespaces need systemd 245 or newer; on an older systemd the installers warn, skip the config, and systemd ignores the unit line, so logs stay in the default journal.

**Paper instances get a lower CPU weight.** A config with `"paper_only": true` refuses every live strategy, and for its `go-trader@<instance>` unit `scripts/install-service.sh` and `scripts/update.sh --restart` write the managed drop-in `40-go-trader-cpu.conf` with `CPUWeight=20` (set `GO_TRADER_PAPER_CPU_WEIGHT` in the unit environment to change it, `0` for none), so live instances on the same host keep their CPU share. Check it with `systemctl show -p CPUWeight go-trader@<instance>.service`.

Loopback-only status server (`localhost:<port>`). Dashboard includes candle charts, trade history, equity sparklines, strategy tuner, and `/reports`. The strategy chart and the trade review chart show a volume pane when the bars carry volume (hidden for trade-derived bars) and a bar readout of open, high, low, close, change from the previous close and volume; a value the bars do not carry reads `unavailable`. Both charts offer candle, hollow candle, bar, line, area, baseline and Heikin Ashi (derived) types; normal, logarithmic and percentage scales; local time or UTC; last-price line and label switches; fullscreen; PNG export of the chart canvas; and studies (SMA, EMA, Bollinger Bands, VWAP from the first loaded bar, RSI, MACD, ATR) with bounded inputs, warm-up shown as `unavailable`, and no studies on trade-derived bars. The display settings are saved in this browser only (`goTraderChartPreferences`, no token), and a blocked or failed save keeps them for the open page. The strategy chart draws `Book entry` and `Book-tracked stop` lines for an open regular position only when the status and the market candles match the same strategy and symbol (a live stop also needs its stop order id); it draws no take-profit or liquidation line. The charts use TradingView Lightweight Charts v5.3.0 (Apache 2.0; license and notice at `/dashboard/lightweight-charts.LICENSE.txt` and `/dashboard/lightweight-charts.NOTICE.txt`), and each chart page shows the attribution notice. The library's logo link on the chart opens `https://www.tradingview.com/?utm_medium=lwc-link&utm_campaign=lwc-chart&utm_source=<host><path>&utm_content=lwc-5.3.0`, so a click sends the dashboard host name and page path to TradingView in the address; the pages send no referrer. A chart failure shows in the chart area and leaves the rest of the page working. The strategy chart has a timeframe select, loads older bars as you scroll left and updates the newest bars in place without resetting your zoom. Chart, preview and review candles never come from the exchange on demand: they come from the bars the market feed already holds, from a read-only candle archive you publish with `scripts/candle-archive-publish.py` (`dashboard_candles.archive_dir`), or, for the chart only, from labelled bars built from your own trades; trade review saves only against a complete archive window (SKILL.md § Dashboard Candle Sources). A trade history row opens a review window where you save preferred entry and exit labels, and suggest-only trade mark analysis (Anthropic API or your own Claude Code session) turns saved labels into research suggestions. Paper strategies can be flattened with the `/go-trader-paper-close` command or the dashboard, and `remove-strategy` refuses while a strategy holds positions. A separate `/tuning` page launches persistent research retunes across one or more strategies and diffs the ranked results against live config — suggestions are never auto-applied. Set `status_token` for mutating API calls from the browser. Prefer VPN or reverse proxy over binding `0.0.0.0`.

**Tailscale Serve** — publish HTTPS on the tailnet while go-trader stays on loopback:

```bash
tailscale serve --bg --https=8443 http://127.0.0.1:8099   # live (8099)
tailscale serve --bg --https=8444 http://127.0.0.1:8100   # paper instance (8100)
```

Open `https://<node>.tailnet.ts.net:8443/dashboard`. `status_token` still applies.

`inspect` is read-only against live deploys — shows which stop field won, resolved TP tiers, and direction provenance. Discord summaries: header shows aggregate initial capital; table columns `Value | PnL | PnL% | DD | Wallet% | Tf | Int | #T | W/L` plus Book Sharpe footer.

---

## Risk Management

- **Portfolio kill switch** — halts at `portfolio_risk.max_drawdown_pct` (default 25); submits real closes on HL / OKX perps / Robinhood crypto / TopStep. Robinhood closes sell at most the go-trader book for each coin; coin above the book in the same account is the operator's, is reported and is never sold. Owner-DM reset confirmation wait is tunable via `kill_switch_reset_dm_timeout` (Go duration string, e.g. `"6h"`; default 6h).
- **Per-strategy circuit breakers** — max-drawdown (24h cooldown) or consecutive losses (default 5, 1h cooldown); threshold and both cooldowns tunable per strategy via `cb_drawdown_cooldown_minutes` / `cb_loss_streak_threshold` / `cb_loss_streak_cooldown_minutes`. HL/OKX perps, Robinhood crypto (at most the strategy's own book; holdings above it are reported, not sold), TopStep auto-close; OKX spot needs manual flatten. Latched HL perps CB still permits trailing-SL management. `circuit_breaker: false` disables firing.
- **Hyperliquid stop-loss** — one positive field among seven mutually-exclusive stop owners (`stop_loss_pct`, `stop_loss_margin_pct`, `stop_loss_atr_mult`, `stop_loss_atr_mult_regime`, `trailing_stop_pct`, `trailing_stop_atr_mult`, `trailing_stop_atr_mult_regime`); all omitted → `default_stop_loss_atr_mult × entry_atr` (1.0); `0` opts out. The loader refuses `trailing_stop_pct: 0` beside a positive `stop_loss_pct`, `stop_loss_margin_pct` or `trailing_stop_atr_mult`, because the zero would hide that stop; `trailing_stop_pct: 0` beside a positive `stop_loss_atr_mult` is valid and arms the fixed ATR stop. A stop past the Hyperliquid liquidation price is clamped, never left unreachable.
- **On-chain N-tier TP/SL** — `tiered_tp_atr` / `tiered_tp_atr_live` (default tiers `[{1.5×, 0.4}, {3×, 0.8}, {5×, 1.0}]`).
- **Trailing-ratchet close** — `trailing_tp_ratchet` / `trailing_tp_ratchet_regime`: cleared tiers tighten a single trailing stop; no fixed on-chain TPs. HL perps + `manual`.
- **AVWAP stop close** — `avwap_stop`: exits when price breaches the anchored VWAP by `buffer_atr_mult`× ATR on the losing side; virtual exit only (no on-chain trigger).
- **Higher-timeframe filter hold** — with `htf_filter: true`, a check whose higher-timeframe candles are missing, fewer than 50 or unusable reports `unavailable`; entries and additions are held (closes, stops and protection continue), 3 consecutive unavailable evaluations (15 or 75 minutes for upstream 429/5xx errors) alert the strategy's channels and the owner, and the first good evaluation sends one recovery. Backtests and the tuning simulator top up a short or non-covering higher-timeframe cache, then refuse one that still is empty, short or not covering the requested range.
- **Regime gate**, **HL margin mode** (`isolated` default), correlation warnings (opt-in), options position limits, theta harvesting.

Latch ownership, the untrusted-reading deferral, the Hyperliquid liquidation guard, and every operator alert: [SKILL.md](SKILL.md).

---

## TradingView Export

```bash
./go-trader export tradingview --strategy hl-btc-momentum --output tv-hl-btc.csv
./go-trader export tradingview --all --output tv-all.csv
```

Built-in mappings cover known OKX/BinanceUS pairs; add `tradingview_export.symbol_overrides` for the rest. Export procedure: [SKILL.md](SKILL.md).

### Booked-ledger export (read-only)

For reconciliation, capture a consistent copy of every state file first, then export one Hyperliquid strategy from that copy:

```bash
./go-trader export capture --config /var/lib/go-trader/config.json --output-dir /var/tmp/ledger-snap
./go-trader export ledger --manifest /var/tmp/ledger-snap/capture.json --partition live --strategy hl-btc-momentum --output hl-btc.ledger.json
```

Capture runs on Linux only: SQLite reads each file through `VACUUM INTO` from a private mount namespace in which the state directories are read-only, so the running scheduler's files, WAL and shared memory are never written. It needs root with `CAP_SYS_ADMIN` or unprivileged user namespaces, and refuses a WAL-mode file that no running scheduler holds open. Each file is captured in its own transaction. The export needs no trading secrets, verifies every hash and the exact file inventory before reading, and writes a new JSON file (schema `go-trader.booked-ledger`, version 5, source kind `capture_snapshot`; it prints `artifact_sha256=<hex>` of the published bytes) that keeps raw fees, gross flags, position and order ids, both `tradeNetPnL` and `tradeLedgerDelta`, and marks missing history as unavailable instead of guessing. Funding with no position stays unallocated; orphan wallet funding is listed separately. Supported owners: Hyperliquid perps and Hyperliquid manual strategies. Version 3 also carries the owner's settings-journal rows as `adopted_evidence`, and version 4 adds the owner's control spans as `control_evidence`, and version 5 adds the strategy engine that made each decision as `engine_evidence`. The scheduler has an in-process form of the same read (source kind `in_process_read`: one bounded read transaction on its own read-only connection, outside the trading locks) for the research worker of issue 2195; no command or route exposes it. `backtest/ledger_evidence.py` turns a version 5 export into a version 7 comparison input (a version 4 export into version 6, a version 3 export into version 5) for `backtest/ledger_compare.py`, which re-derives that evidence; only version 6 and later can prove portfolio-control non-intervention, and only from bound, contiguous control spans with no intervention in the window. The comparison replays on Python unless `--engine go` (or `GO_TRADER_STRATEGY_ENGINE=go`) selects Go, and it refuses a window that the other engine or both engines decided; `--allow-mixed-engines` permits that mismatch but never strict success. Details and refusals: [SKILL.md](SKILL.md) § Booked-Ledger Export.

---

## Trading Fees

| Market | Fee | Slippage |
|--------|-----|----------|
| Binance US Spot | 0.1% taker | 0.05% against the trade (paper and backtest) |
| Deribit Options | 0.03% of premium | — |
| IBKR/CME Options | $0.25/contract | — |
| Hyperliquid Perps | 0.045% taker (also on resting take-profit tier fills); 0.015% maker constant, unverified and not applied to tier fills | 0.05% against the trade (paper and backtest) |
| TopStep Futures | Per-contract (configurable) | 0.05% against the trade (paper and backtest) |
| Robinhood Crypto | No commission (spread embedded) | 0.05% against the trade (paper and backtest) |
| Robinhood Options | $0.03/contract (regulatory fee) | — |

Live fills record exchange-reported fees and order IDs. The fee rates are the code constants. An operator check of a 2026-10-06 live capture ([issue 1726](https://github.com/richkuo/go-trader/issues/1726#issuecomment-6055361624)) reports every booked fee group at or below the 0.045% taker constant and could not classify take-profit tier fills as maker, so paper and the backtester without a maker rate charge taker on tier fills. The live ledger comparison is the one exception: it charges the manifest `maker_fee_pct` on simulated tier fills. The capture is private, so the repository cannot verify this check; the exact account rate and the maker rate stay unverified.

Backtest fee selection ([issue 1916](https://github.com/richkuo/go-trader/issues/1916)): a `--config` run of `run_backtest.py` or `parity_diff.py` charges the modeled fee of the strategy's own platform and type: Binance US 0.1%, Hyperliquid 0.045% (perps and manual), Robinhood spot 0% modeled commission (a research fee; live books the venue-reported fee), Luno 1%, OKX spot 0.1% and OKX perps 0.05%. Every key keeps the 0.05% adverse slippage. Options, futures, manual on another platform and unknown platforms refuse automatic selection (`run_backtest.py` exits 1, `parity_diff.py` exits 2). An explicit `--platform` is a research proxy: it also selects funding and Hyperliquid tier behavior, every other config check still applies, and it prints one `[WARN] platform selection` line when it differs from the automatic key or when automatic selection refuses. A run without `--config` defaults to Binance US. A `--manifest` run takes the platform and costs from the manifest venue and execution spec and ignores `--platform`. The single-run report prints the selected platform, commission and slippage.

---

## Layout & Dependencies

`scheduler/` (Go) · `shared_scripts/` · `platforms/` · `shared_tools/`, `shared_strategies/` · `backtest/` · `systemd/`, `scripts/` · `SKILL.md`, `AGENTS.md`.

Python 3.12+ via [uv](https://github.com/astral-sh/uv); Go 1.26.2; systemd.

---

## Troubleshooting

| Problem | Solution |
|---|---|
| No Discord messages | Check `DISCORD_BOT_TOKEN`, channel IDs, bot permissions |
| Service won't start | `journalctl --namespace=+go-trader -u go-trader -n 50` (the `+` merges systemd's start and exit lines with the go-trader output) |
| Need the per-check detail (script argv, HOLD signals, prices) | Set `"log_level": "debug"` and `sudo systemctl kill -s HUP go-trader`; set it back to `"info"` after. See `SKILL.md` § Adjustable Settings |
| Didn't come back after reboot | Re-run `sudo bash scripts/install-service.sh` |
| Strategy not trading | Circuit breaker in `/status`, verify params |
| Reset positions | `rm scheduler/state.db && systemctl restart go-trader` (remove **every** configured state file: `db_file`, `paper_db_file` and each `paper_sources[].db_file`) |
| Inspect state-file ownership | `./go-trader storage-inspect --config <path>` — read-only; add `--require-idle` to reject while the daemon owns a file |
| Live mode fails | Set env vars from Platforms table |
| "state DB missing but live strategies configured" | Restore `scheduler/state.db` from backup, or `GO_TRADER_ALLOW_MISSING_STATE=1` for first-run. With `paper_db_file` or `paper_sources` set, restore every file together with its `-wal` / `-shm` sidecars, in the order primary, paper, then sources by id |
| Which files does a backup need? | `./go-trader storage-inspect --json --config <path>` names the canonical path and the partitions of every state file; `update_resolve_db_exclude` in `scripts/update_helpers.sh` enumerates the same list for the updater |
| A unit exits 79 after a fold | Two processes cannot own one state file. Whichever scheduler starts **second** fails to take the ownership lock and refuses to start with exit 79; the process already holding the lock keeps trading, so read `journalctl --namespace=+go-trader -u <unit>` for the unit that exited and leave the running one alone. Usually a folded paper unit was restarted or came back after a reboot: disable every folded unit (`systemctl disable go-trader@<instance>.service`) and start only the merged live unit |
| Exit code 78 on startup | A Python script failed its startup check. The log and the owner message name the script, the operation and the strategies that use it. Run `bash scripts/update.sh --restart` so that Go and Python match |
| Exit code 80 on startup | The storage layout was rejected (aliased files, a book in the wrong file, an ambiguous legacy risk row). Run `./go-trader storage-inspect` — it names the file and the identifier |

---

## Risk Disclaimer

This software is provided for informational and educational purposes only and does not constitute financial advice. Trading involves substantial risk of loss; past performance is not indicative of future results. The authors make no guarantees regarding accuracy, profitability, or outcomes, and accept no liability for any losses incurred. You are solely responsible for your investment decisions — only trade with funds you can afford to lose.

*This is not financial advice. Trade at your own risk.*
