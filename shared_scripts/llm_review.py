#!/usr/bin/env python3

import json
import math
import os
import re
import sys

import requests

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "shared_tools"))

import egress_policy

ANTHROPIC_API_URL = "https://api.anthropic.com/v1/messages"
ANTHROPIC_VERSION = "2023-06-01"
API_KEY_ENV = "ANTHROPIC_API_KEY"

DEFAULT_WORD_CAP = 55
DEFAULT_MAX_DEBATE_ROUNDS = 1
PER_CALL_TIMEOUT_S = 60
MAX_TOKENS_PER_CALL = 16000
EFFORT = "low"
DEFAULT_MODEL = "claude-opus-5-5"
OHLCV_LIMIT = 100
FUNDING_DAYS = 3
MAX_REPLY_BYTES = 4 << 20
REDACTED = "[redacted]"

VALID_VERDICTS = ("bullish", "bearish", "mixed")

USAGE_STDERR_PREFIX = "llm_review_usage "

JUDGE_SCHEMA = {
    "type": "object",
    "properties": {
        "verdict": {"type": "string", "enum": list(VALID_VERDICTS)},
        "rationale": {"type": "string"},
    },
    "required": ["verdict", "rationale"],
    "additionalProperties": False,
}

STYLE_RULES = (
    "Write for a smart 18-year-old with no trading background: plain language, "
    "no jargon, no indicator names without a one-word gloss. "
    "Keep it to {cap} words or fewer; the digest cuts everything after word {cap}."
)


def truncate_to_word_cap(text, cap):
    words = str(text or "").split()
    if len(words) <= cap:
        return " ".join(words)
    return " ".join(words[:cap]) + " …"


def summarize_ohlcv(candles):
    closes = []
    highs = []
    lows = []
    for row in candles or []:
        try:
            highs.append(float(row[2]))
            lows.append(float(row[3]))
            closes.append(float(row[4]))
        except (TypeError, ValueError, IndexError):
            return None
    if len(closes) < 5 or not all(map(math.isfinite, highs + lows + closes)):
        return None

    def pct_change(n):
        if len(closes) <= n or closes[-1 - n] == 0:
            return None
        return round((closes[-1] / closes[-1 - n] - 1) * 100, 2)

    last = closes[-1]
    hi = max(highs)
    lo = min(lows)
    return {
        "last_close": last,
        "bars": len(closes),
        "change_pct_5": pct_change(5),
        "change_pct_20": pct_change(20),
        "change_pct_50": pct_change(50),
        "pct_below_high": round((hi - last) / hi * 100, 2) if hi else None,
        "pct_above_low": round((last - lo) / lo * 100, 2) if lo else None,
    }


_ROBINHOOD_REVIEW_CLASSES = {"spot": "crypto", "options": "stock"}


def load_platform_adapter(platform, strat_type="", symbol=""):
    if not platform:
        return None
    base = os.path.join(os.path.dirname(__file__), "..", "platforms", platform)
    path = os.path.join(base, "adapter.py")
    if not os.path.exists(path):
        return None
    try:
        import importlib.util

        sys.path.insert(0, base)
        spec = importlib.util.spec_from_file_location(f"{platform}_adapter_llm_review", path)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        kwargs = {}
        if platform == "robinhood":
            asset_class = _ROBINHOOD_REVIEW_CLASSES.get(strat_type)
            if asset_class is None:
                return None
            mod.robinhood_yahoo_ticker(asset_class, symbol)
            kwargs["asset_class"] = asset_class
        for name in dir(mod):
            if name.endswith("ExchangeAdapter"):
                return getattr(mod, name)(**kwargs)
    except Exception:
        return None
    return None


def gather_market_context(ctx):
    symbol = ctx.get("symbol") or ""
    coin = symbol.split("/")[0] if "/" in symbol else symbol
    adapter = load_platform_adapter(ctx.get("platform"), ctx.get("type") or "", coin)
    timeframe = ctx.get("timeframe") or "1h"

    ohlcv_summary = None
    funding = None
    if adapter is not None:
        try:
            read_ohlcv = getattr(adapter, "get_review_ohlcv", None) or getattr(adapter, "get_ohlcv", None)
            if read_ohlcv is not None:
                ohlcv_summary = summarize_ohlcv(read_ohlcv(coin, timeframe, OHLCV_LIMIT))
        except Exception:
            ohlcv_summary = None
        try:
            if hasattr(adapter, "get_review_funding"):
                rate, rates = adapter.get_review_funding(coin, FUNDING_DAYS)
                if rate is not None:
                    funding = {"current_rate": rate}
                    if rates:
                        funding["avg_rate_3d"] = sum(rates) / len(rates)
                        funding["samples_3d"] = len(rates)
        except Exception:
            funding = None
    return {"ohlcv_summary": ohlcv_summary, "funding": funding}


def new_usage():
    return {"calls": 0, "input_tokens": 0, "output_tokens": 0}


def record_usage(usage, reply_usage):
    if usage is None:
        return
    usage["calls"] += 1
    if isinstance(reply_usage, dict):
        for key in ("input_tokens", "output_tokens"):
            value = reply_usage.get(key)
            if isinstance(value, int) and not isinstance(value, bool) and value >= 0:
                usage[key] += value
    try:
        print(USAGE_STDERR_PREFIX + json.dumps(usage), file=sys.stderr, flush=True)
    except (OSError, ValueError):
        pass


def new_session():
    return egress_policy.pin_requests_session(requests.Session())


def key_forms(key):
    forms = {key, key.strip(), json.dumps(key)[1:-1], repr(key)[1:-1]} - {""}
    return sorted(forms, key=len, reverse=True) if key.strip() else []


def escaped_key_pattern(key):
    out, after_slash = "", False
    for i, char in enumerate(key):
        if char == "\\":
            if not after_slash:
                out += (r"(?<!\\)" if i == 0 else "") + r"\\+(?:(?i:u005c)\\*)?"
            after_slash = True
            continue
        plain = re.escape(char)
        escaped = f"(?i:u{ord(char):04x})" + (f"|{plain}" if char in "\"'/" else "")
        if after_slash:
            out += f"(?:{escaped}|{plain})"
        else:
            out += "(?:" + (r"(?<!\\)" if i == 0 else "") + rf"\\+(?:{escaped})|{plain})"
        after_slash = False
    return re.compile(out)


def redact_key(text):
    text = str(text)
    key = os.environ.get(API_KEY_ENV, "")
    for form in key_forms(key):
        text = text.replace(form, REDACTED)
    if "\\" in text and key.strip():
        text = escaped_key_pattern(key.strip()).sub(REDACTED, text)
    return text


def redact_secrets(text):
    return egress_policy.redact(redact_key(text))


def require_header_key():
    key = os.environ.get(API_KEY_ENV, "")
    if key and not all("!" <= c <= "~" for c in key):
        raise RuntimeError(f"{API_KEY_ENV} holds a character that a request header cannot carry; nothing was sent")


def build_entry_call(model, usage):
    require_header_key()
    call = build_llm_call(model, usage=usage, allow_redirects=False, max_reply_bytes=MAX_REPLY_BYTES, redact=redact_key)

    def entry_call(system, user, schema=None):
        text = call(system, user, schema=schema)
        refuse_key_echo(text)
        return text

    return entry_call


def refuse_key_echo(text):
    key = os.environ.get(API_KEY_ENV, "")
    if key and key in text:
        raise RuntimeError("the model reply contains the API key")


def reply_content(resp, max_reply_bytes):
    if max_reply_bytes is None:
        return resp.content
    chunks, size = [], 0
    for chunk in resp.iter_content(65536):
        size += len(chunk)
        if size > max_reply_bytes:
            raise RuntimeError(f"API reply is larger than {max_reply_bytes} bytes")
        chunks.append(chunk)
    return b"".join(chunks)


def build_llm_call(model, api_url=ANTHROPIC_API_URL, timeout=PER_CALL_TIMEOUT_S, usage=None,
                   effort=EFFORT, max_tokens=MAX_TOKENS_PER_CALL, reply_info=None,
                   allow_redirects=True, max_reply_bytes=None, redact=str):
    api_key = os.environ.get(API_KEY_ENV, "")
    if not api_key:
        raise RuntimeError(f"{API_KEY_ENV} is not set")
    session = new_session()

    def llm_call(system, user, schema=None):
        output_config = {"effort": effort}
        if schema is not None:
            output_config["format"] = {"type": "json_schema", "schema": schema}
        payload = json.dumps({
            "model": model,
            "max_tokens": max_tokens,
            "output_config": output_config,
            "system": system,
            "messages": [{"role": "user", "content": user}],
        }).encode("utf-8")
        resp = session.post(api_url, data=payload, timeout=timeout, headers={
            "content-type": "application/json",
            "x-api-key": api_key,
            "anthropic-version": ANTHROPIC_VERSION,
        }, allow_redirects=allow_redirects, stream=max_reply_bytes is not None)
        with resp:
            if not 200 <= resp.status_code < 300:
                raise RuntimeError(f"API HTTP {resp.status_code}: {api_error_message(resp, max_reply_bytes, redact)}") from None
            content = reply_content(resp, max_reply_bytes)
        body = json.loads(content.decode("utf-8"))
        if not isinstance(body, dict):
            raise RuntimeError("API response is not a JSON object")
        record_usage(usage, body.get("usage"))
        stop_reason = body.get("stop_reason")
        if reply_info is not None:
            reply_info["model"] = body.get("model")
            reply_info["stop_reason"] = stop_reason
        if stop_reason == "refusal":
            details = body.get("stop_details")
            category = details.get("category") if isinstance(details, dict) else None
            raise RuntimeError(f"model refused (category: {category or 'unspecified'})")
        if stop_reason == "max_tokens":
            raise RuntimeError(f"reply cut off at max_tokens={max_tokens}")
        if stop_reason != "end_turn":
            raise RuntimeError(f"unexpected stop_reason {stop_reason!r}")
        parts = body.get("content") or []
        text = "".join(p.get("text", "") for p in parts if p.get("type") == "text")
        if not text.strip():
            raise RuntimeError("empty completion")
        return text.strip()

    return llm_call


def api_error_message(resp, max_reply_bytes=None, redact=str):
    try:
        body = json.loads(reply_content(resp, max_reply_bytes).decode("utf-8"))
        message = body["error"]["message"]
        if isinstance(message, str) and message.strip():
            return redact(message.strip())[:300]
    except Exception:
        pass
    return str(resp.reason or "request failed")


def entry_summary(ctx):
    lev = ctx.get("leverage") or 0
    lev_txt = f" at {lev:g}x leverage" if lev else ""
    return (
        f"Strategy {ctx.get('strategy_id')} just opened a {ctx.get('side')} position on "
        f"{ctx.get('symbol')} ({ctx.get('platform')}, {ctx.get('type')}, "
        f"{'live' if ctx.get('is_live') else 'paper'}) at {ctx.get('entry_price')}"
        f"{lev_txt}, timeframe {ctx.get('timeframe')}"
        + (f", market regime '{ctx['regime']}'" if ctx.get("regime") else "")
        + "."
    )


def parse_judge_output(text, word_cap):
    try:
        obj = json.loads(text)
    except (TypeError, ValueError):
        raise RuntimeError("judge output is not valid JSON") from None
    if not isinstance(obj, dict) or set(obj) != {"verdict", "rationale"}:
        raise RuntimeError("judge output does not match the verdict schema")
    verdict = obj["verdict"]
    rationale = obj["rationale"]
    if not isinstance(verdict, str) or verdict not in VALID_VERDICTS:
        raise RuntimeError(f"judge verdict {verdict!r} is not one of {', '.join(VALID_VERDICTS)}")
    if not isinstance(rationale, str) or not rationale.strip():
        raise RuntimeError("judge rationale is empty")
    return verdict, truncate_to_word_cap(rationale, word_cap)


def run_pipeline(ctx, market, llm_call, max_debate_rounds=DEFAULT_MAX_DEBATE_ROUNDS,
                 word_cap=DEFAULT_WORD_CAP):
    style = STYLE_RULES.format(cap=word_cap)
    entry = entry_summary(ctx)

    per_analyst = {}

    tech_data = {
        "indicators": ctx.get("indicators") or {},
        "entry_atr": ctx.get("entry_atr"),
        "ohlcv_summary": market.get("ohlcv_summary"),
    }
    per_analyst["technical"] = truncate_to_word_cap(llm_call(
        "You are the technical analyst on a trading desk. " + style,
        f"{entry}\nTechnical data (the strategy's own entry indicators plus recent "
        f"price stats; null means unavailable):\n{json.dumps(tech_data, default=str)}\n"
        "Give your read on this entry's price/momentum picture.",
    ), word_cap)

    funding = market.get("funding")
    if funding is not None:
        per_analyst["derivatives"] = truncate_to_word_cap(llm_call(
            "You are the derivatives analyst on a trading desk. " + style,
            f"{entry}\nFunding-rate data (positive = longs pay shorts):\n"
            f"{json.dumps(funding, default=str)}\n"
            "Give your read on what positioning/funding implies for this entry.",
        ), word_cap)

    notes = "\n".join(f"- {k}: {v}" for k, v in sorted(per_analyst.items()))
    transcript = []
    for _ in range(max(0, max_debate_rounds)):
        prior = "\n".join(transcript) if transcript else "(none yet)"
        bull = truncate_to_word_cap(llm_call(
            "You are the bull researcher: argue the strongest honest case FOR this entry. " + style,
            f"{entry}\nAnalyst notes:\n{notes}\nDebate so far:\n{prior}",
        ), word_cap)
        transcript.append(f"bull: {bull}")
        bear = truncate_to_word_cap(llm_call(
            "You are the bear researcher: argue the strongest honest case AGAINST this entry. " + style,
            f"{entry}\nAnalyst notes:\n{notes}\nDebate so far:\n" + "\n".join(transcript),
        ), word_cap)
        transcript.append(f"bear: {bear}")

    judge_raw = llm_call(
        "You are the risk manager issuing the desk's final read on an already-open "
        "position. This is commentary only — the trade stands regardless. "
        "Give a verdict (bullish, bearish or mixed) and the rationale for it. " + style,
        f"{entry}\nAnalyst notes:\n{notes}\nDebate:\n"
        + ("\n".join(transcript) if transcript else "(debate skipped)"),
        schema=JUDGE_SCHEMA,
    )
    verdict, rationale = parse_judge_output(judge_raw, word_cap)

    return {
        "verdict": verdict,
        "rationale": rationale,
        "per_analyst": per_analyst,
        "model": ctx.get("model"),
    }


def main():
    if "--probe-only" in sys.argv[1:]:
        print(json.dumps({"status": "ok"}))
        return 0
    usage = new_usage()
    try:
        ctx = json.loads(sys.stdin.read())
        if not isinstance(ctx, dict):
            raise ValueError("stdin payload must be a JSON object")
        model = ctx.get("model") or DEFAULT_MODEL
        word_cap = int(ctx.get("word_cap") or DEFAULT_WORD_CAP)
        rounds = ctx.get("max_debate_rounds")
        rounds = DEFAULT_MAX_DEBATE_ROUNDS if rounds is None else int(rounds)
        llm_call = build_entry_call(model, usage)
        market = gather_market_context(ctx)
        out = run_pipeline(ctx, market, llm_call, max_debate_rounds=rounds, word_cap=word_cap)
        refuse_key_echo(out["rationale"])
        out["usage"] = dict(usage)
        print(json.dumps(out))
        return 0
    except Exception as e:
        print(json.dumps({"error": redact_secrets(f"{type(e).__name__}: {e}"), "usage": dict(usage)}))
        return 1


if __name__ == "__main__":
    sys.exit(main())
