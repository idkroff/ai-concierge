#!/bin/bash
set -euo pipefail
# One-node K3s. No external API or ingress controller is required.
version='v1.37.3+k3s1'
if [[ -x /usr/local/bin/k3s ]]; then
    /usr/local/bin/k3s --version | grep -F "$version"
else
    work=$(mktemp -d)
    cd "$work"
    url="https://github.com/k3s-io/k3s/releases/download/${version/+/%2B}"
    for asset in k3s sha256sum-amd64.txt; do
        curl --retry 4 --retry-all-errors --max-time 180 --fail --silent --show-error --location "$url/$asset" -o "$asset"
    done
    awk '$2=="k3s"{print}' sha256sum-amd64.txt | sha256sum -c -
    install -m 0755 k3s /usr/local/bin/k3s
    cd /
    rm -f "$work/k3s" "$work/sha256sum-amd64.txt"
    rmdir "$work"
fi
install -m 0700 -d /etc/rancher/k3s
cat >/etc/rancher/k3s/config.yaml <<'YAML'
disable:
  - traefik
  - servicelb
  - metrics-server
write-kubeconfig-mode: "0600"
secrets-encryption: true
kubelet-arg:
  - "image-gc-high-threshold=75"
  - "image-gc-low-threshold=60"
  - "container-log-max-size=5Mi"
  - "container-log-max-files=2"
YAML
cat >/etc/systemd/system/k3s.service <<'UNIT'
[Unit]
Description=K3s single node
After=network-online.target
Wants=network-online.target
[Service]
Type=notify
ExecStartPre=-/sbin/modprobe overlay
ExecStartPre=-/sbin/modprobe br_netfilter
ExecStart=/usr/local/bin/k3s server
KillMode=process
Delegate=yes
LimitNOFILE=1048576
LimitNPROC=infinity
LimitCORE=0
TasksMax=infinity
Restart=always
RestartSec=5
TimeoutStartSec=180
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now k3s
for _ in {1..60}; do
    if k3s kubectl get nodes -o name | grep '^node/' >/dev/null; then break; fi
    sleep 2
done
k3s kubectl wait node --all --for=condition=Ready --timeout=180s
k3s kubectl get nodes
df -h /
install -d -m 0700 -o 10001 -g 10001 /var/lib/concierge/caller /var/lib/concierge/bot
install -d -m 0755 /opt/concierge/prompts
k3s kubectl create namespace concierge --dry-run=client -o yaml | k3s kubectl apply -f -
