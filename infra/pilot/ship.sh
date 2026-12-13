#!/usr/bin/env bash
# Called only by the protected GitHub environment. No general login on this key.
set -euo pipefail
umask 077
bundle=${1:?missing bundle}
sha=${2:?missing revision}
[[ $sha =~ ^[0-9a-f]{40}$ && -f $bundle && -s $bundle ]]
[[ ${DEPLOY_HOST:-} =~ ^[0-9.]+$ && -n ${DEPLOY_KNOWN_HOSTS:-} && -n ${DEPLOY_SSH_KEY:-} ]]
tmp=$(mktemp -d)
trap 'rm -f "$tmp/key" "$tmp/hosts"; rmdir "$tmp"' EXIT
printf '%s\n' "$DEPLOY_SSH_KEY" >"$tmp/key"
printf '%s\n' "$DEPLOY_KNOWN_HOSTS" >"$tmp/hosts"
unset DEPLOY_SSH_KEY DEPLOY_KNOWN_HOSTS
hash=$(sha256sum "$bundle" | cut -d' ' -f1)
{
    printf '%s %s\n' "$sha" "$hash"
    cat "$bundle"
} | ssh -T -F /dev/null -p 2222 -o BatchMode=yes -o ConnectTimeout=20 \
    -o ServerAliveInterval=20 -o ServerAliveCountMax=4 -o IdentitiesOnly=yes \
    -o StrictHostKeyChecking=yes -o UserKnownHostsFile="$tmp/hosts" \
    -i "$tmp/key" "ship@$DEPLOY_HOST" deploy
