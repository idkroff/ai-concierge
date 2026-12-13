#!/bin/bash
# SELECT-only follow-up on an isolated integration-test directory.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
state=infra/pilot/terraform.tfstate
localdir=.local/concierge
test -s "$localdir/known_hosts"
host=$(cat "$localdir/host")
vm=(ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes
    -o UserKnownHostsFile="$localdir/known_hosts" -o ConnectTimeout=12
    -i "$localdir/ssh" "concierge@$host")
(
 cd tg_bot
 CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -mod=readonly -c -ldflags="-s -w" -o ../"$localdir"/readback.test ./internal/repo/ydb
)
"${vm[@]}" 'umask 077; cat > readback.test && chmod 700 readback.test' < "$localdir/readback.test"
{
 jq -er '.outputs.ydb_dsn.value | sub("/[?]database=";"")' "$state"
 yc iam create-token --impersonate-service-account-id "$(jq -er '.outputs.operator_id.value' "$state")"
 printf '%s\n' "${YDB_TEST_RUN:-auto}"
} | "${vm[@]}" 'set -eu
read -r YDB_TEST_DSN
read -r YDB_OPERATOR_IAM_TOKEN
read -r YDB_TEST_RUN
test -n "$YDB_OPERATOR_IAM_TOKEN"
export YDB_TEST_DSN YDB_OPERATOR_IAM_TOKEN YDB_TEST_RUN
YDB_TEST_AUTH=metadata ./readback.test -test.timeout=2m -test.v -test.count=1 -test.run="^TestYDB(Readback|OperatorDenied)$"'
