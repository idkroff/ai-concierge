#!/usr/bin/env bash
# Environment allowlist keeps developer credentials and live-test switches out of tests.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export GOTOOLCHAIN=local GOWORK=off
go_clean=(env -i "PATH=$PATH" "HOME=$work" "GOCACHE=$(go env GOCACHE)" "GOMODCACHE=$(go env GOMODCACHE)" \
          "GOPROXY=${GOPROXY:-https://proxy.golang.org}" GOTOOLCHAIN=local GOWORK=off GOENV=off)
for module in caller_service tg_bot; do
    (
        cd "$module"
        printf '\nChecking %s\n' "$module"
        formatting=$(gofmt -l .)
        if [[ -n "$formatting" ]]; then echo "$formatting" >&2; exit 1; fi
        "${go_clean[@]}" go mod tidy -diff
        "${go_clean[@]}" go mod verify
        "${go_clean[@]}" go vet -mod=readonly ./...
        "${go_clean[@]}" go test -mod=readonly -race -count=1 -timeout 4m ./...
        if [[ "$module" == tg_bot ]]; then
            # Compile the live probes with vet but never execute any of their tests.
            "${go_clean[@]}" go vet -mod=readonly -tags=eval,pilot ./...
            "${go_clean[@]}" go test -mod=readonly -tags=eval,pilot -run '^$' ./internal/llm ./internal/bot
            # Only the loopback outage suite. No live credentials enter this process.
            "${go_clean[@]}" go test -mod=readonly -tags=pilot -race -count=1 -timeout 90s -run '^TestTC32NetworkFaults$' ./internal/bot
        fi
    )
done
sh caller_service/config/test-entrypoint.sh
python3 -B -m unittest discover -s caller_service/diagnostics/audio -v
python3 -B -m unittest discover -s docs/metrics -v
python3 -B -m unittest discover -s scripts/ci -v
