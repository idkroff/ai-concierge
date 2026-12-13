#!/bin/sh
# Check both configurations without running Asterisk or loading deployment values.
set -eu
cd "$(dirname "$0")"
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cp asterisk/*.template asterisk/local-test.conf "$dir"
sed 's|^cd /etc/asterisk$|cd "$TEST_DIR"|' docker-entrypoint.sh > "$dir/check.sh"
run() {
    env -i PATH="$PATH" TEST_DIR="$dir" AMI_PASSWORD=11111111111111111111111111111111 "$@" sh "$dir/check.sh" true
}
run
grep -q '127.0.0.1:5070' "$dir/pjsip.conf"
if grep -Eq 'registration|5060|zvonok' "$dir/pjsip.conf"; then exit 1; fi
run SIP_ENABLED=true SIP_USER=12345 SIP_PASS=test+pass SIP_DOMAIN=example.invalid PUBLIC_IP=192.0.2.1
grep -q 'external_media_address=192.0.2.1' "$dir/pjsip.conf"
grep -q 'server_uri=sip:example.invalid:5060' "$dir/pjsip.conf"
if run SIP_ENABLED=true SIP_USER=12345 SIP_PASS="bad
password" SIP_DOMAIN=example.invalid PUBLIC_IP=192.0.2.1 2>/dev/null; then exit 1; fi
if run SIP_PROBE_ENABLED=true 2>/dev/null; then exit 1; fi
run SIP_ENABLED=true SIP_USER=11111111111111 SIP_PASS=test+pass SIP_DOMAIN=example.invalid PUBLIC_IP=192.0.2.1 SIP_PROBE_ENABLED=true SIP_PROBE_USER=22222222222222 SIP_PROBE_PASS=testpass
grep -q '^contact_user=202$' "$dir/pjsip.conf"
grep -q '^endpoint=probe-in$' "$dir/pjsip.conf"
grep -Fq '201|11111111111111' "$dir/probe-extensions.conf"
run
test ! -s "$dir/probe-extensions.conf"
