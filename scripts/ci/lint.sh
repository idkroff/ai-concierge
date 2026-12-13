#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Keep downloads outside the repository and verify before executing either tool.
case "$(uname -s)-$(uname -m)" in
    Linux-x86_64)
        action_target=linux_amd64
        action_hash=8aca8db96f1b94770f1b0d72b6dddcb1ebb8123cb3712530b08cc387b349a3d8
        shell_target=linux.x86_64
        shell_hash=11b3672390576d2dc9d7172d52d51a90f917100b07e0f840a1a96bcc6bc9294e ;;
    Darwin-arm64)
        action_target=darwin_arm64
        action_hash=aba9ced2dee8d27fecca3dc7feb1a7f9a52caefa1eb46f3271ea66b6e0e6953f
        shell_target=darwin.aarch64
        shell_hash=c014f7e5f766d68c9ce6f2cd322f8c2b7e531dc7ad7f008b30ec76b6d606a307 ;;
    *) echo "Use Linux x86_64 or macOS arm64" >&2; exit 1 ;;
esac
fetch() {
    curl --proto '=https' --proto-redir '=https' --retry 3 --max-time 120 -fsSL "$1" -o "$work/tool.tgz"
    printf '%s  %s\n' "$2" "$work/tool.tgz" | sha256sum --check -
    tar -xzf "$work/tool.tgz" -C "$work" "$3"
}
fetch "https://github.com/rhysd/actionlint/releases/download/v1.7.12/actionlint_1.7.12_$action_target.tar.gz" "$action_hash" actionlint
fetch "https://github.com/koalaman/shellcheck/releases/download/v0.12.0/shellcheck-v0.12.0.$shell_target.tar.gz" "$shell_hash" shellcheck-v0.12.0/shellcheck
sc="$work/shellcheck-v0.12.0/shellcheck"
"$work/actionlint" -shellcheck "$sc" .github/workflows/ci.yml
"$sc" --severity=warning scripts/ci/*.sh caller_service/config/*.sh infra/pilot/*.sh
python3 -B scripts/ci/check_inputs.py
