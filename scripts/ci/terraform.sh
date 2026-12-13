#!/usr/bin/env bash
# Test only the pilot module. The temporary root never contains state, tfvars or keys.
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp infra/pilot/*.tf infra/pilot/.terraform.lock.hcl "$work/"
cat > "$work/ci.tfrc" <<'HCL'
provider_installation {
  network_mirror {
    url = "https://terraform-mirror.yandexcloud.net/"
    include = ["registry.terraform.io/yandex-cloud/yandex"]
  }
}
HCL
tf=(env -i "PATH=$PATH" "HOME=$work" "TF_CLI_CONFIG_FILE=$work/ci.tfrc" TF_IN_AUTOMATION=1 CHECKPOINT_DISABLE=1 terraform "-chdir=$work")
"${tf[@]}" fmt -check -diff
"${tf[@]}" init -input=false -backend=false -lockfile=readonly
cmp infra/pilot/.terraform.lock.hcl "$work/.terraform.lock.hcl"
"${tf[@]}" validate -no-color
