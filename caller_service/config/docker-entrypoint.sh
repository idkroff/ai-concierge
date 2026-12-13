#!/bin/sh
set -eu
umask 077
export LC_ALL=C
check() {
    # Never echo credential values. Asterisk configuration is line-oriented.
    case "$1" in *"
"*) echo "Invalid $3" >&2; exit 1 ;; esac
    printf '%s\n' "$1" | grep -Eq "$2" || { echo "Invalid $3" >&2; exit 1; }
}
check "${AMI_PASSWORD:?}" '^[a-fA-F0-9]{32,128}$' AMI_PASSWORD
cd /etc/asterisk
envsubst '${AMI_PASSWORD}' < manager.conf.template > manager.conf
case "${SIP_ENABLED:-false}" in
true)
check "${PUBLIC_IP:?}" '^([0-9]{1,3}\.){3}[0-9]{1,3}$' PUBLIC_IP
check "${SIP_DOMAIN:?}" '^[a-zA-Z0-9][a-zA-Z0-9.-]{1,252}$' SIP_DOMAIN
check "${SIP_USER:?}" '^[a-zA-Z0-9._+-]{1,128}$' SIP_USER
check "${SIP_PASS:?}" '^[a-zA-Z0-9!@#$%&*+./:=?_~^-]{1,255}$' SIP_PASS
envsubst '${SIP_USER} ${SIP_PASS} ${SIP_DOMAIN} ${PUBLIC_IP}' < pjsip.conf.template > pjsip.conf
    ;;
false)
    # No public transport, carrier endpoint or registration.
    cp local-test.conf pjsip.conf
    ;;
*) echo "Invalid SIP_ENABLED" >&2; exit 1 ;;
esac
: > probe-extensions.conf
case "${SIP_PROBE_ENABLED:-false}" in
true)
    [ "${SIP_ENABLED:-false}" = true ] || { echo "SIP probe needs SIP_ENABLED" >&2; exit 1; }
    check "$SIP_USER" '^[0-9]{14}$' SIP_USER
    check "${SIP_PROBE_USER:?}" '^[0-9]{14}$' SIP_PROBE_USER
    check "${SIP_PROBE_PASS:?}" '^[a-zA-Z0-9!@#$%&*+./:=?_~^-]{1,255}$' SIP_PROBE_PASS
    [ "$SIP_USER" != "$SIP_PROBE_USER" ] || { echo "Separate SIP accounts required" >&2; exit 1; }
    envsubst '${SIP_USER} ${SIP_PROBE_USER} ${SIP_PROBE_PASS} ${SIP_DOMAIN}' < probe-pjsip.conf.template >> pjsip.conf
    envsubst '${SIP_USER}' < probe-extensions.conf.template > probe-extensions.conf
    ;;
false) ;;
*) echo "Invalid SIP_PROBE_ENABLED" >&2; exit 1 ;;
esac
chmod 600 manager.conf pjsip.conf probe-extensions.conf
unset SIP_PASS SIP_PROBE_PASS AMI_PASSWORD
exec "$@"
