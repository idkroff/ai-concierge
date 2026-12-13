FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
RUN apk upgrade --no-cache && apk add --no-cache asterisk asterisk-sample-config asterisk-sounds-en gettext \
    && addgroup -g 10002 voice && adduser -S -D -H -u 10002 -G voice voice \
    && mkdir -p /var/run/asterisk /var/log/asterisk /var/spool/asterisk /var/lib/asterisk/moh /var/lib/asterisk/keys \
    && chown -R voice:voice /var/cache/asterisk /etc/asterisk /var/run/asterisk /var/log/asterisk /var/spool/asterisk /var/lib/asterisk \
    && printf '%s\n' 'noload = chan_iax2.so' 'noload = chan_unistim.so' 'noload = chan_console.so' 'noload = cdr_csv.so' 'noload = cdr_sqlite3_custom.so' 'noload = cel_sqlite3_custom.so' 'noload = res_http_media_cache.so' >> /etc/asterisk/modules.conf \
    && test -f /usr/share/asterisk/sounds/en/hello-world.gsm \
    && test -f /usr/lib/asterisk/modules/app_audiosocket.so \
    && test -f /usr/lib/asterisk/modules/app_talkdetect.so \
    && test -f /usr/lib/asterisk/modules/format_sln.so \
    && dd if=/dev/zero of=/usr/share/asterisk/sounds/concierge-intro.sln bs=16000 count=7 \
    && dd if=/dev/zero of=/usr/share/asterisk/sounds/concierge-turn.sln bs=16000 count=15 \
    && test -f /usr/lib/asterisk/modules/res_audiosocket.so
COPY --chown=10002:10002 asterisk/ /etc/asterisk/
COPY --chmod=755 docker-entrypoint.sh /usr/local/bin/
USER 10002:10002
EXPOSE 5060/udp 10000-10099/udp
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["asterisk","-f","-q"]
