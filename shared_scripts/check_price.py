#!/usr/bin/env python3

import os
import sys
import json
import math
import traceback

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "shared_tools"))

import egress_policy


PROBE_CONTRACT = "price_batch_v1"


def main():
    symbols = sys.argv[1:]
    if symbols == ["--probe-only"]:
        from ccxt import binanceus
        print(json.dumps({"contract": PROBE_CONTRACT, "probe": True}))
        return
    if not symbols:
        print(json.dumps({}))
        return

    try:
        import ccxt
        exchange = egress_policy.pin_ccxt(ccxt.binanceus({"enableRateLimit": True}))

        prices = {}
        for symbol in symbols:
            try:
                ticker = exchange.fetch_ticker(symbol)
                last = ticker["last"]
                if isinstance(last, bool) or not isinstance(last, (int, float)):
                    raise TypeError(f"ticker last is not a number: {last!r}")
                if not math.isfinite(last):
                    raise ValueError(f"ticker last is not finite: {last!r}")
                prices[symbol] = float(last)
            except Exception as e:
                print(f"Failed to fetch {symbol}: {e}", file=sys.stderr)

        print(json.dumps(prices))

    except Exception as e:
        traceback.print_exc(file=sys.stderr)
        print(json.dumps({}))
        sys.exit(1)


if __name__ == "__main__":
    main()
