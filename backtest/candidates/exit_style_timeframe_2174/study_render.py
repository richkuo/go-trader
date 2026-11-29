import os

import run_study as rs

STYLES = ("mean_reversion", "trend", "other")
STYLE_NAME = {"mean_reversion": "mean reversion", "trend": "trend", "other": "other", "all": "all styles"}


def f(x, n=2, signed=False):
    if x is None:
        return "n/a"
    s = f"{x:+.{n}f}" if signed else f"{x:.{n}f}"
    return s


def pct(x, n=1):
    return "n/a" if x is None else f"{x * 100:.{n}f}%"


def pv(x):
    if x is None:
        return "n/a"
    return "<0.0001" if x < 0.0001 else f"{x:.4f}"


def ci(b, n=3):
    if not b or b.get("lo") is None:
        return "n/a"
    return f"[{b['lo']:+.{n}f}, {b['hi']:+.{n}f}]"


def cci(c, n=3):
    if not c:
        return "n/a"
    if not c.get("formed"):
        coins = "coin" if c["clusters"] == 1 else "coins"
        return f"not formed ({c['clusters']} {coins})"
    return f"[{c['lo']:+.{n}f}, {c['hi']:+.{n}f}] ({c['clusters']} coins)"


def exits_mix(classes: dict, positions: int, top: int = 3) -> str:
    if not positions:
        return "n/a"
    items = sorted(classes.items(), key=lambda kv: (-kv[1], kv[0]))[:top]
    return ", ".join(f"{k} {v / positions:.0%}" for k, v in items)


AUDIT = """### Booking paths

Every citation below was read at the implementation base `8d59c048`.

| close | where it is booked | reason written | evidence |
|---|---|---|---|
| terminal close from the check script (signal executor) | `executePerpsSignalWithLeverageInner` inside `mutatePaperPerpsBook` | `signal` | `scheduler/portfolio.go:1077` (short) and `scheduler/portfolio.go:1266` (long): `recordClosedPosition(s, pos, execPrice, pnl, "signal", now)` |
| partial close from the check script (a tier with close_fraction below 1) | same executor | none: a trade row only, with details `Partial-close long ...` | `scheduler/portfolio.go:976` (`partialClose := closeFraction > 0 && closeFraction < 1`), `scheduler/portfolio.go:1230-1233` |
| armed paper stop breach before the signal is applied | `applyPaperStopLossBreach` | `trailing_stop_loss_paper`, `stop_loss_atr_paper` or `stop_loss_pct_paper` | `scheduler/hl_perps_step.go:193-201`, constants at `scheduler/hyperliquid_trailing_stop.go:439-443`, selection at `scheduler/hyperliquid_trailing_stop.go:445-453` |
| trailing stop on a manage cycle, and the ratchet trail after a same-cycle tighten | `recordPerpsStopLossClose` | `trailing_stop_loss_paper` | `scheduler/hl_perps_step.go:314`, `scheduler/trailing_tp_ratchet_sl.go:88` |

The `trades` table has no reason column. The reason lives in `closed_positions.close_reason`
(`scheduler/db.go:121-135`, set through `ClosedPosition.CloseReason` at `scheduler/portfolio.go:93`) and in
`trade_diagnostics.close_reason` (`scheduler/trade_diagnostics.go:84`), and only for the terminal leg.

### What `signal` establishes

- `signal` says only that the signal executor booked the terminal close. It does not say which close evaluator
  asked for it. Each evaluator returns its own reason (for example `trailing_tp_ratchet_regime:<label>:<multiple>`,
  `shared_strategies/close/trailing_tp_ratchet.py:230-235`), but `CloseEvaluation` keeps only the strategy name,
  the fraction, the tier price and the resting fill (`shared_tools/strategy_composition.py:27-31`, built at
  `shared_tools/strategy_composition.py:751-756`), and Go stores none of them.
- `signal` can be a loss. The booked PnL is `closeQty * (execPrice - pos.AvgCost)` minus the fee, with adverse
  slippage on a paper fill and no clamp (`scheduler/portfolio.go:1211-1223`). With no explicit close strategy the
  open strategy itself is the close (`shared_tools/strategy_composition.py:213-216`), and an opposite signal is a full
  close (`shared_tools/strategy_composition.py:142-148`), at any price.
- In the deployed shape (`trailing_tp_ratchet_regime` with `use_defaults`) only the ranging groups have a
  `close_fraction` above 0, and only `ranging_quiet` and `ranging_volatile` end with a tier at 1.0
  (`shared_strategies/close/trailing_tp_ratchet.py:20-47`). A ratchet tier fires only when the ATR profit reaches its
  multiple. So in that shape a `signal` row is the last ratchet tier of a quiet or volatile ranging position, which is
  in profit before fees. That explains an all-winning `signal` subset without any data. The trail hit itself goes
  through the separate stop path and is booked as `trailing_stop_loss_paper`.
- The `signal` row carries the final leg's PnL and the quantity left at that leg. Earlier partial legs need a join on
  `(strategy_id, position_id)`; the position id is created at open (`scheduler/portfolio.go:489-495`) and reused by
  every close leg.
"""


def observation_rows(res: dict) -> list:
    obs = res["observations"]
    rows = []
    for tf in ("5m", "15m", "30m", "1h", "4h"):
        for style in STYLES:
            o = obs.get(f"{style}|{tf}")
            if not o:
                continue
            rows.append(f"| {tf} | {STYLE_NAME[style]} | {o['positions']} | {f(o['median_bars_held'], 1)} | "
                        f"{f(o['mean_net_pct_per_position'], 3, True)} | {pct(o['trailing_stop_share'])} | "
                        f"{pct(o['trailing_stop_loss_share'])} | {pct(o['ratchet_tier_share'])} | "
                        f"{pct(o['ratchet_tier_win_share'])} |")
    return rows


def render_cmd() -> None:
    proto = rs.protocol()
    st = rs.load_json(rs.STYLES_PATH)["strategies"]
    elig = rs.load_json(rs.ELIGIBILITY_PATH)
    cov = rs.load_json(rs.COVERAGE_PATH)
    val = rs.load_json(rs.ARM_VALIDATION_PATH)
    res = rs.load_json(rs.RESULTS_PATH)
    ver = rs.load_json(rs.VERDICT_PATH)
    sug = rs.load_json(rs.SUGGEST_PATH)
    rerun = rs.load_json(rs.RERUN_PATH) if os.path.exists(rs.RERUN_PATH) else None
    L = []
    w = L.append
    w("# exit_style_timeframe_2174: exit and regime settings by entry style and timeframe")
    w("")
    w("Issue 2174. Suggest-only: no command here sends an order or writes a live or paper configuration, a registry "
      "default, a system close default or `edge_status`. Generated by `run_study.py render` from the committed JSON "
      "artifacts.")
    w("")
    w("## 1. Result per timeframe")
    w("")
    w("Judge window only. One run is one eligible strategy on one coin from a flat 1000 USD book. The decision exit "
      "of a style is its supported arm, else the deployed control. The interval is the 95% bootstrap interval of the "
      "mean run return in percent, with one sample per run; it decides the result. Runs on one coin share one price "
      "path, so the coin-clustered interval (descriptive, amendment D1 in `amendments.json`) resamples whole coins "
      "instead of single runs; with one coin it cannot be formed. A timeframe that fails the coverage test of amendment A1 (fewer "
      "than 2 included judge coins, or no included train window) is insufficient-evidence.")
    w("")
    w("| timeframe | coins scored | result (all styles) | runs | positions | mean run return % [95% CI] | coin-clustered 95% CI | net PnL USD | mean reversion | trend | other |")
    w("|---|---|---|---|---|---|---|---|---|---|---|")
    for tf in proto["timeframes"]:
        v = ver["timeframes"][tf]
        a = v["all"]
        c = a["mean_run_return_ci"]
        per = []
        for style in STYLES:
            s = v["by_style"][style]
            per.append(f"{s['verdict']} ({s['runs']} runs, {f(s['mean_run_return_ci'].get('point'), 2, True)}%, "
                       f"exit {s['decision_exit']})")
        w(f"| {tf} | {', '.join(a['included_coins']) or 'none'} | **{a['verdict']}** | {a['runs']} | {a['positions']} | "
          f"{f(c.get('point'), 2, True)} {ci(c, 2)} | {cci(a['mean_run_return_coin_clustered'], 2)} | "
          f"{f(a['net_pnl_usd'], 0, True)} | {' | '.join(per)} |")
    w("")
    for tf in proto["timeframes"]:
        a = ver["timeframes"][tf]["all"]
        gaps = "; ".join(f"{e['coin']}: {e['reason']}" for e in a["excluded_coins"])
        w(f"- {tf}: {a['why']}." + (f" Coverage gaps: {gaps}." if gaps else ""))
    w("")
    w("### Strategies with a positive judge mean")
    w("")
    w("Descriptive only: no interval, no floor and no correction for the number of strategies, so these rows are "
      "candidates for a paper trial and not findings. Mean run return in percent under the decision exit, with the "
      "number of coins that end positive.")
    w("")
    w("| timeframe | strategy | style | decision exit | coins positive / scored | positions | mean run return % | mean under control % |")
    w("|---|---|---|---|---|---|---|---|")
    for tf in proto["timeframes"]:
        rows = [(n, r) for n, r in ver["strategies"][tf].items() if r["mean_return_pct"] > 0]
        rows.sort(key=lambda nr: (-nr[1]["mean_return_pct"], nr[0]))
        if not rows:
            w(f"| {tf} | none | | | | | | |")
        for n, r in rows:
            w(f"| {tf} | `{n}` | {STYLE_NAME[r['style']]} | {r['decision_exit']} | {r['positive_coins']} / "
              f"{len(r['coins'])} | {r['positions']} | {f(r['mean_return_pct'], 2, True)} | "
              f"{f(r['mean_control_return_pct'], 2, True)} |")
    w("")
    w("## 2. Exit arms: train selection and judge test")
    w("")
    w("Train picks one arm per style and timeframe (highest mean paired run delta against control, control when none "
      "is above 0). Judge tests only that arm. Delta is arm minus control, in percent of 1000 USD per run. Holm runs "
      f"over {ver['trials']['holm_family_size']} judged comparisons at alpha {proto['statistics']['holm_alpha']}.")
    w("")
    w("The coin-clustered interval and the count of coins with a positive mean delta are descriptive (amendment D1); "
      "the run-level interval, the signed-rank test and Holm decide the result.")
    w("")
    w("| style | timeframe | train pick | judge runs | mean delta % | 95% CI | coin-clustered 95% CI | coins positive | signed-rank p | Holm | result |")
    w("|---|---|---|---|---|---|---|---|---|---|---|")
    for key, t in sorted(ver["trials"]["rows"].items(), key=lambda kv: (STYLES.index(kv[0].split("|")[0]),
                                                                       proto["timeframes"].index(kv[0].split("|")[1]))):
        style, tf = key.split("|")
        if t["selected"] == "control":
            w(f"| {STYLE_NAME[style]} | {tf} | control | n/a | n/a | n/a | n/a | n/a | n/a | n/a | no change: {t['why']} |")
            continue
        s = t["summary"]
        h = t.get("holm") or {}
        w(f"| {STYLE_NAME[style]} | {tf} | {t['selected']} | {t['judge_runs']} | {f(s['mean'], 3, True)} | "
          f"{ci(s['bootstrap'])} | {cci(t['coin_clustered'])} | {t['coin_clustered']['positive_coins']} / "
          f"{t['coin_clustered']['clusters']} | {pv(s['signed_rank']['p_value'])} | "
          f"{'pass' if h.get('pass') else 'fail'} ({f(h.get('threshold'), 4)}) | "
          f"{'supported' if t['supported'] else 'no change: ' + t['why']} |")
    w("")
    w("## 3. Paper close attribution audit")
    w("")
    w(AUDIT)
    w("### Reported paper observations")
    w("")
    w("The repository holds no sanitized paper trade export: `deployed_breakout_sanitized.json` and "
      "`deployed_tema_cross_sanitized.json` are configurations only, and no database, CSV or JSONL of paper fills is "
      "tracked. Every observation in the issue is therefore **unverified** here. The table gives the backtest analogue "
      "under the deployed control exit on the judge window. It is a simulation of the same configuration on proxy "
      "candles and does not verify the paper fleet. `go-trader export ledger` (`scheduler/ledger_export.go`) can "
      "produce the sample that a later check needs; it joins `trade_diagnostics.close_reason` to the terminal leg only.")
    w("")
    w("| observation in the issue | status | backtest analogue |")
    w("|---|---|---|")
    w("| similar median holds across timeframes | unverified | median bars held per style and timeframe below |")
    w("| frequent and losing trailing-stop exits | unverified | share of positions that end on the trail (`sl`) and the loss share of those |")
    w("| lower average returns on 5m and 15m than on 30m and 1h | unverified | mean net return per position below and the result table in section 1 |")
    w("| better 1h returns for trend entries than for mean reversion | unverified | the 1h rows below and in section 6 |")
    w("| all-winning `signal` closes | unverified; consistent with the code (section 3) | ratchet-tier exits and their win share below |")
    w("")
    w("| timeframe | style | positions | median bars held | mean net % per position | ends on trail | of those, losses | ends on a ratchet tier | of those, wins |")
    w("|---|---|---|---|---|---|---|---|---|")
    L.extend(observation_rows(res))
    w("")
    w("## 4. Population and eligibility")
    w("")
    rows = elig["strategies"]
    w(f"The style list (`styles.json`) covers all {elig['registered']} registered open strategies; "
      f"{elig['eligible']} are eligible. The probe frame is {elig['probe']['dataset']} from "
      f"{elig['probe']['start']} to {elig['probe']['end']} (signal counts only).")
    w("")
    w("| style | registered | eligible |")
    w("|---|---|---|")
    for style in STYLES:
        reg_n = sum(1 for r in rows.values() if r["style"] == style)
        el_n = sum(1 for r in rows.values() if r["style"] == style and r["eligible"])
        w(f"| {STYLE_NAME[style]} | {reg_n} | {el_n} |")
    w("")
    w("Excluded strategies:")
    w("")
    w("| strategy | style | reason |")
    w("|---|---|---|")
    for name, r in sorted(rows.items()):
        if not r["eligible"]:
            w(f"| `{name}` | {STYLE_NAME[r['style']]} | {r['exclusion']} |")
    w("")
    others = sorted((n, r["exit_families"]) for n, r in rows.items() if r["eligible"] and r["style"] == "other")
    w("Eligible other-style strategies and their declared exit families (fixed before scoring): "
      + "; ".join(f"`{n}`: {', '.join(fam)}" for n, fam in others) + ".")
    w("")
    w("Eligible strategies by style: " + "; ".join(
        f"{STYLE_NAME[s]}: " + ", ".join(f"`{n}`" for n, r in sorted(rows.items()) if r["eligible"] and r["style"] == s)
        for s in STYLES) + ".")
    w("")
    w("### Eligibility matrix")
    w("")
    w("Each cell is one coin, timeframe and window. An excluded cell never enters a statistic.")
    w("")
    w("| timeframe | window | " + " | ".join(proto["coins"]) + " |")
    w("|---|---|" + "---|" * len(proto["coins"]))
    for tf in proto["timeframes"]:
        for wn in ("train", "judge"):
            cells = []
            for coin in proto["coins"]:
                r = next(x for x in cov["rows"] if x["coin"] == coin and x["interval"] == tf and x["window"] == wn)
                cells.append("included" if r["status"] == "included" else f"excluded: {r['reason']}")
            s, e = rs.window_bounds(proto, tf, wn)
            w(f"| {tf} | {wn} ({s} to {e}) | " + " | ".join(cells) + " |")
    w("")
    excl = res["exclusions"]
    if excl:
        w(f"Scored units excluded after scoring ({len(excl)}): engine errors, unpriced funding held, or equity not "
          "reconciled. Each is listed in `results.json` under `exclusions`.")
        by = {}
        for e in excl:
            by.setdefault((e["phase"], e["reason"][:120]), []).append(f"{e['strategy']} {e['coin']} {e['interval']} {e['window']}")
        w("")
        w("| phase | reason | units |")
        w("|---|---|---|")
        for (ph, why), us in sorted(by.items()):
            w(f"| {ph} | {why} | {len(us)}: {', '.join(us[:6])}{' ...' if len(us) > 6 else ''} |")
    else:
        w("No scored unit was excluded after scoring.")
    w("")
    w("## 5. Arms")
    w("")
    w("| arm | family | close | stop owner (resolved) | approximate | Python resolver | go-trader inspect |")
    w("|---|---|---|---|---|---|---|")
    for arm, spec in proto["arms"].items():
        a = val["arms"][arm]
        g = val["go_inspect"].get(arm, {})
        w(f"| `{arm}` | {spec['family']} | {spec['text']} | {', '.join(a['stop_owners'])} | "
          f"{'yes' if spec.get('approximate') else 'no'} | {'ok' if a['ok'] else 'FAIL'} | {'ok' if g.get('ok') else 'FAIL'} |")
    w("")
    w("Checks (`arm_validation.json`): " + "; ".join(f"{k} {'ok' if v else 'FAIL'}" for k, v in sorted(val["checks"].items()))
      + ". Every inversion and window arm also passes both validators.")
    w("")
    w("## 6. Full-run comparisons")
    w("")
    w("Complete arms on the manifest-backed backtester, base costs, Hyperliquid funding charged. Positions count "
      "opened positions; close records count every close leg, so partial legs are the difference. Delta is the mean "
      "paired run delta against control with its 95% run-level bootstrap interval. Runs on one coin share a "
      "price path. See `results.json` for the interval that resamples whole coins.")
    for wn in ("judge", "train"):
        w("")
        w(f"### {wn} window")
        w("")
        w("| timeframe | style | arm | runs | positions | close records | win rate | mean net % per position | net PnL USD | mean run return % | median bars held | exit mix | run delta % vs control [95% CI] |")
        w("|---|---|---|---|---|---|---|---|---|---|---|---|---|")
        for tf in proto["timeframes"]:
            for style in STYLES:
                cell = res["exits"].get(f"{style}|{tf}|{wn}")
                if not cell:
                    continue
                for arm, p in cell["arms"].items():
                    if not p["runs"]:
                        continue
                    d = cell["deltas"].get(arm)
                    dtxt = "n/a" if not d else (f"{f(d['run_return_delta_pct']['mean'], 3, True)} "
                                                f"{ci(d['run_return_delta_pct']['bootstrap'])}")
                    w(f"| {tf} | {STYLE_NAME[style]} | `{arm}` | {p['runs']} | {p['positions']} | {p['close_records']} | "
                      f"{pct(p['win_rate'])} | {f(p['mean_net_pct_per_position'], 3, True)} | "
                      f"{f(p['net_pnl_usd'], 0, True)} | {f(p['mean_run_return_pct'], 2, True)} | "
                      f"{f(p['median_bars_held'], 1)} | {exits_mix(p['exit_classes'], p['positions'])} | {dtxt} |")
    w("")
    w("## 7. Entry-locked comparisons")
    w("")
    w("The exit-policy A/B method: the base arm runs free, and each of its positions (at most "
      f"{rs.LOCK_CAP} per run at evenly spaced ranks) is replayed with one signal under the base exit (identity) and "
      "under each candidate that shares its stop block. The position delta is candidate minus identity; the interval "
      "comes from `exit_policy_ab.paired_delta_summary` over the per-run mean position deltas (one value per strategy "
      "and coin), because positions of one run are not independent. The coin-clustered interval resamples whole "
      "coins because runs on one coin share a price path. The signed-rank p-value is position-level. Judge "
      "window, primary timeframes. `mr_zscore` and `mr_time` are approximate research arms (`comparison_mode` "
      "approximate) and are never suggested.")
    w("")
    w("| family | strategy style | timeframe | candidate | runs | pairs | base mean net % | candidate mean net % | position delta % | run-clustered delta % [95% CI] | coin-clustered 95% CI | positive coins | position signed-rank p | base win rate | candidate win rate | base median bars | candidate median bars | candidate exits |")
    w("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
    for key, t in sorted(res["locked"]["tables"].items()):
        fam, style, tf, arm = key.split("|")
        d = t["run_clustered_delta_net_pct"]
        cc = t["run_delta_coin_clustered"]
        w(f"| {fam} | {STYLE_NAME[style]} | {tf} | `{arm}` | {t['runs']} | {t['pairs']} | {f(t['base_mean_net_pct'], 3, True)} | "
          f"{f(t['candidate_mean_net_pct'], 3, True)} | {f(t['position_mean_delta_net_pct'], 3, True)} | "
          f"{f(d['mean'], 3, True)} {ci(d['bootstrap'])} | {cci(cc)} | "
          f"{cc['positive_coins']} / {cc['clusters']} | "
          f"{pv(t['position_signed_rank']['p_value'])} | {pct(t['base_win_rate'])} | {pct(t['candidate_win_rate'])} | "
          f"{f(t['base_median_bars'], 1)} | {f(t['candidate_median_bars'], 1)} | "
          f"{exits_mix(t['exit_classes_candidate'], t['pairs'])} |")
    w("")
    w("Replay fidelity (identity replay within 0.01 percentage points of the free-run position): " + "; ".join(
        f"{k}: {v['within_0_01pct']}/{v['rows']}" for k, v in sorted(res["locked"]["replay_fidelity"].items())) + ".")
    w("")
    w("## 8. Directional inversion")
    w("")
    inv = proto["inversion"]
    w("Matched policy arms on the backtester directional-policy path, judge window, control exit, base direction long, "
      "certification forced on in research mode (paper and live run this uncertified policy off). Mapping: "
      + ", ".join(f"{k} {v}" for k, v in sorted(inv["mapping"].items()))
      + ". `policy_plain` inverts nothing; `policy_invert` inverts the open signal in "
      + " and ".join(inv["arms"]["policy_invert"]["invert_labels"])
      + ". The Go loader refuses `closed_bar_decisions` beside `regime_directional_policy` (the policy resolves "
        "before the check runs, so it would read the current regime), so "
      + ", ".join(f"`{n}`" for n in proto["closed_bar_required"]["strategies"]) + " are left out.")
    w("")
    w("| style | timeframe | runs | plain positions (long/short) | invert positions (long/short) | plain mean run % | invert mean run % | delta % [run-level 95% CI] | coin-clustered 95% CI | positive coins | signed-rank p | down-label shorts from a raw long signal (invert) | down-label shorts from a raw short signal (plain) | down-label longs (either) |")
    w("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
    for style in list(STYLES) + ["all"]:
        for tf in inv["timeframes"]:
            t = res["inversion"].get(f"{style}|{tf}")
            if not t or not t["runs"]:
                continue
            d = t["run_return_delta_pct"]
            cc = t["run_return_delta_coin_clustered"]
            pc = t["policy_checks"]
            w(f"| {STYLE_NAME[style]} | {tf} | {t['runs']} | {t['plain']['positions']} ({t['plain']['long_positions']}/"
              f"{t['plain']['short_positions']}) | {t['invert']['positions']} ({t['invert']['long_positions']}/"
              f"{t['invert']['short_positions']}) | {f(t['plain']['mean_run_return_pct'], 2, True)} | "
              f"{f(t['invert']['mean_run_return_pct'], 2, True)} | {f(d['mean'], 3, True)} {ci(d['bootstrap'])} | "
              f"{cci(cc)} | {cc['positive_coins']} / {cc['clusters']} | "
              f"{pv(d['signed_rank']['p_value'])} | {pc['invert_arm_down_shorts_from_raw_long_signal']} | "
              f"{pc['plain_arm_down_shorts_from_raw_short_signal']} | {pc['long_entries_in_down_labels_either_arm']} |")
    w("")
    al = {tf: res["inversion"].get(f"all|{tf}") for tf in inv["timeframes"]}
    w("Signal sign and executed side for all styles (label group at the signal bar | raw open signal | executed side: "
      "positions, mean net % per position):")
    w("")
    for tf, t in al.items():
        if not t:
            continue
        for arm in ("policy_plain", "policy_invert"):
            m = t["side_matrix"][arm]
            w(f"- {tf} `{arm}`: " + "; ".join(f"{k} {v['positions']} ({f(v['mean_net_pct'], 3, True)})"
                                            for k, v in m.items()))
    w("")
    w("## 9. Regime windows")
    w("")
    rw = proto["regime_windows"]
    w(f"Control: `composite_medium`, {proto['regime']['control_window']['period']} bars at every timeframe. "
      f"Time-scaled: `composite_time`, the same {rw['elapsed']} at each timeframe ("
      + ", ".join(f"{tf} {p} bars" for tf, p in rw["scaled_period"].items())
      + "). Both arms carry both windows, so the label fetch depth, warm-up and scored dates are equal, and only the "
        "three named selectors move. `regime.timeframe` stays unset. Judge window, control exit, direction long.")
    w("")
    w("Decisions each selector controls in these arms: `regime_atr_window` picks the label that selects the ratchet "
      "tier group and the regime trail multiplier at entry (the trail is 2.5 ATR for every label, so only the tier "
      "group changes). `regime_gate_window` gates entries only through `allowed_regimes`, which no arm sets. "
      "`regime_directional_window` feeds only a directional policy, which these arms run off. So the comparison "
      "measures the effect of the label on the exit ladder.")
    w("")
    w("| style | timeframe | runs | 350-bar mean run % | time-scaled mean run % | delta % [run-level 95% CI] | coin-clustered 95% CI | positive coins | signed-rank p | identical runs | 350-bar median bars | time-scaled median bars |")
    w("|---|---|---|---|---|---|---|---|---|---|---|---|")
    for style in list(STYLES) + ["all"]:
        for tf in rw["timeframes"]:
            t = res["windows"]["tables"].get(f"{style}|{tf}")
            if not t or not t["runs"]:
                continue
            d = t["run_return_delta_pct"]
            cc = t["run_return_delta_coin_clustered"]
            w(f"| {STYLE_NAME[style]} | {tf} | {t['runs']} | {f(t['window_bars']['mean_run_return_pct'], 2, True)} | "
              f"{f(t['window_time']['mean_run_return_pct'], 2, True)} | {f(d['mean'], 3, True)} {ci(d['bootstrap'])} | "
              f"{cci(cc)} | {cc['positive_coins']} / {cc['clusters']} | "
              f"{pv(d['signed_rank']['p_value'])} | {t['identical_runs']} | {f(t['window_bars']['median_bars_held'], 1)} | "
              f"{f(t['window_time']['median_bars_held'], 1)} |")
    w("")
    w("Label disagreement between the two windows on the scored bars (one strategy frame per coin and timeframe):")
    w("")
    for k, v in sorted(res["windows"]["label_diff"].items()):
        w(f"- {k}: {v['differ']} of {v['both_labelled']} labelled bars differ ({pct(v['differ'] / v['both_labelled'] if v['both_labelled'] else None)}).")
    w("")
    w("Label fetch depth check: the 350-bar window arm against the exit-study control on the same runs. At 1h and "
      "4h both read 711 rows; at 5m and 15m the extra window raises the depth to 4211 and 1411 rows against 711, so a "
      "match there shows the depth does not move the composite_medium labels: " + "; ".join(
          f"{tf}: {v['identical_trades']}/{v['runs']} identical trade lists, mean absolute run return difference "
          f"{f(v['mean_abs_return_diff_pct'], 4)}%" for tf, v in sorted(res["windows"]["limit_check"].items())) + ".")
    w("")
    w("### The global `regime.timeframe` override")
    w("")
    w("- Regime label: the override replaces the strategy's chart timeframe for the regime bundle "
      "(`scheduler/regime_store.go:346-356`, used for the perps bundle request at `scheduler/regime_store.go:394`). "
      "With closed-bar decisions the check script receives it as `--decision-regime-timeframe` "
      "(`scheduler/closed_bar_decisions.go:260-268`) and labels a separate frame of that timeframe "
      "(`shared_scripts/check_hyperliquid.py:715-727`). Every named window (gate, directional, ATR) then counts its "
      "period in bars of the override timeframe.")
    w("- Price ATR: the ATR that sizes stops and tiers is computed on the strategy's own trade candles "
      "(`shared_scripts/check_hyperliquid.py:441`, `latest_atr(df, ...)`), so the override leaves it unchanged.")
    w("- This study never sets the override. The research harnesses refuse a mismatched override "
      "(`backtest/tune_live.py:278`, `backtest/exit_policy_ab.py:617`), so its trading effect stays unmeasured here.")
    w("")
    w("## 10. Suggested configuration diff")
    w("")
    if sug["changes"]:
        w("`suggested_config_diff.json` lists the supported changes. Apply one only to paper strategies of the named "
          "style and timeframe, as a paper trial:")
        w("")
        for c in sug["changes"]:
            e = c["evidence"]
            tv = ver["timeframes"][c["timeframe"]]["by_style"][c["style"]]
            cc = ver["trials"]["rows"][f"{c['style']}|{c['timeframe']}"]["coin_clustered"]
            spans = cc.get("formed") and cc["lo"] <= 0 <= cc["hi"]
            w(f"- {STYLE_NAME[c['style']]} at {c['timeframe']}: arm `{c['arm']}` (judge runs {e['judge_runs']}, mean "
              f"run delta {f(e['mean_run_delta_pct'], 3, True)}%, 95% CI {ci(e['bootstrap'])}; coin-clustered "
              f"{cci(cc)}, mean delta positive on {cc['positive_coins']} of {cc['clusters']} coins"
              + ("; the coin-clustered interval includes 0, so the support rests on the run-level statistic" if spans
                 else "") + "). Under it the style still "
              f"has a mean run return of {f(tv['mean_run_return_ci'].get('point'), 2, True)}% and the result "
              f"{tv['verdict']}, so the change is relative to the deployed exit and applies only where an operator "
              "keeps such a strategy running.")
    else:
        w(f"No change. {sug['no_change_reason'].capitalize()}. `suggested_config_diff.json` records this.")
    w("")
    w("## 11. Reproduction and limits")
    w("")
    w("```")
    w("S=backtest/candidates/exit_style_timeframe_2174/run_study.py")
    w("uv run --no-sync python $S verify-inputs")
    w("uv run --no-sync python $S build-manifests --check")
    w("uv run --no-sync python $S build-arms --check")
    w("go -C scheduler build -o <scratch>/go-trader . && uv run --no-sync python $S validate-arms --go-binary <scratch>/go-trader")
    w("uv run --no-sync python $S verify-lock")
    w("for p in exits locked inversion windows; do uv run --no-sync python $S score --phase $p --work-dir <dir> --workers <n>; done")
    w("uv run --no-sync python $S aggregate --work-dir <dir>")
    w("uv run --no-sync python $S render")
    w("uv run --no-sync python $S rerun-check --work-dir <dir> --workers <n>")
    w("```")
    w("")
    if rerun:
        w(f"Rerun check: {rerun['identical']} of {rerun['units']} sampled units rescored from an empty work "
          "directory give identical checkpoints (`rerun_check.json`).")
        w("")
    w("- Proxy candles: Binance US spot USDT bars stand in for Hyperliquid perps prices; funding is the frozen "
      "Hyperliquid series. Thin Binance US books leave many flat zero-volume 5m and 15m bars, so most 5m cells and the "
      "BNB and HYPE 15m cells fail the pre-registered 5% rule, and HYPE has too little history for the 30m, 1h and 4h "
      "warm-up. 5m has no train cell, so its selection is control by rule.")
    am = ver["amendments"]
    for a in am["amendments"]:
        w(f"- Amendment {a['id']}, made after scoring ({a['source']}): {a['reason']} {a['text']} {a['effect']}")
    for d in am["descriptive_additions"]:
        w(f"- Descriptive addition {d['id']} ({d['source']}): {d['text']}")
    w("- Base costs only (Hyperliquid base-tier fees, the L2 snapshot half spread, 5 bps slippage).")
    w("- Direction long for every exit and window arm, as deployed; short-only entries are out of scope.")
    w("- Runs pool many no_edge research strategies; a timeframe result describes this population under one exit, "
      "not a single strategy.")
    w("")
    text = "\n".join(L).rstrip() + "\n"
    with open(rs.REPORT_PATH, "w") as fh:
        fh.write(text)
    print(f"wrote {rs.rel(rs.REPORT_PATH)}")
