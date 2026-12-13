"""Render secrets to a pipe to kubectl. Never print them to a terminal."""
import base64
import json
import os
import pathlib
import sys


def main():
    if sys.stdout.isatty():
        sys.exit("Pipe directly to kubectl apply --server-side -f -")
    path = pathlib.Path(os.environ.get("CONCIERGE_RUNTIME", ".local/concierge/runtime.json"))
    if path.stat().st_mode & 0o077:
        sys.exit("Runtime must be private (chmod 600)")
    config = json.loads(path.read_text())
    if set(config) != {"bot-config", "telephony", "voice-config"}:
        sys.exit("Expected three named service secrets")
    bot, voice, pbx = (config[k] for k in ("bot-config", "voice-config", "telephony"))
    if not bot.get("BOT_ACCESS_CODE") and not bot.get("BOT_ALLOWED_USERS"):
        sys.exit("The pilot needs an explicit access policy")
    if len(voice.get("CALLER_AUTH_TOKEN", "")) < 32 or bot["CALLER_AUTH_TOKEN"] != voice["CALLER_AUTH_TOKEN"]:
        sys.exit("Mismatched or missing caller authentication")
    if voice["AMI_PASSWORD"] != pbx["AMI_PASSWORD"] or voice.get("CALL_ALLOWED_NUMBERS") in (None, "*"):
        sys.exit("Verify AMI authentication and explicit call allowlist")
    if any(voice.get(key) != pbx.get(key) for key in ("SIP_ENABLED", "SIP_PROBE_ENABLED")):
        sys.exit("Inconsistent SIP mode")
    items = []
    for name, entries in config.items():
        data = {k: base64.b64encode(v.encode()).decode("ascii") for k, v in entries.items()}
        items.append({"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
                      "metadata": {"name": name, "namespace": "concierge"}, "data": data})
    json.dump({"apiVersion": "v1", "kind": "List", "items": items}, sys.stdout)


if __name__ == "__main__":
    main()
