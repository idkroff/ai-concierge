"""Render secrets to a pipe to kubectl. Never print them to a terminal."""
import base64
import json
import os
import pathlib
import re
import sys


def validate(config):
    if not isinstance(config, dict) or set(config) != {"bot-config", "telephony", "voice-config"}:
        sys.exit("Expected three named service secrets")
    for entries in config.values():
        if not isinstance(entries, dict) or any(
            not re.fullmatch(r"[a-zA-Z_][a-zA-Z0-9_]*", key) or
            not isinstance(value, str) or "\0" in value
            for key, value in entries.items()
        ):
            sys.exit("Expected environment variable names and string values")
    bot, voice, pbx = (config[k] for k in ("bot-config", "voice-config", "telephony"))
    public = bot.get("BOT_PUBLIC", "")
    private = bool(bot.get("BOT_ACCESS_CODE") or bot.get("BOT_ALLOWED_USERS"))
    if public not in ("", "false", "true") or (public == "true") == private:
        sys.exit("Choose either BOT_PUBLIC=true or a private access policy")
    if bot.get("BOT_ACCESS_CODE") and not re.fullmatch(r"[a-zA-Z0-9_-]{1,64}", bot["BOT_ACCESS_CODE"]):
        sys.exit("Invalid BOT_ACCESS_CODE")
    if bot.get("BOT_ALLOWED_USERS"):
        for item in bot["BOT_ALLOWED_USERS"].split(","):
            item = item.strip()
            if not re.fullmatch(r"\+?[0-9]+", item) or not 0 < int(item) < 2**63:
                sys.exit("Invalid BOT_ALLOWED_USERS")
    token = voice.get("CALLER_AUTH_TOKEN", "")
    if len(token.encode()) < 32 or not token.strip() or bot.get("CALLER_AUTH_TOKEN") != token:
        sys.exit("Mismatched or missing caller authentication")
    ami = voice.get("AMI_PASSWORD", "")
    if not re.fullmatch(r"[a-fA-F0-9]{32,128}", ami) or pbx.get("AMI_PASSWORD") != ami:
        sys.exit("Verify AMI authentication")
    for key in ("SIP_ENABLED", "SIP_PROBE_ENABLED"):
        if voice.get(key) != pbx.get(key) or voice.get(key, "false") not in ("true", "false"):
            sys.exit(f"Inconsistent or invalid {key}")
    sip = voice.get("SIP_ENABLED") == "true"
    probe = voice.get("SIP_PROBE_ENABLED") == "true"
    if probe and not sip:
        sys.exit("Probe requires an enabled SIP trunk")
    if sip:
        for key in ("SIP_USER", "SIP_PASS", "SIP_DOMAIN", "PUBLIC_IP"):
            if not pbx.get(key, "").strip():
                sys.exit(f"Missing required {key}")
    if probe and (not pbx.get("SIP_PROBE_PASS", "").strip() or
                  not re.fullmatch(r"[0-9]{14}", pbx.get("SIP_PROBE_USER", "")) or
                  not re.fullmatch(r"[0-9]{14}", pbx["SIP_USER"]) or
                  pbx["SIP_PROBE_USER"] == pbx["SIP_USER"]):
        sys.exit("Verify the two separate SIP accounts")

    # Match the caller's FromEnv and Reserve rules. An empty string denies
    # all calls. A wildcard never turns on the optional probe by itself.
    numbers = voice.get("CALL_ALLOWED_NUMBERS")
    if numbers is None or (not sip and numbers not in ("", "70000000000")):
        sys.exit("Invalid destination policy for the selected SIP mode")
    if numbers not in ("", "*"):
        for number in numbers.split(","):
            if number == "70000000000" or (probe and number == "70000000001"):
                continue
            if not re.fullmatch(r"7[3489][0-9]{9}", number):
                sys.exit("Invalid or disabled call destination")


def main():
    if sys.stdout.isatty():
        sys.exit("Pipe directly to kubectl apply --server-side -f -")
    path = pathlib.Path(os.environ.get("CONCIERGE_RUNTIME", ".local/concierge/runtime.json"))
    if path.stat().st_mode & 0o077:
        sys.exit("Runtime must be private (chmod 600)")
    config = json.loads(path.read_text(encoding="utf-8"))
    validate(config)
    items = []
    for name, entries in config.items():
        data = {k: base64.b64encode(v.encode()).decode("ascii") for k, v in entries.items()}
        items.append({"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
                      "metadata": {"name": name, "namespace": "concierge"}, "data": data})
    json.dump({"apiVersion": "v1", "kind": "List", "items": items}, sys.stdout)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError):
        sys.exit("Cannot read or encode pilot configuration")
