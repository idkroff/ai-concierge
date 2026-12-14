"""Black-box checks with synthetic input only. Never import secrets.py as secrets."""
import base64
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


RENDERER = Path(__file__).resolve().parents[2] / "infra" / "pilot" / "secrets.py"
LOCAL, PROBE, DOMESTIC = "70000000000", "70000000001", "79000000000"
CANARY = "synthetic-private-value"


def fixture(numbers="*", *, sip=True, probe=True):
    shared = {"SIP_ENABLED": str(sip).lower(), "SIP_PROBE_ENABLED": str(probe).lower(),
              "AMI_PASSWORD": "A1" * 16}
    auth = CANARY * 2
    pbx = dict(shared)
    if sip:
        pbx.update(SIP_USER="1" * 14, SIP_PASS=CANARY, SIP_DOMAIN="sip.example.invalid", PUBLIC_IP="192.0.2.1")
    if probe:
        pbx.update(SIP_PROBE_USER="2" * 14, SIP_PROBE_PASS=CANARY)
    return {
        "telephony": pbx,
        "bot-config": {"BOT_TOKEN": CANARY, "YDB_DSN": "grpcs://db.invalid/test",
                       "YC_API_KEY": CANARY, "YC_FOLDER_ID": "test", "CALLER_AUTH_TOKEN": auth,
                       "BOT_ALLOWED_USERS": "101, 102"},
        "voice-config": {**shared, "API_KEY": CANARY, "FOLDER": "test",
                         "CALLER_AUTH_TOKEN": auth, "CALL_ALLOWED_NUMBERS": numbers},
    }


class PilotSecretsTest(unittest.TestCase):
    def render(self, config, *, mode=0o600):
        with tempfile.TemporaryDirectory() as work:
            runtime = Path(work) / "fixture.json"
            runtime.write_text(config if isinstance(config, str) else json.dumps(config), encoding="utf-8")
            runtime.chmod(mode)
            # -I avoids both PYTHONPATH and a name collision with stdlib secrets.
            return subprocess.run([sys.executable, "-I", "-B", str(RENDERER)],
                                  env={"CONCIERGE_RUNTIME": str(runtime)}, cwd=work,
                                  capture_output=True, timeout=10, check=False)

    def accepted(self, config):
        result = self.render(config)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(result.stderr)
        self.assertNotIn(CANARY.encode(), result.stdout)
        rendered = json.loads(result.stdout)
        self.assertEqual((rendered["apiVersion"], rendered["kind"]), ("v1", "List"))
        self.assertEqual(len(rendered["items"]), 3)
        decoded = {}
        for item in rendered["items"]:
            self.assertEqual((item["kind"], item["type"]), ("Secret", "Opaque"))
            self.assertEqual(item["metadata"]["namespace"], "concierge")
            decoded[item["metadata"]["name"]] = {
                k: base64.b64decode(v, validate=True).decode() for k, v in item["data"].items()
            }
        self.assertEqual(decoded, config)

    def rejected(self, config, **options):
        result = self.render(config, **options)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, b"", "invalid configuration produced partial secrets")
        self.assertTrue(result.stderr)
        self.assertNotIn(CANARY.encode(), result.stderr)
        self.assertNotIn(b"Traceback", result.stderr)

    def test_public_wildcard_and_access_conflicts(self):
        config = fixture()
        bot = config["bot-config"]
        del bot["BOT_ALLOWED_USERS"]
        self.rejected(config)
        bot["BOT_PUBLIC"] = "false"
        self.rejected(config)
        bot["BOT_PUBLIC"] = "true"
        self.accepted(config)
        for field, value in (("BOT_ACCESS_CODE", "test-code"), ("BOT_ALLOWED_USERS", "101")):
            bot[field] = value
            self.rejected(config)
            del bot[field]
        config["voice-config"]["CALL_ALLOWED_NUMBERS"] = LOCAL + "," + PROBE
        self.accepted(config)
        config["voice-config"]["CALL_ALLOWED_NUMBERS"] = "*"
        for service in ("telephony", "voice-config"):
            config[service].update(SIP_ENABLED="false", SIP_PROBE_ENABLED="false")
        self.rejected(config)

    def test_wildcard_requires_explicit_access_and_enabled_sip(self):
        self.accepted(fixture())
        invited = fixture(probe=False)
        del invited["bot-config"]["BOT_ALLOWED_USERS"]
        invited["bot-config"].update(BOT_ACCESS_CODE="test-code_v1", BOT_PUBLIC="false")
        invited["telephony"]["SIP_USER"] = "fixture-user"
        self.accepted(invited)
        self.rejected(fixture(sip=False, probe=False))
        for numbers in ("*", LOCAL, ""):
            for policy in ({"BOT_PUBLIC": "true"}, {"BOT_PUBLIC": "TRUE"}, {"BOT_ALLOWED_USERS": ""},
                           {"BOT_ALLOWED_USERS": " "}, {"BOT_ALLOWED_USERS": "0"},
                           {"BOT_ALLOWED_USERS": "7,-1"}, {"BOT_ALLOWED_USERS": "101,"},
                           {"BOT_ALLOWED_USERS": str(2**63)}, {"BOT_ACCESS_CODE": "invalid code"}):
                with self.subTest(numbers=numbers, policy=policy):
                    config = fixture(numbers)
                    config["bot-config"].update(policy)
                    self.rejected(config)

    def test_destination_modes(self):
        self.accepted(fixture(",".join((LOCAL, PROBE, DOMESTIC))))
        self.accepted(fixture(DOMESTIC, probe=False))
        for numbers in ("", LOCAL):
            config = fixture(numbers, sip=False, probe=False)
            self.accepted(config)
            for service in ("telephony", "voice-config"):
                del config[service]["SIP_ENABLED"], config[service]["SIP_PROBE_ENABLED"]
            self.accepted(config)
        self.accepted(fixture(""))
        for numbers in (DOMESTIC, PROBE, LOCAL + "," + PROBE):
            self.rejected(fixture(numbers, sip=False, probe=False))
        self.rejected(fixture(PROBE, probe=False))
        for numbers in (" ", "*,", "*," + LOCAL, LOCAL + ",", LOCAL + ", " + PROBE,
                        "+7", "70000000002", "71000000000", "7900000000０"):
            with self.subTest(numbers=numbers):
                self.rejected(fixture(numbers))

    def test_sip_consistency(self):
        self.rejected(fixture("", sip=False, probe=True))
        for flag in ("SIP_ENABLED", "SIP_PROBE_ENABLED"):
            config = fixture()
            config["telephony"][flag] = "false"
            self.rejected(config)
            for service in ("telephony", "voice-config"):
                config[service][flag] = "yes"
            self.rejected(config)
        config = fixture()
        config["telephony"]["SIP_PROBE_USER"] = config["telephony"]["SIP_USER"]
        self.rejected(config)
        for group, key in (("voice-config", "CALLER_AUTH_TOKEN"), ("telephony", "AMI_PASSWORD")):
            config = fixture()
            config[group][key] = "f" * 32
            self.rejected(config)
        for value in ("", " " * 32, "short"):
            for name, service in (("AMI_PASSWORD", "telephony"), ("CALLER_AUTH_TOKEN", "bot-config")):
                config = fixture()
                config[service][name] = config["voice-config"][name] = value
                self.rejected(config)

    def test_invalid_key_or_missing_policy(self):
        for service, key in (("voice-config", "CALL_ALLOWED_NUMBERS"),
                             ("bot-config", "CALLER_AUTH_TOKEN"), ("telephony", "AMI_PASSWORD"),
                             ("telephony", "SIP_PASS"), ("telephony", "SIP_PROBE_USER")):
            config = fixture()
            del config[service][key]
            self.rejected(config)
        config = fixture()
        config["voice-config"]["BAD NAME"] = CANARY
        self.rejected(config)
        self.rejected(fixture(), mode=0o644)


if __name__ == "__main__":
    unittest.main()
