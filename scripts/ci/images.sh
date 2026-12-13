#!/usr/bin/env bash
# Build exactly the three deployable images. No login, pull credentials or registry push.
set -euo pipefail
cd "$(dirname "$0")/../.."
sha=$(git rev-parse --verify HEAD)
[[ "$sha" =~ ^[0-9a-f]{40}$ && "${GITHUB_SHA:-$sha}" == "$sha" ]] || { echo "unexpected checkout revision" >&2; exit 1; }
tag=$sha
if [[ -n $(git status --porcelain --untracked-files=normal) ]]; then
    [[ $# -eq 0 ]] || { echo "release bundle requires a clean checkout" >&2; exit 1; }
    tag="local-$sha"
fi
images=()
build() {
    local name="concierge/$1:$tag" context=$2 user=$3 config
    docker buildx build --platform linux/amd64 --provenance=false --load \
        --label "org.opencontainers.image.revision=$sha" --tag "$name" "$context"
    config=$(docker image inspect --format '{{.Os}}/{{.Architecture}} {{.Config.User}} {{index .Config.Labels "org.opencontainers.image.revision"}}' "$name")
    [[ "$config" == "linux/amd64 $user $sha" ]] || { echo "unexpected image metadata: $name" >&2; exit 1; }
    images+=("$name")
}

build tg-bot tg_bot 10001:10001
build asterisk caller_service/config 10002:10002
build voice-agent caller_service 10001:10001

if [[ $# -eq 1 ]]; then
    dir=$1
    mkdir "$dir"
    bundle="concierge-$sha-linux-amd64.tar.gz"
    docker image save "${images[@]}" | gzip -n > "$dir/$bundle"
    python3 scripts/ci/check_bundle.py "$dir/$bundle" "$sha"
    (cd "$dir" && sha256sum "$bundle" > "$bundle.sha256" && sha256sum --check "$bundle.sha256")
elif [[ $# -ne 0 ]]; then
    echo "usage: scripts/ci/images.sh [new-bundle-directory]" >&2
    exit 2
fi
