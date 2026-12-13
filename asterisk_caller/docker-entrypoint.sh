#!/bin/sh
set -eu
umask 077
case "${ARI_PASSWORD:-}" in
    *[!A-Fa-f0-9]*|'') echo "ARI_PASSWORD must be hex" >&2; exit 1 ;;
esac
[ "${#ARI_PASSWORD}" -ge 32 ] || exit 1
printf '[general]\nenabled = yes\n[goari]\ntype = user\nread_only = no\npassword = %s\n' "$ARI_PASSWORD" > /etc/asterisk/ari.conf
chown asterisk:asterisk /etc/asterisk/ari.conf
unset ARI_PASSWORD

if [ -f /etc/asterisk/pjsip.conf.template ] && [ -n "${SIP_USER:-}" ] && [ -n "${SIP_PASS:-}" ]; then
    envsubst '${SIP_USER} ${SIP_PASS}' < /etc/asterisk/pjsip.conf.template > /etc/asterisk/pjsip.conf
    chown asterisk:asterisk /etc/asterisk/pjsip.conf
    echo "✓ pjsip.conf generated"
else
    echo "⚠ SIP_USER/SIP_PASS not set or template missing, PJSIP may be unavailable"
fi

exec asterisk -f -q -U asterisk -G asterisk
