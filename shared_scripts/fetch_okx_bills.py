#!/usr/bin/env python3

import argparse
import json
import os
import sys
import traceback
from datetime import datetime, timezone


sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "platforms", "okx"))


PROBE_CONTRACT = "okx_bills_v1"


def _parse_args(argv=None):
    parser = argparse.ArgumentParser(description="Fetch OKX account bills since a cursor.")
    parser.add_argument(
        "--since-ms",
        type=int,
        default=0,
        help="Only return bills settled at or after this epoch-millisecond cursor.",
    )
    parser.add_argument("--probe-only", action="store_true",
                        help="startup compatibility probe: validate the argv shape and the imports and exit 0 without a venue read")
    return parser.parse_args(argv)


def main(argv=None):
    args = _parse_args(argv)
    if args.probe_only:
        from adapter import OKXExchangeAdapter
        print(json.dumps({"contract": PROBE_CONTRACT, "probe": True}))
        return
    try:
        from adapter import OKXExchangeAdapter
        adapter = OKXExchangeAdapter()
        if not adapter.is_live:
            _emit_error("OKX adapter not live — set OKX_API_KEY / OKX_API_SECRET / OKX_PASSPHRASE")
            return
        bills, capped = adapter.get_account_bills(since_ms=args.since_ms)
    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        _emit_error(str(e))
        return

    print(json.dumps({
        "bills": bills or [],
        "capped": bool(capped),
        "platform": "okx",
        "timestamp": datetime.now(timezone.utc).isoformat(),
    }))


def _emit_error(message):
    print(json.dumps({
        "bills": [],
        "capped": False,
        "platform": "okx",
        "timestamp": datetime.now(timezone.utc).isoformat(),
        "error": message,
    }))
    sys.exit(1)


if __name__ == "__main__":
    main()
