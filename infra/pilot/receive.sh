#!/usr/bin/env bash
# Installed by the operator. All Kubernetes manifests and executable paths are
# local and root-owned. The runner provides only a checked bundle of three images.
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
umask 077
cd /etc/concierge
exec 8>/run/lock/concierge-release
flock -n 8 || { echo "Another rollout is active" >&2; exit 1; }
read -rt 10 -n 106 sha checksum
[[ $sha =~ ^[0-9a-f]{40}$ && $checksum =~ ^[0-9a-f]{64}$ ]]
work=$(mktemp -d)
trap 'rm -f "$work/bundle.tar.gz"; rmdir "$work"' EXIT
timeout 240 head -c 157286401 >"$work/bundle.tar.gz"
(( $(stat -c%s "$work/bundle.tar.gz") <= 157286400 ))
printf '%s  %s\n' "$checksum" "$work/bundle.tar.gz" | sha256sum --check --status
python3 -I /etc/concierge/check_bundle.py "$work/bundle.tar.gz" "$sha"
kube() { k3s kubectl -n concierge "$@"; }
# Keep database credentials out of rollout output.
for secret in telephony voice-config bot-config; do kube get secret "$secret" -o name >/dev/null; done
if kube get deploy voice >/dev/null 2>&1; then
    kube exec deploy/voice -c asterisk -- asterisk -rx 'core show channels count' | grep '^0 active channels' >/dev/null || {
        echo 'PBX busy or unavailable. No rollout attempted.' >&2; exit 1;
    }
fi
gzip -dc "$work/bundle.tar.gz" | k3s ctr images import - >/dev/null
for image in asterisk voice-agent tg-bot; do
    k3s crictl inspecti "docker.io/concierge/$image:$sha" >/dev/null
done
# Only roll back deployments modified by this release. Never touch data or volumes.
changed=()
rollback() {
    trap - ERR
    set +e
    echo "Rollout failed. Restoring previous images." >&2
    for target in "${changed[@]}"; do
        kube rollout undo "deployment/$target" && kube rollout status "deployment/$target" --timeout=150s
    done
    exit 1
}
trap rollback ERR
for target in voice tg-bot; do
    manifest=voice.yaml
    if [[ $target == tg-bot ]]; then manifest=bot.yaml; fi
    result=$(sed "s/:pilot$/:$sha/" "$manifest" | kube apply -f -)
    if [[ $result == *configured ]]; then changed+=("$target"); fi
    kube rollout status "deployment/$target" --timeout=170s
    kube get deployment "$target" -o jsonpath='{.spec.template.spec.containers[*].image}' | grep -F ":$sha" >/dev/null
    if [[ $target == voice ]]; then
        curl --fail --silent --max-time 5 http://127.0.0.1:8080/ready >/dev/null
    else
        kube logs deploy/tg-bot --tail=20 | grep 'bot ready' >/dev/null
    fi
done
trap - ERR
printf 'Deployment ready: %s\n' "$sha"
