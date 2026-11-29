# exit_style_timeframe_2174

Study for issue 2174: which exit and regime settings work for each entry style (mean reversion, trend, other) and
chart timeframe (5m, 15m, 30m, 1h, 4h) on the deployed Hyperliquid perps paper shape. The verdicts and every number
are in `REPORT.md`. Everything here is suggest-only: no command sends an order, and no command writes an operational
live or paper config, a registry default, a system close default or `edge_status`.

## Files

| file | role |
|---|---|
| `protocol.json`, `protocol_lock.json` | Frozen protocol and its lock (protocol, style list, eligibility, coverage, arm validation, input, manifest, arm and driver hashes), committed before any window was scored. |
| `styles.json` | Style of every registered open strategy, with the reason, and the declared exit families of each other-style strategy. |
| `eligibility.json` | Hyperliquid perps support, entry inputs and the signal probe per strategy. |
| `study_manifest.json`, `data/`, `manifest_*.json` | Frozen inputs (byte copies of the `mean_reversion_exit_2018` proxy files and a one-time Binance US 5m, 15m and 4h acquisition) and their offline manifests. |
| `coverage_report.json` | Warm-up, candle gaps, flat zero-volume bars and funding coverage per coin, timeframe and window. |
| `arms/*.json` | Arm configs built by `build-arms`. |
| `arm_validation.json` | Python resolver and `go-trader inspect` checks of every arm. |
| `runs.json.gz` | One row per scored run: positions, close records, returns, exit mix, packed per-position returns and bars held, trade digest. |
| `results.json`, `verdict.json`, `suggested_config_diff.json` | Aggregated tables, the selection, the trial and timeframe results, and the suggest-only config diff. |
| `amendments.json` | Changes made after scoring: amendment A1 (the per-timeframe coverage test) and descriptive addition D1 (the coin-clustered interval), each with its reason and effect. |
| `rerun_check.json` | Sampled units rescored from an empty work directory and compared with the scored checkpoints. |
| `run_study.py`, `study_aggregate.py`, `study_render.py` | Driver, aggregation and report renderer. |

## Reproduction

`copy-inputs` and `acquire` ran once; every scoring command reads the frozen files, blocks the network and writes
checkpoints and label caches only under `--work-dir`. The command list is in `REPORT.md` section 11. Run the scoring
stages with `OMP_NUM_THREADS=1 OPENBLAS_NUM_THREADS=1 VECLIB_MAXIMUM_THREADS=1`.
