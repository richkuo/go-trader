#!/usr/bin/env python3
import argparse
import json
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
TARGET = ROOT / "scheduler" / "strategyengine" / "catalog.json"
COMMAND = "uv run --no-sync python scripts/strategy_catalog_file.py --write"


def render() -> str:
    sys.path.insert(0, str(ROOT / "shared_tools"))
    import strategy_catalog

    return json.dumps(strategy_catalog.build_catalog(), indent=1, sort_keys=True, ensure_ascii=False) + "\n"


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


def main() -> int:
    parser = argparse.ArgumentParser(prog="strategy_catalog_file.py")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--write", action="store_true")
    mode.add_argument("--check", action="store_true")
    args = parser.parse_args()
    text = render()
    rel = TARGET.relative_to(ROOT)
    if args.write:
        TARGET.write_text(text, encoding="utf-8", newline="\n")
        print(f"{rel}: {len(text.encode())} bytes")
        return 0
    current = TARGET.read_text(encoding="utf-8") if TARGET.is_file() else ""
    if current == text:
        print(f"{rel}: current")
        return 0
    print(f"::error file={rel}::The strategy registries and {rel} differ. Run: {COMMAND}")
    for item in changed_ids(current, text) or ["(formatting only)"]:
        print(f"  {item}")
    return 1


if __name__ == "__main__":
    sys.exit(main())
