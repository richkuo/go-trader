#!/usr/bin/env python3

import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "shared_tools"))

import egress_policy
from stdout_contract import json_stdout


def fetch_okx_balance():
    import ccxt

    api_key = os.environ.get("OKX_API_KEY", "")
    api_secret = os.environ.get("OKX_API_SECRET", "")
    passphrase = os.environ.get("OKX_PASSPHRASE", "")
    sandbox = os.environ.get("OKX_SANDBOX", "") == "1"

    if not (api_key and api_secret and passphrase):
        raise ValueError("OKX_API_KEY, OKX_API_SECRET, and OKX_PASSPHRASE env vars required")

    config = {
        "apiKey": api_key,
        "secret": api_secret,
        "password": passphrase,
        "enableRateLimit": True,
    }
    if sandbox:
        config["sandbox"] = True

    exchange = egress_policy.pin_ccxt(ccxt.okx(config))
    balance = exchange.fetch_balance({"type": "trading"})
    total = balance.get("total", {})
    usdt = float(total.get("USDT", 0))
    if usdt > 0:
        return usdt
    info = balance.get("info", {})
    if isinstance(info, dict):
        details = info.get("data", [{}])
        if details:
            total_eq = float(details[0].get("totalEq", 0))
            if total_eq > 0:
                return total_eq
    return usdt


def fetch_robinhood_balance():
    username = os.environ.get("ROBINHOOD_USERNAME", "")
    password = os.environ.get("ROBINHOOD_PASSWORD", "")
    totp_secret = os.environ.get("ROBINHOOD_TOTP_SECRET", "")

    if not (username and password and totp_secret):
        raise ValueError("ROBINHOOD_USERNAME, ROBINHOOD_PASSWORD, and ROBINHOOD_TOTP_SECRET env vars required")

    sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "platforms", "robinhood"))
    from adapter import robinhood_library, robinhood_login

    robinhood_login(username, password, totp_secret)
    with robinhood_library() as rh:
        try:
            profile = rh.profiles.load_account_profile()
            buying_power = float(profile.get("crypto_buying_power", 0))
            if buying_power > 0:
                return buying_power
            return float(profile.get("portfolio_cash", 0))
        finally:
            rh.logout()


PROBE_CONTRACT = "platform_balance_v1"

PLATFORM_FETCHERS = {
    "okx": fetch_okx_balance,
    "robinhood": fetch_robinhood_balance,
}


def main():
    with json_stdout() as emit:
        platform = None
        for arg in sys.argv[1:]:
            if arg.startswith("--platform="):
                platform = arg.split("=", 1)[1]

        if not platform:
            emit({"balance": 0, "error": "usage: check_balance.py --platform=<name>"})
            sys.exit(1)

        fetcher = PLATFORM_FETCHERS.get(platform)
        if "--probe-only" in sys.argv[1:]:
            if platform == "okx":
                from ccxt import okx
            emit({"contract": PROBE_CONTRACT, "probe": True, "supported": fetcher is not None})
            return

        if not fetcher:
            emit({"balance": 0, "error": f"unsupported platform: {platform}"})
            sys.exit(1)

        try:
            balance = fetcher()
            emit({"balance": balance})
        except Exception as e:
            emit({"balance": 0, "error": str(e)})
            sys.exit(1)


if __name__ == "__main__":
    main()
