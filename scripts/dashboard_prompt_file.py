#!/usr/bin/env python3
import argparse
import importlib
import json
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
TARGET = ROOT / "scheduler" / "trade_feedback_prompts.json"
SCRIPTS = {"strategy_improvement": "llm_strategy_improvement", "trade_marks": "llm_strategy_feedback"}
COMMAND = "uv run --no-sync python scripts/dashboard_prompt_file.py --write"


def render() -> str:
    sys.path.insert(0, str(ROOT / "shared_scripts"))
    prompts = {}
    for name, module in SCRIPTS.items():
        script = importlib.import_module(module)
        prompts[name] = script.system_prompt(script.load_schema())
    return json.dumps(prompts, indent=1, sort_keys=True, ensure_ascii=False) + "\n"


def changed(old: str, new: str) -> list:
    try:
        before = dict(json.loads(old))
    except (ValueError, TypeError):
        return ["(the committed file is not a valid prompt file)"]
    after = json.loads(new)
    return [f"prompt {name}" for name in sorted(before.keys() | after.keys()) if before.get(name) != after.get(name)]


def main() -> int:
    parser = argparse.ArgumentParser(prog="dashboard_prompt_file.py")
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
    present = TARGET.is_file()
    current = TARGET.read_text(encoding="utf-8") if present else ""
    if current == text:
        print(f"{rel}: current")
        return 0
    print(f"::error file={rel}::The dashboard prompts or schemas and {rel} differ. Run: {COMMAND}")
    for item in (changed(current, text) if present else ["(the file is missing)"]) or ["(formatting only)"]:
        print(f"  {item}")
    return 1


if __name__ == "__main__":
    sys.exit(main())
