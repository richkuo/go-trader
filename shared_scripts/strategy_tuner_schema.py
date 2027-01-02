#!/usr/bin/env python3

import argparse
import json
import os
import sys

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
sys.path.insert(0, os.path.join(ROOT, "backtest"))

from registry_loader import load_registry, registry_for_strategy_type

ALLOWLIST_CONTRACT = "improvement_allowlist_v1"


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--type", default="spot")
    parser.add_argument("--strategy")
    parser.add_argument("--probe-only", action="store_true")
    parser.add_argument("--research-support", action="store_true")
    parser.add_argument("--config", default="")
    parser.add_argument("--strategy-id", action="append", default=None)
    parser.add_argument("--improvement-allowlist", action="store_true")
    parser.add_argument("--dimension", default="open", choices=["open", "exit", "gate"])
    args = parser.parse_args()
    strategy_ids = list(args.strategy_id or [])
    args.strategy_id = strategy_ids[-1] if strategy_ids else ""

    if args.improvement_allowlist:
        if args.probe_only:
            from tune_live import read_config_snapshot
            from tune_improvement import allowlist
            print(json.dumps({"contract": ALLOWLIST_CONTRACT, "probe": True}))
            return
        if not args.config:
            print(json.dumps({"error": "--improvement-allowlist needs --config"}))
            sys.exit(1)
        if len(set(strategy_ids)) != len(strategy_ids):
            print(json.dumps({"error": "--strategy-id repeats a strategy"}))
            sys.exit(1)
        from tune_live import read_config_snapshot
        from tune_improvement import allowlist
        try:
            snapshot = read_config_snapshot(args.config)
        except (OSError, ValueError) as exc:
            print(json.dumps({"error": f"config: {exc}"}))
            sys.exit(1)
        print(json.dumps(allowlist(snapshot, strategy_ids), sort_keys=True))
        return

    if args.strategy is None:
        parser.error("the following arguments are required: --strategy")

    if args.probe_only:
        print(json.dumps({"ok": True}))
        return

    reg_key = registry_for_strategy_type(args.type)
    reg = load_registry(reg_key)
    name = args.strategy.strip()
    strat = reg.STRATEGY_REGISTRY.get(name)
    if not strat:
        print(json.dumps({"error": f"unknown strategy {name!r} in {reg_key} registry"}))
        sys.exit(1)

    out = {
        "strategy": name,
        "registry": reg_key,
        "description": strat.get("description", ""),
        "default_params": dict(strat.get("default_params") or {}),
    }
    if args.research_support:
        if not args.config or not args.strategy_id:
            print(json.dumps({"error": "--research-support needs --config and --strategy-id"}))
            sys.exit(1)
        from tune_live import research_support
        try:
            out["research"] = research_support(args.config, args.strategy_id, args.dimension,
                                               include_dimensions=True)
        except (OSError, ValueError) as exc:
            out["research"] = {"supported": False, "status": "config_error", "reason": str(exc)}
    print(json.dumps(out))


if __name__ == "__main__":
    main()
