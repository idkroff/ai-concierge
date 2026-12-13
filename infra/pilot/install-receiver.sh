#!/usr/bin/env bash
# Run as root on the pilot node from a trusted copy of this directory.
# Arguments: dedicated public key and the signed-off CI bundle validator.
set -euo pipefail
umask 077
pub=${1:?missing deployment public key}
validator=${2:?missing bundle validator}
[[ $EUID -eq 0 && -r $pub && -s $validator ]]
[[ $(wc -l <"$pub") -eq 1 ]]
grep -Eq '^ssh-ed25519 [A-Za-z0-9+/=]+( [a-z0-9-]+)?$' "$pub"
ssh-keygen -lf "$pub" >/dev/null
if ! id ship >/dev/null 2>&1; then
    useradd --system --no-create-home --home-dir /var/empty/concierge --shell /bin/sh ship
fi
[[ $(getent passwd ship | cut -d: -f6) == /var/empty/concierge ]]
install -d -m 755 -o root -g root /var/empty/concierge /etc/concierge
install -m 0755 -o root -g root receive.sh /usr/local/sbin/concierge-receive
install -m 0644 -o root -g root "$validator" /etc/concierge/check_bundle.py
install -m 0644 -o root -g root bot.yaml voice.yaml /etc/concierge/
printf 'restrict %s\n' "$(cat "$pub")" > /etc/concierge/authorized_keys
chmod 0644 /etc/concierge/authorized_keys
echo 'ship ALL=(root) NOPASSWD: /usr/local/sbin/concierge-receive ""' > /etc/concierge/sudoers
visudo -c -f /etc/concierge/sudoers
install -m 0440 /etc/concierge/sudoers /etc/sudoers.d/concierge-release
cat >/etc/concierge/sshd_config <<'CONF'
Port 2222
AddressFamily inet
HostKey /etc/ssh/ssh_host_ed25519_key
PidFile /run/concierge-sshd.pid
UsePAM yes
AllowUsers ship
MaxAuthTries 2
MaxStartups 3:50:8
LoginGraceTime 12
PermitRootLogin no
PubkeyAuthentication yes
AuthenticationMethods publickey
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitEmptyPasswords no
AuthorizedKeysFile /etc/concierge/authorized_keys
DisableForwarding yes
PermitTTY no
PermitUserEnvironment no
PermitUserRC no
ForceCommand /usr/bin/sudo -n /usr/local/sbin/concierge-receive
CONF
/usr/sbin/sshd -t -f /etc/concierge/sshd_config
cat >/etc/systemd/system/concierge-sshd.service <<'UNIT'
[Unit]
Description=Restricted Concierge release receiver
After=network.target ssh.service
[Service]
Type=simple
ExecStartPre=/usr/bin/install -d -m 0755 /run/sshd
ExecStart=/usr/sbin/sshd -D -e -f /etc/concierge/sshd_config
Restart=on-failure
RestartSec=10
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable concierge-sshd
systemctl restart concierge-sshd
systemctl is-active concierge-sshd
