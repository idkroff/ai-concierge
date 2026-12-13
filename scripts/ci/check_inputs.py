"""Static checks. Do not print file contents, even on failure."""
from pathlib import Path
import re
import subprocess


def check():
    for context in ("tg_bot", "caller_service", "caller_service/config"):
        directory = Path(context)
        dockerfile = (directory / "Dockerfile").read_text()
        bases = [s for s in dockerfile.splitlines() if s.upper().startswith("FROM ")]
        if not bases or any(not re.search(r"@sha256:[a-f0-9]{64}(?: |$)", s) for s in bases):
            raise SystemExit(f"{context}: every base image needs a digest")
        if (directory / ".dockerignore").read_text().splitlines()[0] != "**":
            raise SystemExit(f"{context}: require a deny-by-default build context")
        if re.search(r"(?im)^(?:ARG|ENV) [^= ]*(?:TOKEN|KEY|SECRET|PASS|AUTH)", dockerfile):
            raise SystemExit(f"{context}: credentials do not belong in image metadata")
    files = subprocess.check_output(["git", "ls-files", "-z"]).decode().split("\0")
    for filename in files:
        p = Path(filename)
        if p.name == ".env.example":
            continue
        if p.parts[:1] == (".local",) or re.fullmatch(
            r"\.env(?:\..*)?|.*\.(?:pem|p12|key|tfstate(?:\..*)?|tfvars(?:\.json)?|tfplan)", p.name, re.I
        ):
            raise SystemExit(f"unexpected tracked credential or state file: {filename}")


if __name__ == "__main__":
    check()
