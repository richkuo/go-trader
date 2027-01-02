Generated file. Do not edit it. Edit CLAUDE.md and the .claude/rules files it lists, then run `python3 -I scripts/agent_guide.py`.

# go-trader

Mechanism:SKILL.md,docs/POST_UPDATE_HISTORY.md.Never hand-edit `AGENTS.md`
Limits:file<17500B,rule<=8000B,line<=400B,`AGENTS.md`<=28000B.Shorten,drop no guardrail

## Agent guide contract
- Generated: `AGENTS.md`
- Sources: `CLAUDE.md`, `.claude/rules/*.md`
- Regenerate: `python3 -I scripts/agent_guide.py`
- Verify: `bash scripts/check_pre_pr.sh agent-docs`
- Command files: `scripts/agent_guide.py`, `scripts/check_pre_pr.sh`

## Area rules
- Load per `paths:`;subagent/worktree/compaction/new area file:Read first
- `.claude/rules/backtest.md`:harness,registry
- `.claude/rules/deploy.md`:update,units
- `.claude/rules/discord.md`:commands
- `.claude/rules/hedge.md`
- `.claude/rules/market-feed.md`:HL+Binance US,`shared_scripts/`
- `.claude/rules/merge-paper.md`:inspect
- `.claude/rules/robinhood.md`:session,Yahoo
- `.claude/rules/ui.md`:server
- `.claude/rules/workflows.md`:`.github/`

## Env
- Python:`uv run --no-sync python`;scheduler `.venv/bin/python3`;`uv sync`/worktree.systemd:`ProtectSystem=strict`,no `PATH`/`UV_CACHE_DIR`,secrets `/opt/go-trader/.env`,config `/var/lib/go-trader[/<instance>]/config.json`

## Repo (`scheduler/*.go`=`main`)
- Side effects via `runPythonSideEffect*`(HL `orders:go`:`hlOrderOp`,RH:`rhOrderOp`;unknown=hold,resend=`internal/ordersafety`),NEVER `runPython`.Live HL book needs `confirmHyperliquidExecuteFill`(finite `AvgPx`,`TotalSz`>0);`check_hyperliquid.py execute` exits 1 on no fill
- Live RH book ONLY from settled `robinhood_order_attempts` fill(row pre-send,1 unresolved/coin);flat ONLY via fresh strict read;sells<=`quantity_available`,emergency<=book
- `planHLCloseOrder`=SOLE size+mode of SIZED live closes(execute/`type=manual`/force-close/hedge/open cleanup,not whole/ForceFullClose);refetch fail=uncapped reduce_only;short fill books fill.Rearm ONLY `resolveHLCloseRemainderStop`;Q=0 verify-first cancels unconfirmed SL/TP;ONE CRITICAL;`order_outcome`=SOLE outcome
- UI:`mu>strategiesMu`,loopback only(container wildcard+token)
- `config*.go`:`close_strategy` canonical,unknown-key guard
  - On-chain TP gate!=`len(tiers)>0`
  - `CircuitBreaker *bool` via accessors ONLY;`paper_circuit_breakers`=load-stamped paper-only(own `circuit_breaker` wins);`notify_paper_circuit_breakers` gates paper alerts ONLY;both default off
  - `portfolio_risk.paper`/`paper_sources[].portfolio_risk`:evaluators via `partitionRiskConfig`;nested `paper` rejected
  - `portfolio_warning.go`:paused off Top Contributors ONLY if flat(`Quantity==0` regular+option)
  - Live `type: options` refused everywhere(`optionsLiveModeConfigError`)
  - HL perps `trailing_stop_pct:0` with >0 `stop_loss_pct`/`stop_loss_margin_pct`/`trailing_stop_atr_mult`=refused(loader+backtester `UNSUPPORTED_STOP_OWNER`);with `stop_loss_atr_mult` valid
- `close_{defaults,profiles}.go`:system>user>1st-match profile>strategy;explicit `tp_tiers`/stop wins;profiles+`applyUserCloseDefaultRatchetRegimeTrails` pre scalar ATR-stop default;profile exit changes=flat-only(reload+restart)
- `PortfolioScope` from `isLiveArgs`=SOLE mode classifier;`RiskPartition{Scope,Source}`(`live`/`paper`/`paper:<id>`;`paper_source`=`paper_sources` id,never live)=SOLE risk+storage owner.New surface:`activePartitions`,`filterStatesByPartition`/`strategiesInPartition`,never roster.Paper nice ONLY `checkChildPriority`/`hlBatchGroupPriority`;CPU drop-in ONLY `paper_only`
- State:SQLite-only,idempotent migrations.`AppState.PortfolioRisk`/`CorrelationSnapshot`=per-`RiskPartition` maps,read only via `partitionRisk(IfPresent)`/`partitionCorrelation`;`initial_capital` only via `SetInitialCapital`
- Storage:identity map immutable;1 distinct file/partition;lock+save primary>paper>sources by id
  - EVERY DB caller via `StateStore`(`dbForStrategy`,live-only `liveFile`);ids translate INSIDE `StateDB`;load maps(file,scope)->partition;diagnostics by `SourceRole`,NEVER scope
  - New table=SKILL.md Storage Ownership
  - `settings_journal*`:no trade/save gate;writes=companion file ONLY;seal ONLY `SaveAllCycle`;prune=expired
  - Manual acks by ROW ID in-tx,NEVER high-water;book+queued row=ONE tx;failing rows end;unknown ownership errs pre mutation;combined reads fail whole
- `risk.go`:`CheckRisk` skips `manual`
  - Corrupt pos(qty/avgCost<=0)=zero-PnL `*_corrupt` leg,cash untouched
  - Latch:ONE owner/cycle+partition;`DrawdownReadingSubstituted` always labelled;untrusted over-limit defers,never vetoes
  - Paper `equityTrusted`=true
  - `ResetPortfolioKillSwitchManual`=sole DM reset,applied cycle-boundary ONLY(prompt code+latch instance);`AutoResetConfirmedFlatKillSwitch` live+paper;`ClearLatchedKillSwitchSharedWallet` `ScopeLive` only
  - Every reset keeps peak+sets `PeakRebaselinePending`;new peak ONLY first eligible reading(`scopePeakRebaselineEligible`),ONE `SavePartition` tx;new latch cancels;pending blocks peak raise(zero peak still seeds)+basis migrations
  - `daily_loss.go`:hold-only,UNLATCHED pure read,PRE-FEE realized PnL,never force-closes,per partition;new `portfolio_risk` gates copy it
  - `exposure_cap.go`:blocking-only,direction-aware;1 model `computeAssetDeltas`(+`ComputeCorrelation`)
  - `notional_cap.go`:hold-only via `pausedBlocksSignal`,never skips cycle,restart-required
  - `replay_{log,mirror}.go`:DEFAULT-OFF,HL perps,flat-only hot-reload,1 mirror/source
- `hl_batch.go`:shared-state failure=same-cycle per-strategy fallback,never blank close/SL/ratchet/protection/hedge.Missing `closed_bar_decision`/`htf_filter` echo=script err,holds signal
- Paper HL book ONLY via `mutatePaperPerpsBook`;never `DailyPnL`/CB/losses;unresolved=held,NEVER booked 0.`HLFillLookup.Px`=VWAP;`ClosedPnLGross` never into `Trade.RealizedPnL`;unconfirmed SL fills=gaps,never books
- `strategy_engine*.go`/`strategyengine/`/`optionengine/`:HL perps+`manual`,RH,paper BinanceUS|IBKR options ONLY;own>root>`go`(RH:no setting);unrunnable=Python+reason,own spot|options `go`=refuse;`shadow`=own live key ONLY,never acts/waits/fetches;mirrors whole Python check+live lot gate,edit both;frames immutable;err fails check,no retry
- `pause.go`:paused!=`dueStrategies` skip;`pausedBlocksSignal` holds pos-increasing,all 6 regime-gated sites(+per-scope persistence hold,HTF `unavailable`);closes/trailing SL/ratchet/protection pass
- `regime*.go`:stamp all 5 execute dispatches;strip `sl_after` pre ATR parse;`regime_unified.go` owns SL;directional policy DEFAULT-OFF;`regime_side` flat-start,live cert|ack,cert gate probe+changed-reload ONLY,echo-gated;profile allocation flat-only;dynamic/divergence HL-live only
  - Alert span=bundle spec(`tradeAlertRegimeConfig`):`regime.timeframe` else `Args[2]`,NEVER `sc.Timeframe`;options own fixed spec,never `cfg.Regime`
  - Span windows(`regime_window_span.go`):`regimeConfigForStrategy` resolves pre period reads;check scripts get period-only specs;HL candle sources ONLY;in-place reload ONLY if consumers share one spec;span directional window needs cert entry `window`
- `trailing_tp_ratchet*`:NO on-chain TP;HL perps+`manual`;it+`hedge.go` reload-blocked if open;hedge backtester-rejected
- `hurst_gate.go`:DEFAULT-OFF,no shipped threshold;holds pos-increasing only,fail-closed FLAT-ONLY;`metrics["hurst"]` ONLY from composite classifier;stays in `run_backtest.py` `stop_keys`
- LLM entry:advisory;`spawnPythonProcess` NEVER `runPython*`;paid send NEVER resent;sole `llm_verdict` writer
- `di_momentum_*`:advisory,DEFAULT-OFF,HL perps+`manual`(args coin),no trade/stop/feed/save effect;reserve>send once;no engine retry
- Trade marks(`trade_review*.go`,`trade_feedback*.go`):append-only,no config write;recheck under `configWriteMu`;paid call:check first,no retry
- Marks:own venue,never `AvgCost`;gap=no paper close(`unpriced_book`)
- `removeStrategyGuarded` refuses with pos rows,unpaused,mirror,queued row;`tradeActionMu`>`configWriteMu`>`mu`
- `scale_in.go`:geometry frozen via `RiskAnchorPrice`,never blended `AvgCost`
- `manual*.go`:kill-switch+CB gated;SL edits queue `PendingManualAction`(book written ONLY by re-arm/restore);rejected close never assumes unconfirmed cancel spared trigger;verify-first SL+cancelled-TP restore,NEVER 2nd placement path;unverified=CRITICAL;adopted SL edits never gate;`force-close` live HL perps only
  - `StopOverride`(percent open)=SOLE stop owner,auto tighter-only;`Hold`=no auto stop;fill ONLY by own OID
- Paper manual(`portfolioScopeFor`):venue cmds+dashboard refuse pre-state via `manualPaperVenueActionRefusal`;record-only+paper-close book;cycle close=`queuePaperManualCycleClose`,never an order.HL writes need `hlWriteAuth`(zero=deny):strategy/hedge/account-recovery ONLY.`paper_only`=no side-effect write;read-only launch never carries write argv
- Paper manual limit row(`paperManualLimitRowOwner`):ALWAYS due for orphan cancel lane,live script ONLY;no live script=`orphanLimitStateUnscripted`+`operator_required_since` once(clear:`manual-clear-limit-row --flattened`);startup WARN+DM per row
- CLI `manual-open`/`manual-add` order:`admitManualEntry` pre-store in ALL feed modes,owner marker+witnesses or standalone locks,else REFUSE;waited regime pending rechecks gates
- Liquidation guard:CLAMP,never refuse to arm;ONE-WAY TIGHTEN at 0.5% buffer;0=unknown,never persisted;unclampable REFUSES;unreadable outcome keeps state
- Boot `validateHLStopWithinBankruptcyBound` mirrors `LoadConfig` stop-owner resolution
- HL protection:reduce-only;on-chain TP needs `strategyUsesTieredTPATRClose`+live=`close_owner` marker+echo(no echo=hold),NEVER nil `CloseStrategy`;evaluator fallback ONLY if nothing rests/armed+tiers unplaceable
  - `SLAfterMoved`:kept trigger ONLY,tighter-only;lost=CRITICAL
  - Shared floor:<$10 shared-coin close escalates ONLY if every peer flat on-chain(refetched)+in book,pre SL blocks,else 1 alert+hold;`venue_rejected` never resends;re-arm(7 owners) same-cycle ONLY after SUBMITTED cancel;any 2nd refusal holds;manual guard skips queued-row symbol;failed-close owner re-arms SL leg ONLY,3 blocks=CRITICAL;unknown TP place=armed,no re-place
  - Operator floor(`decideOperatorSharedCloseFloor`):same test+side+no larger,else refuse,no hold;unreadable mark skips escalation
- OKX perps stop:opt-in;arm after save;geometry or refuse
- `python_contracts.go`:unsure=required,never vetoes orders;optional=`admitPythonTool` lease;`probeArgv`/`probeCompositeArgv`:new runtime CLI flag>both
- `--bootstrap-md`=`AGENTS.generated.md`,NEVER `AGENTS.md`
- New `run*Check`:failure notifier
- Queued alerts(feed,momentum,disk):`alertDeliveryService`,1 try
- Shared wallet:PRE-FEE `realized_pnl`,net via `tradeNetPnL*`
- Pool budgeting:2+ live HL/OKX perps omit capital fields,`margin_per_trade_usd`>0;allocated-pool flat-only
- Kill switch:`planKillSwitchClose`>`OnChainConfirmedFlat`;HL/OKX perps flat ONLY via strict account-bound read after last close attempt(any nonzero row blocks,closer reply=report);reset prompt single-flight;cancel each `pending_limit_orders` ROW pre-flatten;never gate `reconcilePendingLimitOrders` on kill-switch;cancel!=adoption,never auto-delete unadopted fill
- Orphan limit cancel:cancel-only lane,status-FIRST finalize,books NO fill;`orphanLimitCancelState`=SSoT(off-book fill=UNTRACKED POSITION)
- `limitFillExposure*`:books limit fill ONLY once live exposure confirms;per-coin total,never per-row greedy;fail-closed same-dir+contained;`unreadable`/`unbacked` refuse book+block delete
- Limit rows:`decideLimitRowProof`=SOLE book+delete rule(reconcile,orphan,kill switch,manual close/add);delete ONLY terminal+off-book+proven fills==durable booked,guarded;no proof fields/unknown=hold,NEVER 0;uncertain coin peer holds group;book+trades+watermark ONE tx under try manual lock;marker ONLY terminal off-book evidence;`open_order_oids` raises,never empty on unreadable
  - Positive watermark proven ONLY by `fill_proof_binding`(in `CommitLimitFillAdoption` tx),never trade totals/version;unproven|ineligible-owner positive row=kept+marker,never deleted.Live persistence hold covers startup queue pass,unreadable queue,failed fill commit;saves clear only save failures
  - Unproven/ineligible-owner positive row holds its coin:new limit open refused pre-send in manual-action lock(`limitCoinOperatorHold`),eligible-owner resting orders on it cancel-queued;texts state no booked size
- `platforms/<name>/adapter.py`:platform-qualified imports;options=`shared_tools/option_types.py`;HL `_sz_decimals()`=`name_to_asset`
- `shared_strategies/`:open SSoT `open/registry.py`(required `style`);`open/{spot,futures}/strategies.py`=shims,no edits.Close:`close/registry.py` via `from close_registry_loader import ..`,no bare `import registry`.HL tier parity:`tp_model: resting_limit` evaluators=`buildHyperliquidProtectionPlan`(SSoT `tp_tier_parity.json`);`close_tier_fill_price` paper-only;ladder load=`validateTPTierLadders`

## Patterns
- `go -C scheduler build .`.SKILL.md:platform=Custom Platform Integration;flag=Implementation Patterns
- Subprocess:stdout JSON,exit 1 on error,Go still parses.`egress*.go`:proxy mode attests first,no direct fallback,no creds in output
- Locking:`mu RWMutex`,6 phases(RLock>Lock(CheckRisk)>no-lock subprocess>Lock(execute)>marks>RLock(status));symbol locks>`mu`
  - OUTSIDE `mu`:HL fill resolver,recon-close alerts,`cashflow_journal.go`
  - Skip checks pre spawn;Phase 1 captures `posSide`+`posQty`;`liveExecFailed` guards exec
  - Dispatch by `s.Platform`,never ID prefix
  - HL live=`RunHyperliquidExecute`;futures=`ExecuteFuturesSignalWithFillFee`
- Single `CloseStrategy` owns exit;close pre open;partial close keeps `InitialQuantity`,suppresses SL replace
- `dueStrategies` value-copied:update `cfg.Strategies` first
- Owner=`OwnerStrategyID`;shared-coin reconcile non-destructive;SL attribution by OID+qty,else `hl_sync_external`
- Trades:`is_close`/`realized_pnl`;`#T` counts opens by `(strategy_id,position_id)`
- HL kill-switch shared-coin fill split fail-closed;close short=buy,else sell
- Invert:composer ONLY(`invert_open_signal`+echo);same-side close zeroed
- Output:`sort.Strings`
- Regime:`adx` default,`composite` opt-in;bare `ranging_directional` gates `_up`/`_down`,certs exact
- Registries:all SKILL.md Add Or Change Strategies;edit=regen+build+restart;`no_edge`:1 `--mode=paper`,else `allow_no_edge:true`;snapshot `--list-json` first.CB disable stops new fires only;latched HL-perps manage-only(`Signal=0`,not `continue`)
- HL stops(`EffectiveStopLossPct`):7 exclusive owners(none=`DefaultStopLossATRMult=1.0`);scalar-regime swap blocked if open.`risk_per_trade_pct`:unresolvable stop=fail-closed,exclusive vs sizing_leverage/margin/scale_in.Trailing SL replace only past `TrailingStopMinMovePct`;`stop/TP Q=hlOwnStopShare`;snapshot=full protection surface.Peers share `margin_mode`+`leverage`;`update_leverage` if flat
- SIGHUP `validateHotReloadCompatible` blocks add/remove,script/args/type/platform/HTFFilter,kill-switch identity,`(paper_)db_file`/`paper_source(s)`,effective `storage_strategy_id`,`max_notional_usd`/partition,`market_feed`,`egress`,live `allow_no_edge`
- `SendToPartitionChannels`:live=`SendToAllChannels`;paper=own roster(`resolveTradeChannel`,rebuilt on `ReloadConfig`),never suffix scan,`SendToAllChannels` only if empty

## PRs/issues
- Best solution:cost/time/code never narrow;branch+PR,issue-claim vs code,destructive safety win.ETAs:runs only;complexity=scope+risk
- No bare `#N` in lists;proof after `## Summary`.Bodies end `LLM: <model> | <effort> | Harness: <action>`,no `Co-authored-by`
- Old PR:diff `origin/main..HEAD`(reverts).Reviews:`.github/prompts/pr-review-format-local.md`,never gate on CI;findings:invariant+breaking states(inverse,compound)

## Deploy
- Update ONLY `bash scripts/update.sh --restart`,never Go alone:1 argv contract/SHA;`update_resolve_db_exclude` lists all state files(+`paper_sources[].db_file`)
- Container:image-only;mode=`GO_TRADER_RUNTIME` ONLY;restart=drain+save+exit
- Exit codes(`RestartPreventExitStatus`):probe 78(never from `hyperliquid_agent_status.go`),singleton 79,storage 80
- Ownership over ALL files(+`--once`) precedes migration/startup write;unit edits:`daemon-reload`
- SKILL.md Post-Update Agent Protocol;Python-launcher change:smoke `--once`(daemon off).Failed update restores `update_take_snapshot` copy,never `git reset --hard`

## Backtest
- Look-ahead:bar N fills at N+1 open;regime gate=N-1;closes=closed-bar ATR
- HL perps backtests `--funding charge`;incomplete=no save|promotion.Backtester rejects HL-live-only closes(`regime_window_divergence`/`tiered_tp_atr_live_regime_dynamic`);no options regime gating.M1-M6,auto_suggest,regime promotion,`tune_live.py`=SUGGEST-ONLY:never write live defaults/config/PRs

## Testing
- Unit tests only if no run proves|silent regression:rare venue states,money math,paper/live parity,DB migrations,big refactors
  - Deribit/OKX/Luno/TopStep:no venue tests
  - Else run real binaries(build/`probe`/`--once`);PR:cmds+log lines/criterion
  - Test edit/removal:checkable Outdated/Wrong/Obsolete ground,else fix code
- Suites+`bash scripts/check_pre_pr.sh` pass:`go -C scheduler test ./...`(`-tags pyintegration`=SOLE Python-spawning),pytest `shared_{strategies,tools}/ backtest/`,`shared_scripts/test_*.py` by path.CI `-n auto`:never bare-`import` ambiguous name
- `tiered_tp_atr`/`trailing_stop_atr_mult` need `Position.EntryATR`;`*_live` recompute via `atr_source`;`avwap_stop`=virtual exit only

# Area rules

Each area applies to the files in its scope.

## Backtest

Source .claude/rules/backtest.md. Scope: backtest/**, shared_strategies/**, shared_tools/**, docs/backtesting-registry.md, scheduler/ledger_*.go


- `funding_fetcher.py`:`merge_asof` backward,DISJOINT `funding_coverage`;gaps in coverage:strict download ONLY;`funding_venue_gaps`=venue absent(charge 0);failed refill=NO write;`regime.py` ATR `simple`
- `ledger_compare.py`:sim tier close needs winning `resting_fill`;same costs
- Ledger read:`StateStore.ReadLedgerView` ONLY(own bounded ro txs:journal,then state;fail whole);v5+ derive+rederive;controls,engines verified ONLY by bound spans
- Harness change:row in `docs/backtesting-registry.md`
- SL/TP race default=`ohlc_walk`
- HTF key=candle OPEN time:`.shift(1)` MUST precede `reindex` ffill

## Deploy scripts

Source .claude/rules/deploy.md. Scope: scripts/update*, scripts/install-service.sh, scripts/egress-install.sh, scripts/migrate-service-layout.py, scripts/shared-feed-convert.sh, scripts/test_migrate_service_layout_fixture.sh, scripts/test_update_helpers.sh, systemd/**


- `migrate-service-layout.py`/`shared-feed-convert.sh`:opt-in,NEVER run by update.Layout:enable-intent target authoritative,recovery NEVER restarts source from stale snapshot;feed:failed switch restores byte copy
- Root git via `update_git`(py:exact-tree `-c`),never `*`/config;foreign-owned tree:confined units,Go only from `git archive`,probe as owner;give-back fd-pinned,no hardlinks;root `uv sync` copy-mode;uv/go via `update_resolve_tool`
- Pre-swap:`update_feed_weight_grant_check`(grant+account);update never edits weight record;`probe`:any bad Python contract blocks

## Discord

Source .claude/rules/discord.md. Scope: scheduler/discord*.go, scheduler/config*.go


- `discord_*commands.go`:new mutating cmd:`opsCommandNames`+`slashCommands()`+dispatch;sync only `go-trader-`,no bulk PUT;`slash_commands` DEFAULT-OFF;cmd calls ONLY daemon worker(no `mu`/retry)

## Hedge

Source .claude/rules/hedge.md. Scope: scheduler/hedge*.go, scheduler/config*.go, scheduler/db.go, scheduler/discord_commands.go, scheduler/hl_perps_step.go, scheduler/hl_write_auth.go, scheduler/hyperliquid_*.go, scheduler/inspect_cmd.go, scheduler/kill_switch_close.go, scheduler/main.go, scheduler/tuning_apply_typed.go, scheduler/manual*.go, scheduler/model_only_reconcile.go, scheduler/paper_close.go, scheduler/portfolio.go, scheduler/price_plan.go, scheduler/quote_config.go, scheduler/regime_side.go, scheduler/risk.go, scheduler/server.go, scheduler/settings_journal_projection.go, scheduler/shared_wallet_reconcile.go, scheduler/state*.go, scheduler/trade_*.go


- `hyperliquidPublicTradeAlertRow`:hedge-leg rows private
- `hedge.go`:HL perps only;ONE reconciler(`hedgeTargetDecision`+`runHedgeSync`);ownership ONLY `Position.HedgeFor`;PnL via `RecordHedgeTradeResult`,never `RecordTradeResult`;fail-closed unwind+CRITICAL DM

## Market feed

Source .claude/rules/market-feed.md. Scope: scheduler/*feed*.go, scheduler/hyperliquid_*.go, scheduler/binanceus_*.go, scheduler/venue_*.go, scheduler/price_*.go, scheduler/tuning_activation_guard.go, scheduler/main.go, scheduler/agent_info.go, scheduler/config*.go, scheduler/egress*.go, scheduler/probe*.go, scheduler/server.go, shared_scripts/**, platforms/hyperliquid/**, scripts/*feed*, scripts/fixtures/shared_feed_*, scripts/update_helpers.sh, scripts/migrate-service-layout.py, scripts/hl_request_ledger/**, shared_tools/hl_*


- `market_feed_*.go`:`role: feed` runs pre-`LoadConfig`(no DB/lock/probe)
  - Seal bytes immutable;missed/evicted/pre-start key=`unavailable`,no current data;sealer takes no `mu`
  - Consumer(`websocket|shared`):1 sealed stdin `marketSnapshot`,paper funding=seal;missing frame=error,no private fetch;1 deadline/cycle,degraded snapshot non-nil,primary>backup;backup fills ONLY missing|unready candle key,not lookback
  - `/info` ONLY `hlInfoPost`,weight held pre-send(shared:durable,no heap fallback;must-send exempt),refund ONLY `settle`;candle window<=5000 rows;429=host pause,no retry,`rate_limited` til post-pause fetch,not unhealthy
  - `*_client` unset=`go`,hold=Python+reason,no Python fallback;publish pre-read
  - `hyperliquid_{read,order}*.go`:1 op+engine/operation;unreadable=error,not empty
  - `price_*.go`:1 plan+book/cycle,1 lane/source;read ONLY `view(id)`;gap=partition entry hold(flip closes),peak|latch kept,15m DM;cycle skip ONLY if all Binance US
  - `binanceus_*.go`:1 reader/price batch,no split,pinned per cycle|command;unpriced=omitted+logged;429|418=no send til `Retry-After`;status+summary stop at half budget,candles leave 2 batches;candles(`venue_candles.go`):1 read/key/cycle,late=dropped
  - IBKR options+RH `go`:1 clock+read plan/cycle;wait ONLY in loop tail,off `mu`;no settle pre-ready
  - Orders:1 send/action;risk send needs saved `hl_send_intents` row,stop/TP/cancel/close(+own reads)=must-send:failed save|budget|record NEVER blocks,weight=debt,429 holds;preflight+weight pre-cancel
  - Key ready ONLY after verified full history(lookback|venue edge)+REST deadline refresh,except `feedClosedFrameReuse`(closed-bar-only readers,host pause refuses,`forming_bar_omitted`);WS seal/repair incremental-only
  - Funding range=`funding_skew` readers ONLY(union by coin+key,retained config kept);seal v10 proof,consumer+check hold on no proof,earlier frame,stale read,boundary past `records_through_ms`;coverage id equal at prepare+freeze+publish
  - Funding checkpoint:validated pages ONLY,boundary recheck,not sealed;complete records survive scalar/transient failure;conflict|missing anchor invalidates
  - REST order:candles(fixed admission)>mids>due funding+accounting>cold pages(leftover ONLY;deferral!=refusal);workers joined pre-freeze
  - Weight recovery DM ONLY if each refused needed input passed OWN check;removed=retired
  - Correction:outside `feedMu`,closed bars only,no `LastRecvAt`/seals/readiness
  - Shared record:EVERY HL send(Go,child fd,tool)charged pre-send;class=parent argv(tool:`hlToolClass`)ONLY;lost channel:close finishes,entry stops pre-order;no record=base,no file;new must-send read:reason+demand
  - Weight file:no `flock` wait under mutex;no lock unlink;stopped owner holds `weight_reserve`(cap=ceiling-max of ANY owner),lowered ONLY by same key(register|full reload|`feed-weight-release`)
- `shared_scripts/`:check scripts take `--regime-payload-json`,probed if used.Lot gate(floor,not full close):live partial=deciding engine,no lot=no gate;HL perps paper(+opens/adds)=Go,sub-min/no lot=HOLD+no write+quiet cycle,never waits on `meta`

## Merge paper

Source .claude/rules/merge-paper.md. Scope: scripts/*paper*, scheduler/*inspect*.go, scheduler/merge_paper_instance_test.go, scheduler/config.go, scheduler/notifier.go, scheduler/discord.go


- `merge-paper-instance.sh`:binaries on config COPIES;`inspect`/`storage-inspect`=`LoadConfigReadOnly`;both locks preflight>apply except `--diff`(config-only);`--align-to-live` writes only `.aligned`;compose lists ALL root-key conflicts,refuses;alias always via `paper_alias.py`;`--once`/`--probe-only` never proof;zero paper override inherits
- `channels`/`trade_alert_channels` `-paper` keys skip if merged bare key routes there(=`resolveChannel`);`dm_channels` `-paper`/`-paper:<id>` NEVER skip;proof refuses paper DM route send path disagrees with

## Robinhood

Source .claude/rules/robinhood.md. Scope: scheduler/*robinhood*, platforms/robinhood/**, shared_scripts/*robinhood*, shared_scripts/testdata/robinhood_*/**, scheduler/agent_info.go, scripts/*robinhood*, scripts/update_helpers.sh, scripts/*migrate*, systemd/**


- Session:Go ONLY,0700 dir beside config(`GO_TRADER_ROBINHOOD_SESSION_DIR`),never `$HOME`;auto login never answers verify(`.verification` latch)
- Python:no password/TOTP
- `robinhood_marks.go`:session quote,else proven Yahoo quote;never logs in
- `robinhood_yahoo*.go`:1 read/series/cycle;rows=`yfinance`;429=pause
- Options:new leg basis=config,quote|model,leg keeps it,lost=hold,no login;`*_option_calendar.json` generated,outside=refuse

## UI

Source .claude/rules/ui.md. Scope: scheduler/ui_*.go, scheduler/server.go, scheduler/static/**, scheduler/executor.go, scheduler/trade_feedback*.go, scheduler/trade_review*.go, scheduler/candle_archive_cmd.go, scheduler/tuning_*.go, scheduler/di_*_report.go


- `/tuning` never writes config;`ui_tuning.go`=`spawnPythonProcessWithEnv`,NEVER `runPython*`;`POST /api/tuning/apply`=sole promotion
- Exit/gate apply(`tuning_activation*.go`):typed v4 payload ONLY;daemon boundary commits ONLY paused+flat(roster+disk+owning store,live=strict venue read);record pre marked rename,ack pre marker clear;start/reload never activate unacked candidate;marker alone restores incumbent;held=paused,writes+unpause refused
- `uiPartitionParam`=sole `?partition=` resolver:unparseable=400,unowned=404;diagnostics filter `SourceRole` pre paging+total;cash flow `live_owned`;selected correlation/risk NEVER untagged legacy
- Candles(`ui_candle_*`):published feed copies|ro archive|display-only trades;read/miss NEVER venue/Python/`mu`/requires feed;review:archive ONLY,recheck gen under `configWriteMu`
- Attribution(`ui_attribution.go`):ro,`uiPartitionParam`+drain+auth,1 tx/owning file:`ReadAttributionPartition`(partition ids ONLY);NEVER `mu`;file err=fail whole;nulls have reasons,`unsplit` balances;net=`diagnosticsNetFor`(ledger|labelled fallback)
- Edge(`ui_edge_check.go`):ro,no pause,`uiPartitionParam`+drain+auth,1 bounded tx/owning file:`ReadEdgePartition`(own ro handle ONLY;deadline/row budget=503),ALL reads pre compute,fail whole;funding binds ONLY by producer evidence;test unresolved individually;verdict order+BY family/partition
- Improvement(`ui_improvement_*`):suggest-only,1 paid call/req,append-only events:`StateStore`;apply ONLY `POST /api/tuning/apply`
- Drift(`ui_drift*.go`):ro;`spawnPythonProcessAllowlisted`(no creds/orders);`drift_runs/`;shared weight+429 lockout

## Workflows

Source .claude/rules/workflows.md. Scope: .github/**


- `claude.yml`:mode routing fail-closed(untrusted/fork=review);no-execution in agent;commit/push implement-only;prompt never holds `"`,`` ` ``,`$`.rk-skills workflow skills=CI-only,no settings pin
- Root CLAUDE.md `## Agent guide contract`:default-branch read,workflows never edit.`guide_contract_permit` on `implement` ONLY,=exact Regenerate+Verify commands,plain,comma-joined;neither command EVER in any `extra_allowed_tools`.A command change updates block+permit+`Command files` in 1 PR

End of generated guide: 9 area rule files.
