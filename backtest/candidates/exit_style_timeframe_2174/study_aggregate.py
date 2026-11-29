import json
import os
import statistics
from random import Random

import run_study as rs

STYLES = ("mean_reversion", "trend", "other")
DOWN = ("trending_down_choppy", "trending_down_clean")
UP = ("trending_up_choppy", "trending_up_clean")
AMENDMENTS_PATH = os.path.join(rs.HERE, "amendments.json")


def ab():
    import exit_policy_ab
    return exit_policy_ab


def boot(proto: dict) -> dict:
    b = proto["statistics"]["bootstrap"]
    return {"n_resamples": b["resamples"], "ci": b["ci"], "seed": b["seed"]}


def amendments() -> dict:
    return rs.load_json(AMENDMENTS_PATH)


def coverage_test() -> dict:
    return next(a for a in amendments()["amendments"] if a["id"] == "A1")["coverage_test"]


def coin_cluster_ci(values: list, bootcfg: dict) -> dict:
    by = {}
    for coin, x in values:
        by.setdefault(coin, []).append(x)
    coins = sorted(by)
    k = len(coins)
    means = {c: statistics.fmean(by[c]) for c in coins}
    out = {"clusters": k, "coin_means": means, "positive_coins": sum(1 for m in means.values() if m > 0),
           "point": statistics.fmean(x for _c, x in values) if values else None,
           "lo": None, "hi": None, "n_resamples": 0, "formed": False}
    if k < 2:
        return out
    rng = Random(bootcfg["seed"])
    reps = []
    for _ in range(bootcfg["n_resamples"]):
        pooled = [x for _ in range(k) for x in by[coins[rng.randrange(k)]]]
        reps.append(statistics.fmean(pooled))
    reps.sort()
    alpha = (1.0 - bootcfg["ci"]) / 2.0
    out.update({"lo": ab()._percentile(reps, alpha * 100.0), "hi": ab()._percentile(reps, (1.0 - alpha) * 100.0),
                "n_resamples": bootcfg["n_resamples"], "formed": True})
    return out


def unpack_run(run: dict) -> tuple:
    nets = [x / 10_000.0 for x in rs.unpack_ints(run["pos_net_pct_e4"])]
    bars = rs.unpack_ints(run["pos_bars"])
    return nets, bars


def merge_counts(dicts) -> dict:
    out = {}
    for d in dicts:
        for k, v in d.items():
            out[k] = out.get(k, 0) + v
    return dict(sorted(out.items()))


def median(xs):
    return statistics.median(xs) if xs else None


def pool(runs: list) -> dict:
    nets, bars = [], []
    for r in runs:
        n, b = unpack_run(r)
        nets += n
        bars += b
    pos = sum(r["positions"] for r in runs)
    returns = [r["return_pct"] for r in runs]
    return {
        "runs": len(runs), "positions": pos, "close_records": sum(r["close_records"] for r in runs),
        "partial_legs": sum(r["partial_legs"] for r in runs),
        "long_positions": sum(r["long_positions"] for r in runs),
        "short_positions": sum(r["short_positions"] for r in runs),
        "win_rate": (sum(r["wins"] for r in runs) / len(nets)) if nets else None,
        "mean_net_pct_per_position": statistics.fmean(nets) if nets else None,
        "net_pnl_usd": sum(r["net_pnl_usd"] for r in runs),
        "fees_usd": sum(r["fees_usd"] for r in runs),
        "funding_usd": sum(r["funding_usd"] for r in runs),
        "mean_run_return_pct": statistics.fmean(returns) if returns else None,
        "median_bars_held": median(bars),
        "exit_classes": merge_counts(r["exit_classes"] for r in runs),
        "exit_class_losses": merge_counts(r["exit_class_losses"] for r in runs),
    }


def run_key(rec: dict) -> tuple:
    u = rec["unit"]
    return (u["strategy"], u["coin"], u["interval"], u["window"])


def collect_runs(units: dict, exclusions: list, phase: str) -> dict:
    out = {}
    for uid, rec in sorted(units.items()):
        u = rec["unit"]
        if rec.get("error"):
            exclusions.append({"phase": phase, "strategy": u["strategy"], "coin": u["coin"], "interval": u["interval"],
                               "window": u["window"], "reason": rec["error"]})
            continue
        bad = [a for a, r in rec["runs"].items() if r["funding_unpriced_held_hours"] > 0 or not r["reconciled"]]
        if bad:
            exclusions.append({"phase": phase, "strategy": u["strategy"], "coin": u["coin"], "interval": u["interval"],
                               "window": u["window"],
                               "reason": f"arms {bad}: unpriced funding hours held or equity not reconciled"})
            continue
        out[run_key(rec)] = {"style": u["style"], "runs": rec["runs"]}
    return out


def select_runs(runs: dict, style: str, tf: str, window: str, arm: str) -> list:
    return [(k, v["runs"][arm]) for k, v in sorted(runs.items())
            if v["style"] == style and k[2] == tf and k[3] == window and arm in v["runs"]]


def paired(runs: dict, style: str, tf: str, window: str, arm: str, base: str = "control") -> list:
    out = []
    for k, v in sorted(runs.items()):
        if style != "all" and v["style"] != style:
            continue
        if k[2] != tf or k[3] != window or arm not in v["runs"] or base not in v["runs"]:
            continue
        out.append((k, v["runs"][base], v["runs"][arm]))
    return out


def holm(pvals: dict, alpha: float) -> dict:
    order = sorted(pvals, key=lambda k: (pvals[k], k))
    m = len(order)
    out, stop = {}, False
    for i, k in enumerate(order):
        thr = alpha / (m - i)
        ok = (not stop) and pvals[k] <= thr
        if not ok:
            stop = True
        out[k] = {"p": pvals[k], "threshold": thr, "pass": ok}
    return out


def r6(x):
    return None if x is None else round(float(x), 6)


def clean(d):
    if isinstance(d, dict):
        return {k: clean(v) for k, v in d.items()}
    if isinstance(d, list):
        return [clean(v) for v in d]
    if isinstance(d, float):
        return round(d, 6)
    return d


def arms_for_style(proto: dict, elig: dict, style: str, key: str) -> list:
    arms = []
    for row in elig.values():
        if row["style"] != style:
            continue
        for fam in row["exit_families"]:
            for a in proto["families"][fam][key]:
                if a not in arms:
                    arms.append(a)
    return arms


def exits_tables(proto: dict, elig: dict, runs: dict) -> dict:
    b = boot(proto)
    out = {}
    for style in STYLES:
        arms = arms_for_style(proto, elig, style, "full_run")
        for tf in proto["timeframes"]:
            for w in ("train", "judge"):
                cell = {"arms": {}, "deltas": {}}
                for arm in arms:
                    rr = [r for _k, r in select_runs(runs, style, tf, w, arm)]
                    cell["arms"][arm] = pool(rr)
                    if arm != "control":
                        pr = paired(runs, style, tf, w, arm)
                        deltas = [c["return_pct"] - a["return_pct"] for _k, a, c in pr]
                        pos_ctrl = [x for _k, a, _c in pr for x in unpack_run(a)[0]]
                        pos_cand = [x for _k, _a, c in pr for x in unpack_run(c)[0]]
                        cell["deltas"][arm] = {
                            "runs": len(pr),
                            "run_return_delta_pct": ab().paired_delta_summary(deltas, **b),
                            "run_return_delta_coin_clustered": coin_cluster_ci(
                                [(k[1], c["return_pct"] - a["return_pct"]) for k, a, c in pr], b),
                            "per_position_mean_net_delta_pct": (statistics.fmean(pos_cand) - statistics.fmean(pos_ctrl)
                                                                if pos_ctrl and pos_cand else None),
                        }
                out[f"{style}|{tf}|{w}"] = cell
    return out


def selection(proto: dict, elig: dict, runs: dict) -> dict:
    out = {}
    for style in STYLES:
        arms = arms_for_style(proto, elig, style, "selectable")
        for tf in proto["timeframes"]:
            scores = {}
            for arm in arms:
                if arm == "control":
                    continue
                pr = paired(runs, style, tf, "train", arm)
                if pr:
                    scores[arm] = {"runs": len(pr),
                                   "mean_delta_pct": statistics.fmean(c["return_pct"] - a["return_pct"]
                                                                      for _k, a, c in pr)}
            best = None
            for arm, s in sorted(scores.items()):
                if s["mean_delta_pct"] > 0 and (best is None or s["mean_delta_pct"] > scores[best]["mean_delta_pct"]):
                    best = arm
            out[f"{style}|{tf}"] = {"train_scores": scores, "selected": best or "control",
                                    "rule": proto["statistics"]["selection"]}
    return out


def trial_decisions(proto: dict, runs: dict, sel: dict) -> dict:
    b = boot(proto)
    st = proto["statistics"]
    fl = st["floors"]
    rows, pvals = {}, {}
    for key, s in sorted(sel.items()):
        style, tf = key.split("|")
        arm = s["selected"]
        if arm == "control":
            why = ("no train cell passed coverage, so control by rule" if not s["train_scores"]
                   else "no arm beat control on train")
            rows[key] = {"selected": "control", "supported": False, "why": why}
            continue
        pr = paired(runs, style, tf, "judge", arm)
        deltas = [c["return_pct"] - a["return_pct"] for _k, a, c in pr]
        summ = ab().paired_delta_summary(deltas, **b)
        pos_a = sum(a["positions"] for _k, a, _c in pr)
        pos_c = sum(c["positions"] for _k, _a, c in pr)
        floors_ok = len(pr) >= fl["min_runs"] and min(pos_a, pos_c) >= fl["min_positions_per_arm"]
        rows[key] = {"selected": arm, "judge_runs": len(pr), "control_positions": pos_a, "arm_positions": pos_c,
                     "summary": summ, "floors_ok": floors_ok,
                     "coin_clustered": coin_cluster_ci([(k[1], c["return_pct"] - a["return_pct"]) for k, a, c in pr],
                                                       b)}
        if pr:
            pvals[key] = summ["signed_rank"]["p_value"]
    h = holm(pvals, st["holm_alpha"])
    for key, row in rows.items():
        if row["selected"] == "control":
            continue
        s = row["summary"]
        lo = s["bootstrap"]["lo"]
        row["holm"] = h.get(key)
        row["supported"] = bool(row["floors_ok"] and s["mean"] is not None and s["mean"] > 0 and lo is not None
                                and lo > 0 and h.get(key, {}).get("pass"))
        why = []
        if not row["floors_ok"]:
            why.append("below the sample floor")
        if s["mean"] is None or s["mean"] <= 0:
            why.append("judge mean delta not positive")
        if lo is None or lo <= 0:
            why.append("bootstrap interval not above 0")
        if not h.get(key, {}).get("pass"):
            why.append("fails Holm")
        row["why"] = "; ".join(why) if why else "supported"
    return {"rows": rows, "holm_family_size": len(pvals)}


def tf_coverage(cov: dict, tf: str) -> dict:
    t = coverage_test()
    judge = sorted({r["coin"] for r in cov["rows"] if r["interval"] == tf and r["window"] == "judge"
                    and r["status"] == "included"})
    train = sorted({r["coin"] for r in cov["rows"] if r["interval"] == tf and r["window"] == "train"
                    and r["status"] == "included"})
    why = []
    if len(judge) < t["min_judge_coins"]:
        why.append(f"{len(judge)} included judge coin(s), below {t['min_judge_coins']}")
    if t["train_window_required"] and not train:
        why.append("no included train window")
    return {"ok": not why, "judge_coins": judge, "train_coins": train, "why": "; ".join(why), "amendment": "A1"}


def tf_verdict(proto: dict, keyed: list, bootcfg: dict, coverage: dict) -> dict:
    fl = proto["statistics"]["floors"]
    runs = [r for _k, r in keyed]
    returns = [r["return_pct"] for r in runs]
    positions = sum(r["positions"] for r in runs)
    ci = ab().bootstrap_ci(returns, **bootcfg) if returns else {"point": None, "lo": None, "hi": None}
    if not coverage["ok"]:
        verdict, why = "insufficient-evidence", f"coverage fails ({coverage['why']}, amendment A1)"
    elif len(runs) < fl["min_runs"] or positions < fl["min_positions_per_arm"]:
        verdict, why = "insufficient-evidence", f"{len(runs)} runs and {positions} positions are below the floor"
    elif ci["lo"] is not None and ci["lo"] > 0:
        verdict, why = "keep", "bootstrap interval of the mean run return is above 0"
    elif ci["hi"] is not None and ci["hi"] < 0:
        verdict, why = "retire", "bootstrap interval of the mean run return is below 0"
    else:
        verdict, why = "insufficient-evidence", "bootstrap interval of the mean run return includes 0"
    return {"verdict": verdict, "why": why, "runs": len(runs), "positions": positions, "mean_run_return_ci": ci,
            "mean_run_return_coin_clustered": coin_cluster_ci([(k[1], r["return_pct"]) for k, r in keyed], bootcfg),
            "coverage": coverage, "net_pnl_usd": sum(r["net_pnl_usd"] for r in runs)}


def timeframe_verdicts(proto: dict, runs: dict, trials: dict, cov: dict) -> dict:
    b = boot(proto)
    out = {}
    for tf in proto["timeframes"]:
        pooled, per = [], {}
        covtf = tf_coverage(cov, tf)
        for style in STYLES:
            t = trials["rows"].get(f"{style}|{tf}") or {}
            arm = t["selected"] if t.get("supported") else "control"
            rr = select_runs(runs, style, tf, "judge", arm)
            v = tf_verdict(proto, rr, b, covtf)
            v["decision_exit"] = arm
            per[style] = v
            pooled += rr
        allv = tf_verdict(proto, pooled, b, covtf)
        inc = sorted({r["coin"] for r in cov["rows"] if r["interval"] == tf and r["window"] == "judge"
                      and r["status"] == "included"})
        exc = [{"coin": r["coin"], "reason": r["reason"]} for r in cov["rows"]
               if r["interval"] == tf and r["window"] == "judge" and r["status"] != "included"]
        allv.update({"included_coins": inc, "excluded_coins": exc})
        out[tf] = {"all": allv, "by_style": per}
    return out


def strategy_rows(proto: dict, runs: dict, trials: dict) -> dict:
    out = {}
    for tf in proto["timeframes"]:
        per = {}
        for k, v in sorted(runs.items()):
            if k[2] != tf or k[3] != "judge":
                continue
            t = trials["rows"].get(f"{v['style']}|{tf}") or {}
            arm = t["selected"] if t.get("supported") else "control"
            r = v["runs"].get(arm)
            if r is None:
                continue
            row = per.setdefault(k[0], {"style": v["style"], "decision_exit": arm, "coins": [], "returns": [],
                                        "positions": 0, "control_returns": []})
            row["coins"].append(k[1])
            row["returns"].append(r["return_pct"])
            row["control_returns"].append(v["runs"]["control"]["return_pct"])
            row["positions"] += r["positions"]
        for name, row in per.items():
            row["mean_return_pct"] = statistics.fmean(row["returns"])
            row["positive_coins"] = sum(1 for x in row["returns"] if x > 0)
            row["mean_control_return_pct"] = statistics.fmean(row["control_returns"])
        out[tf] = dict(sorted(per.items()))
    return out


def locked_tables(proto: dict, units: dict, exclusions: list) -> dict:
    b = boot(proto)
    acc = {}
    fidelity = {}
    for _uid, rec in sorted(units.items()):
        u = rec["unit"]
        if rec.get("error"):
            exclusions.append({"phase": "locked", "strategy": u["strategy"], "coin": u["coin"],
                               "interval": u["interval"], "window": u["window"], "reason": rec["error"]})
            continue
        for fam, blk in rec["locked"].items():
            if blk["base_unpriced"]:
                exclusions.append({"phase": "locked", "strategy": u["strategy"], "coin": u["coin"],
                                   "interval": u["interval"], "window": u["window"],
                                   "reason": f"{fam} base run held unpriced funding hours"})
                continue
            for arm in proto["families"][fam]["entry_locked"]["candidates"]:
                key = f"{fam}|{u['style']}|{u['interval']}|{arm}"
                a = acc.setdefault(key, {"pairs": [], "unmatched": 0, "censored": 0, "base_positions": 0,
                                         "sampled": 0, "extended": 0, "exit_identity": {}, "exit_candidate": {},
                                         "coin_run_means": []})
                run_pairs = []
                a["base_positions"] += blk["base_positions"]
                a["sampled"] += len(blk["rows"])
                for row in blk["rows"]:
                    ide, cnd = row.get("identity"), row["arms"].get(arm)
                    if not ide or not cnd or not ide.get("matched") or not cnd.get("matched") \
                            or ide.get("unpriced") or cnd.get("unpriced"):
                        a["unmatched"] += 1
                        continue
                    a["pairs"].append((ide["net_pct"], cnd["net_pct"], ide["bars_held"], cnd["bars_held"]))
                    run_pairs.append(cnd["net_pct"] - ide["net_pct"])
                    a["censored"] += int(bool(cnd.get("censored")))
                    a["extended"] += int(bool(cnd.get("extended")))
                    a["exit_identity"][ide["exit_class"]] = a["exit_identity"].get(ide["exit_class"], 0) + 1
                    a["exit_candidate"][cnd["exit_class"]] = a["exit_candidate"].get(cnd["exit_class"], 0) + 1
                    if arm == proto["families"][fam]["entry_locked"]["candidates"][0]:
                        fkey = f"{fam}|{u['interval']}"
                        f = fidelity.setdefault(fkey, {"rows": 0, "within_0_01pct": 0})
                        f["rows"] += 1
                        f["within_0_01pct"] += int(abs(ide["net_pct"] - row["base_net_pct"]) <= 0.01)
                if run_pairs:
                    a["coin_run_means"].append((u["coin"], statistics.fmean(run_pairs)))
    out = {}
    for key, a in sorted(acc.items()):
        deltas = [c - i for i, c, _bi, _bc in a["pairs"]]
        out[key] = {
            "pairs": len(a["pairs"]), "unmatched_or_rejected": a["unmatched"], "base_positions": a["base_positions"],
            "sampled": a["sampled"], "censored": a["censored"], "extended_to_window_end": a["extended"],
            "base_mean_net_pct": statistics.fmean(i for i, _c, _b, _d in a["pairs"]) if a["pairs"] else None,
            "candidate_mean_net_pct": statistics.fmean(c for _i, c, _b, _d in a["pairs"]) if a["pairs"] else None,
            "base_win_rate": (sum(1 for i, *_ in a["pairs"] if i > 0) / len(a["pairs"])) if a["pairs"] else None,
            "candidate_win_rate": (sum(1 for _i, c, *_ in a["pairs"] if c > 0) / len(a["pairs"])) if a["pairs"] else None,
            "base_median_bars": median([bi for _i, _c, bi, _bc in a["pairs"]]),
            "candidate_median_bars": median([bc for _i, _c, _bi, bc in a["pairs"]]),
            "exit_classes_base": dict(sorted(a["exit_identity"].items())),
            "exit_classes_candidate": dict(sorted(a["exit_candidate"].items())),
            "runs": len(a["coin_run_means"]),
            "position_mean_delta_net_pct": statistics.fmean(deltas) if deltas else None,
            "position_sign_test": ab().sign_test(deltas),
            "position_signed_rank": ab().wilcoxon_signed_rank(deltas),
            "run_clustered_delta_net_pct": ab().paired_delta_summary(
                [mean for _coin, mean in a["coin_run_means"]], **b),
            "run_delta_coin_clustered": coin_cluster_ci(a["coin_run_means"], b),
        }
    fid = {k: {**v, "share": (v["within_0_01pct"] / v["rows"]) if v["rows"] else None} for k, v in sorted(fidelity.items())}
    return {"tables": out, "replay_fidelity": fid}


def label_group(label: str) -> str:
    if label in DOWN:
        return "down"
    if label in UP:
        return "up"
    if label.startswith("ranging"):
        return "ranging"
    return "unlabelled"


def inversion_tables(proto: dict, units: dict, exclusions: list) -> dict:
    b = boot(proto)
    runs = collect_runs(units, exclusions, "inversion")
    out = {}
    for style in list(STYLES) + ["all"]:
        for tf in proto["inversion"]["timeframes"]:
            pr = paired(runs, style, tf, "judge", "policy_invert", "policy_plain")
            coin_deltas = [(k[1], c["return_pct"] - a["return_pct"]) for k, a, c in pr]
            matrix = {}
            for arm, idx in (("policy_plain", 1), ("policy_invert", 2)):
                m = {}
                for k, *pair in pr:
                    for sign, label, side, net in pair[idx - 1]["position_rows"]:
                        g = label_group(label or "")
                        s = "none" if sign is None else ("+1" if sign > 0 else ("-1" if sign < 0 else "0"))
                        cell = m.setdefault(f"{g}|{s}|{side}", {"positions": 0, "net_sum": 0.0, "wins": 0})
                        cell["positions"] += 1
                        if net is not None:
                            cell["net_sum"] += net
                            cell["wins"] += int(net > 0)
                for cell in m.values():
                    cell["mean_net_pct"] = cell["net_sum"] / cell["positions"] if cell["positions"] else None
                matrix[arm] = dict(sorted(m.items()))
            plain = pool([a for _k, a, _c in pr])
            inv = pool([c for _k, _a, c in pr])
            down_short_inverted = sum(v["positions"] for k, v in matrix["policy_invert"].items()
                                      if k.startswith("down|+1|short"))
            down_short_plain = sum(v["positions"] for k, v in matrix["policy_plain"].items()
                                   if k.startswith("down|-1|short"))
            down_long = sum(v["positions"] for arm in matrix.values() for k, v in arm.items()
                            if k.startswith("down|") and k.endswith("|long"))
            down_inv_raw_short = sum(v["positions"] for k, v in matrix["policy_invert"].items()
                                     if k.startswith("down|-1|"))
            out[f"{style}|{tf}"] = {
                "runs": len(pr), "plain": plain, "invert": inv,
                "run_return_delta_pct": ab().paired_delta_summary([delta for _coin, delta in coin_deltas], **b),
                "run_return_delta_coin_clustered": coin_cluster_ci(coin_deltas, b),
                "side_matrix": matrix,
                "policy_checks": {
                    "invert_arm_down_shorts_from_raw_long_signal": down_short_inverted,
                    "plain_arm_down_shorts_from_raw_short_signal": down_short_plain,
                    "long_entries_in_down_labels_either_arm": down_long,
                    "invert_arm_down_entries_from_raw_short_signal": down_inv_raw_short,
                    "policy_active": down_short_inverted > 0 or down_short_plain > 0,
                    "side_changes_where_expected": down_long == 0,
                },
            }
    return out


def windows_tables(proto: dict, units: dict, exits_units: dict, exclusions: list) -> dict:
    b = boot(proto)
    runs = collect_runs(units, exclusions, "windows")
    out = {"tables": {}, "label_diff": {}, "limit_check": {}}
    for style in list(STYLES) + ["all"]:
        for tf in proto["regime_windows"]["timeframes"]:
            a, c = f"window_bars_{tf}", f"window_time_{tf}"
            pr = paired(runs, style, tf, "judge", c, a)
            coin_deltas = [(k[1], y["return_pct"] - x["return_pct"]) for k, x, y in pr]
            out["tables"][f"{style}|{tf}"] = {
                "runs": len(pr), "window_bars": pool([x for _k, x, _y in pr]),
                "window_time": pool([y for _k, _x, y in pr]),
                "run_return_delta_pct": ab().paired_delta_summary([delta for _coin, delta in coin_deltas], **b),
                "run_return_delta_coin_clustered": coin_cluster_ci(coin_deltas, b),
                "identical_runs": sum(1 for _k, x, y in pr if x["trades_digest"] == y["trades_digest"]),
            }
    for _uid, rec in sorted(units.items()):
        if rec.get("label_diff"):
            u = rec["unit"]
            out["label_diff"][f"{u['coin']}|{u['interval']}"] = rec["label_diff"]
    for tf in proto["regime_windows"]["timeframes"]:
        same, total, ret_diff = 0, 0, []
        for _uid, rec in sorted(exits_units.items()):
            u = rec["unit"]
            if u["interval"] != tf or u["window"] != "judge" or rec.get("error"):
                continue
            k = (u["strategy"], u["coin"], u["interval"], u["window"])
            w = runs.get(k)
            if not w:
                continue
            total += 1
            x, y = rec["runs"]["control"], w["runs"][f"window_bars_{tf}"]
            same += int(x["trades_digest"] == y["trades_digest"])
            ret_diff.append(y["return_pct"] - x["return_pct"])
        out["limit_check"][tf] = {"runs": total, "identical_trades": same,
                                  "mean_abs_return_diff_pct": statistics.fmean(abs(d) for d in ret_diff) if ret_diff else None,
                                  "max_abs_return_diff_pct": max((abs(d) for d in ret_diff), default=None)}
    return out


def observations(proto: dict, exits: dict) -> dict:
    out = {}
    for tf in proto["timeframes"]:
        for style in STYLES:
            cell = exits.get(f"{style}|{tf}|judge", {}).get("arms", {}).get("control")
            if not cell or not cell["positions"]:
                continue
            ec, el = cell["exit_classes"], cell["exit_class_losses"]
            stops = ec.get("sl", 0)
            tiers = ec.get("ratchet_tier", 0)
            out[f"{style}|{tf}"] = {
                "positions": cell["positions"], "median_bars_held": cell["median_bars_held"],
                "mean_net_pct_per_position": cell["mean_net_pct_per_position"],
                "trailing_stop_share": stops / cell["positions"],
                "trailing_stop_loss_share": (el.get("sl", 0) / stops) if stops else None,
                "ratchet_tier_share": tiers / cell["positions"],
                "ratchet_tier_win_share": ((tiers - el.get("ratchet_tier", 0)) / tiers) if tiers else None,
            }
    return out


def suggestion(proto: dict, trials: dict) -> dict:
    rows = []
    for key, t in sorted(trials["rows"].items()):
        if not t.get("supported"):
            continue
        style, tf = key.split("|")
        arm = t["selected"]
        rows.append({"style": style, "timeframe": tf, "arm": arm,
                     "set": {k: v for k, v in rs.arm_body(proto, arm).items()},
                     "unset_for_trailing_owner": (["trailing_stop_atr_mult_regime"]
                                                   if "stop_loss_atr_mult" in rs.arm_body(proto, arm) else []),
                     "evidence": {"judge_runs": t["judge_runs"], "mean_run_delta_pct": t["summary"]["mean"],
                                  "bootstrap": t["summary"]["bootstrap"], "holm": t["holm"]}})
    return {"study": proto["study"], "suggest_only": proto["suggest_only"],
            "applies_to": "paper strategies of the named style and timeframe that use the deployed control exit; "
                          "approximate arms are never suggested",
            "changes": rows,
            "no_change_reason": None if rows else "no selected arm passed the judge rule (mean delta > 0, bootstrap "
                                                  "interval above 0, Holm at 0.05, sample floors); the deployed "
                                                  "control exit stays"}


def aggregate_cmd(work_dir: str) -> None:
    proto = rs.protocol()
    elig = rs.eligible_strategies()
    cov = rs.load_json(rs.COVERAGE_PATH)
    exclusions = []
    ex_units = rs.load_phase(work_dir, "exits")
    runs = collect_runs(ex_units, exclusions, "exits")
    exits = exits_tables(proto, elig, runs)
    sel = selection(proto, elig, runs)
    trials = trial_decisions(proto, runs, sel)
    tfv = timeframe_verdicts(proto, runs, trials, cov)
    locked = locked_tables(proto, rs.load_phase(work_dir, "locked"), exclusions)
    inv = inversion_tables(proto, rs.load_phase(work_dir, "inversion"), exclusions)
    win = windows_tables(proto, rs.load_phase(work_dir, "windows"), ex_units, exclusions)
    compact = []
    for phase in rs.PHASES:
        if phase == "locked":
            continue
        units = ex_units if phase == "exits" else rs.load_phase(work_dir, phase)
        for _uid, rec in sorted(units.items()):
            if rec.get("error"):
                continue
            u = rec["unit"]
            for arm, r in sorted(rec["runs"].items()):
                compact.append({"phase": phase, "strategy": u["strategy"], "style": u["style"], "coin": u["coin"],
                                "interval": u["interval"], "window": u["window"], "arm": arm,
                                **{k: v for k, v in r.items() if k != "position_rows"}})
    rs.write_gz_json(rs.RUNS_PATH, compact)
    results = {"study": proto["study"], "lock_sha256": rs.sha256_file(rs.LOCK_PATH), "exits": exits,
               "locked": locked, "inversion": inv, "windows": win, "observations": observations(proto, exits),
               "exclusions": sorted(exclusions, key=lambda e: (e["phase"], e["strategy"], e["coin"], e["interval"],
                                                               e["window"]))}
    rs.write_json(rs.RESULTS_PATH, clean(results))
    verdict = {"study": proto["study"], "lock_sha256": rs.sha256_file(rs.LOCK_PATH),
               "amendments_sha256": rs.sha256_file(AMENDMENTS_PATH), "amendments": amendments(), "selection": sel,
               "trials": trials, "timeframes": tfv, "strategies": strategy_rows(proto, runs, trials)}
    rs.write_json(rs.VERDICT_PATH, clean(verdict))
    rs.write_json(rs.SUGGEST_PATH, clean(suggestion(proto, trials)))
    print(f"wrote results, verdict, suggestion and {len(compact)} run rows")


def strip_volatile(rec: dict) -> dict:
    return {k: v for k, v in rec.items() if k not in ("seconds", "finished_utc")}


def rerun_check_cmd(work_dir: str, workers: int) -> None:
    held = rs.require_lock()
    proto = rs.protocol()
    picked = []
    for phase in rs.PHASES:
        units = rs.phase_units(proto, phase)
        by_tf = {}
        for u in units:
            by_tf.setdefault(u["interval"], []).append(u)
        for tf in sorted(by_tf):
            us = sorted(by_tf[tf], key=rs.unit_id)
            step = max(1, len(us) // 2)
            picked += us[::step][:2]
    fresh_dir = os.path.join(work_dir, "rerun")
    if os.path.exists(os.path.join(fresh_dir, "ckpt")):
        import shutil
        shutil.rmtree(os.path.join(fresh_dir, "ckpt"))
    rows = []
    by_phase = {}
    for u in picked:
        by_phase.setdefault(u["phase"], []).append(u)
    for phase, us in sorted(by_phase.items()):
        new = rs.run_units(us, phase, fresh_dir, workers, held)
        for u in us:
            old = rs.read_gz_json(os.path.join(work_dir, "ckpt", phase, rs.unit_id(u) + ".json.gz"))
            same = strip_volatile(old) == strip_volatile(new[rs.unit_id(u)])
            rows.append({"unit": rs.unit_id(u), "identical": same})
    out = {"study": proto["study"], "lock_sha256": rs.sha256_file(rs.LOCK_PATH), "units": len(rows),
           "identical": sum(1 for r in rows if r["identical"]), "rows": rows,
           "note": "fresh work directory with an empty label cache; every checkpoint compared field by field "
                   "except the timing fields"}
    rs.write_json(rs.RERUN_PATH, out)
    print(f"rerun check: {out['identical']}/{out['units']} identical")
