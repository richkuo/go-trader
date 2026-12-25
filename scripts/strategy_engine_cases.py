#!/usr/bin/env python3
import importlib.util
import json
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent


def load_registry():
    path = ROOT / "shared_strategies" / "open" / "registry.py"
    spec = importlib.util.spec_from_file_location("_strategy_engine_cases_registry", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def emit(row: dict) -> None:
    print(json.dumps(row, allow_nan=False))


def _violations(registry, name: str, constraints, params: dict):
    for expr in constraints:
        lhs, op, rhs = registry._parse_constraint(name, expr)
        bound = rhs if isinstance(rhs, float) else params[rhs]
        if not isinstance(bound, (int, float)) or isinstance(bound, bool):
            continue
        for value in (bound, bound - 1, bound + 1):
            yield {lhs: value}
        for value in ("text", "1_0", " 5 ", "1__0", "_1", "+7", "1e2", "inf", "-Infinity", "nan", "0x10", "", True, None):
            yield {lhs: value}


def params_cases() -> None:
    registry = load_registry()
    for platform in registry.VALID_PLATFORMS:
        for name, entry in sorted(registry.build_registry(platform, include_hidden=True).items()):
            parsed = [(e, registry._parse_constraint(name, e)) for e in entry["constraints"]]
            for overrides in [{}, *_violations(registry, name, entry["constraints"], entry["default_params"])]:
                effective = {**entry["default_params"], **overrides}
                row = {"strategy": name, "platform": platform, "overrides": overrides}
                try:
                    registry._enforce_parsed_constraints(name, effective, parsed)
                    row["params"] = effective
                except ValueError as exc:
                    row["error"] = str(exc)
                emit(row)


MODES = {"params": params_cases}


def main() -> int:
    if len(sys.argv) != 2 or sys.argv[1] not in MODES:
        print(f"usage: strategy_engine_cases.py {{{'|'.join(MODES)}}}", file=sys.stderr)
        return 2
    MODES[sys.argv[1]]()
    return 0


if __name__ == "__main__":
    sys.exit(main())
