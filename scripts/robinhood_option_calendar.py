#!/usr/bin/env python3
import argparse
import importlib.metadata
import json
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
TARGET = ROOT / "scheduler" / "robinhood_option_calendar.json"
COMMAND = "uv run --no-sync python scripts/robinhood_option_calendar.py --write"
CALENDAR = "XNYS"
LIBRARY = "exchange_calendars"
FIRST = "2020-01-02"
LAST = "2029-12-31"
ZONE = "America/New_York"
REGULAR_CLOSE = "16:00"


def build() -> dict:
    import exchange_calendars
    import pandas as pd

    cal = exchange_calendars.get_calendar(CALENDAR, start=FIRST, end=LAST)
    sessions = {s.date().isoformat() for s in cal.sessions}
    first, last = cal.first_session.date().isoformat(), cal.last_session.date().isoformat()
    if (first, last) != (FIRST, LAST):
        raise SystemExit(f"the library covers {first}..{last}, and the table needs {FIRST}..{LAST}")
    weekdays = {d.date().isoformat() for d in pd.bdate_range(FIRST, LAST)}
    if sessions - weekdays:
        raise SystemExit(f"the table has no weekend sessions, and the library has {sorted(sessions - weekdays)}")
    early = {}
    for session in cal.sessions:
        close = cal.session_close(session).tz_convert(ZONE)
        day, text = session.date().isoformat(), close.strftime("%H:%M")
        if close.date().isoformat() != day or close.second:
            raise SystemExit(f"session {day} closes at {close}, outside the table format")
        if text != REGULAR_CLOSE:
            early[day] = text
    return {
        "calendar": CALENDAR,
        "library": LIBRARY,
        "library_version": importlib.metadata.version(LIBRARY),
        "command": COMMAND,
        "zone": ZONE,
        "first_session": first,
        "last_session": last,
        "regular_close": REGULAR_CLOSE,
        "holidays": sorted(weekdays - sessions),
        "early_closes": early,
    }


def render(table: dict) -> str:
    return json.dumps(table, indent=1) + "\n"


def differences(old: str, new: dict) -> list:
    try:
        before = json.loads(old)
        held, early = set(before["holidays"]), dict(before["early_closes"])
    except (ValueError, KeyError, TypeError):
        return ["the committed file is not a valid table"]
    out = [f"{key}: file {before.get(key)!r}, library {value!r}" for key, value in new.items()
           if key not in ("holidays", "early_closes") and before.get(key) != value]
    out += [f"{day}: a holiday only in the {'file' if day in held else 'library'}" for day in sorted(held ^ set(new["holidays"]))]
    out += [f"{day}: early close file {early.get(day)}, library {new['early_closes'].get(day)}"
            for day in sorted(early.keys() | new["early_closes"].keys()) if early.get(day) != new["early_closes"].get(day)]
    return out or ["formatting only"]


def main() -> int:
    parser = argparse.ArgumentParser(prog="robinhood_option_calendar.py")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--write", action="store_true")
    mode.add_argument("--check", action="store_true")
    args = parser.parse_args()
    table = build()
    text = render(table)
    rel = TARGET.relative_to(ROOT)
    if args.write:
        TARGET.write_text(text, encoding="utf-8", newline="\n")
        print(f"{rel}: {len(table['holidays'])} holidays, {len(table['early_closes'])} early closes, {table['first_session']}..{table['last_session']}")
        return 0
    current = TARGET.read_text(encoding="utf-8") if TARGET.is_file() else ""
    if current == text:
        print(f"{rel}: current")
        return 0
    print(f"::error file={rel}::{rel} and {LIBRARY} {table['library_version']} differ. Run: {COMMAND}")
    for item in differences(current, table):
        print(f"  {item}")
    return 1


if __name__ == "__main__":
    sys.exit(main())
