#!/usr/bin/env python3
import argparse
import json
import pathlib
import subprocess
import sys
from typing import Callable, NamedTuple

ROOT = pathlib.Path(__file__).resolve().parent.parent
TARGET = ROOT / "scheduler" / "strategyengine" / "catalog.json"
OPTIONS_TARGET = ROOT / "scheduler" / "optionengine" / "setup_strategies.json"
OPTIONS_SOURCE = ROOT / "shared_strategies" / "options" / "strategies.py"
COMMAND = "uv run --no-sync python scripts/strategy_catalog_file.py --write"


def render() -> str:
    sys.path.insert(0, str(ROOT / "shared_tools"))
    import strategy_catalog

    return json.dumps(strategy_catalog.build_catalog(), indent=1, sort_keys=True, ensure_ascii=False) + "\n"


def render_options() -> str:
    proc = subprocess.run([sys.executable, str(OPTIONS_SOURCE), "--list-json"], cwd=ROOT, capture_output=True,
                          encoding="utf-8")
    source = OPTIONS_SOURCE.relative_to(ROOT)
    if proc.returncode != 0:
        raise SystemExit(f"{source} --list-json: exit {proc.returncode}: {proc.stderr.strip()[-400:]}")
    entries = []
    for item in json.loads(proc.stdout):
        name, description = item["id"], item["description"]
        if not isinstance(name, str) or not name.strip() or name != name.strip():
            raise SystemExit(f"{source}: malformed options strategy id {name!r}")
        if not isinstance(description, str) or not description.strip():
            raise SystemExit(f"{source}: options strategy {name} has no description")
        if any(e["id"] == name for e in entries):
            raise SystemExit(f"{source}: options strategy {name} is listed twice")
        entries.append({"id": name, "description": description})
    if not entries:
        raise SystemExit(f"{source}: no options strategies")
    return json.dumps(entries, indent=1, ensure_ascii=False) + "\n"


def _entries(text: str) -> dict:
    return {(e["kind"], e["id"]): e for e in json.loads(text)["entries"]}


def changed_ids(old: str, new: str) -> list:
    try:
        before = _entries(old)
    except (ValueError, KeyError, TypeError):
        return ["(the committed file is not a valid catalog)"]
    after = _entries(new)
    return [f"{kind} {name}" for kind, name in sorted(before.keys() | after.keys())
            if before.get((kind, name)) != after.get((kind, name))]


def changed_options(old: str, new: str) -> list:
    try:
        before = {e["id"]: e for e in json.loads(old)}
    except (ValueError, KeyError, TypeError):
        return ["(the committed file is not a valid options list)"]
    after = {e["id"]: e for e in json.loads(new)}
    changed = [f"options {name}" for name in sorted(before.keys() | after.keys()) if before.get(name) != after.get(name)]
    if not changed and list(before) != list(after):
        return [f"(order only: {', '.join(after)})"]
    return changed


class Target(NamedTuple):
    path: pathlib.Path
    source: str
    render: Callable[[], str]
    changed: Callable[[str, str], list]


TARGETS = (
    Target(TARGET, "The strategy registries", render, changed_ids),
    Target(OPTIONS_TARGET, "The options strategy registry", render_options, changed_options),
)


def main() -> int:
    parser = argparse.ArgumentParser(prog="strategy_catalog_file.py")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--write", action="store_true")
    mode.add_argument("--check", action="store_true")
    args = parser.parse_args()
    stale = False
    for target, text in [(target, target.render()) for target in TARGETS]:
        rel = target.path.relative_to(ROOT)
        if args.write:
            target.path.write_text(text, encoding="utf-8", newline="\n")
            print(f"{rel}: {len(text.encode())} bytes")
            continue
        present = target.path.is_file()
        current = target.path.read_text(encoding="utf-8") if present else ""
        if current == text:
            print(f"{rel}: current")
            continue
        stale = True
        print(f"::error file={rel}::{target.source} and {rel} differ. Run: {COMMAND}")
        changed = target.changed(current, text) if present else ["(the file is missing)"]
        for item in changed or ["(formatting only)"]:
            print(f"  {item}")
    return 1 if stale else 0


if __name__ == "__main__":
    sys.exit(main())
