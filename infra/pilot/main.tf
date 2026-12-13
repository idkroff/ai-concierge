terraform {
  required_version = ">= 1.5"
  required_providers {
    yandex = {
      source  = "yandex-cloud/yandex"
      version = "0.191.0"
    }
  }
}

# Authentication comes from YC_TOKEN. Never pass application credentials through Terraform.
provider "yandex" {
  cloud_id  = var.cloud_id
  folder_id = var.vm_folder_id
  zone      = "ru-central1-d"
}

variable "cloud_id" { type = string }
variable "vm_folder_id" { type = string }
variable "subnet_id" { type = string }
variable "address_id" { type = string }
variable "image_id" { type = string }
variable "ssh_public_key" { type = string }
variable "enable_release_endpoint" {
  type    = bool
  default = false
}
variable "admin_cidr" {
  type = string
  validation {
    condition     = can(cidrnetmask(var.admin_cidr)) && endswith(var.admin_cidr, "/32")
    error_message = "Use one IPv4 administrator address."
  }
}
variable "sip_cidrs" {
  type = list(string)
  validation {
    condition     = alltrue([for cidr in var.sip_cidrs : can(cidrnetmask(cidr)) && tonumber(split("/", cidr)[1]) >= 24])
    error_message = "Only operator addresses or specific subnets are allowed."
  }
}

data "yandex_vpc_subnet" "existing" {
  subnet_id = var.subnet_id
}
data "yandex_vpc_address" "pilot" {
  address_id = var.address_id
}

# Use an isolated folder so legacy editor roles on the old project don't grant YDB access.
resource "yandex_resourcemanager_folder" "memory" {
  cloud_id = var.cloud_id
  name     = "concierge-memory"
  lifecycle { prevent_destroy = true }
}
resource "yandex_iam_service_account" "bot" {
  folder_id = yandex_resourcemanager_folder.memory.id
  name      = "concierge-memory-bot"
}
resource "yandex_iam_service_account" "operator" {
  folder_id = yandex_resourcemanager_folder.memory.id
  name      = "concierge-operator"
}
resource "yandex_resourcemanager_folder_iam_member" "operator" {
  folder_id = yandex_resourcemanager_folder.memory.id
  role      = "auditor"
  member    = "serviceAccount:${yandex_iam_service_account.operator.id}"
}
resource "yandex_ydb_database_serverless" "memory" {
  folder_id           = yandex_resourcemanager_folder.memory.id
  location_id         = "ru-central1"
  name                = "concierge-memory"
  deletion_protection = true
  serverless_database {
    enable_throttling_rcu_limit = true
    throttling_rcu_limit        = 500
    provisioned_rcu_limit       = 0
    storage_size_limit          = 1 # Terraform provider expects GiB
  }
  # Serverless uses platform encryption at rest. There is no per-database KMS switch.
  lifecycle { prevent_destroy = true }
}
resource "yandex_ydb_database_iam_binding" "writer" {
  database_id = yandex_ydb_database_serverless.memory.id
  role        = "ydb.editor"
  members     = ["serviceAccount:${yandex_iam_service_account.bot.id}"]
}

resource "yandex_vpc_security_group" "pilot" {
  name       = "concierge-pilot"
  network_id = data.yandex_vpc_subnet.existing.network_id
  ingress {
    protocol       = "TCP"
    port           = 22
    v4_cidr_blocks = [var.admin_cidr]
    description    = "Operator SSH"
  }
  # A separate sshd accepts one key and one forced deployment command.
  # Keep the operator's regular SSH daemon restricted to the admin /32.
  dynamic "ingress" {
    for_each = var.enable_release_endpoint ? [2222] : []
    content {
      description    = "GitHub Actions release receiver"
      protocol       = "TCP"
      port           = ingress.value
      v4_cidr_blocks = ["0.0.0.0/0"]
    }
  }
  dynamic "ingress" {
    for_each = length(var.sip_cidrs) == 0 ? [] : [[5060, 5060], [10000, 10099]]
    content {
      protocol       = "UDP"
      port           = ingress.value[0] == ingress.value[1] ? ingress.value[0] : null
      from_port      = ingress.value[0] == ingress.value[1] ? null : ingress.value[0]
      to_port        = ingress.value[0] == ingress.value[1] ? null : ingress.value[1]
      v4_cidr_blocks = var.sip_cidrs
    }
  }
  egress {
    protocol       = "ANY"
    v4_cidr_blocks = ["0.0.0.0/0"]
  }
}

resource "yandex_compute_instance" "pilot" {
  name               = "concierge-pilot"
  platform_id        = "standard-v3"
  zone               = data.yandex_vpc_subnet.existing.zone
  service_account_id = yandex_iam_service_account.bot.id
  resources {
    cores         = 2
    core_fraction = 20
    memory        = 4
  }
  scheduling_policy { preemptible = false }
  boot_disk {
    auto_delete = true
    initialize_params {
      image_id = var.image_id
      type     = "network-ssd"
      size     = 10
    }
  }
  network_interface {
    subnet_id          = data.yandex_vpc_subnet.existing.id
    security_group_ids = [yandex_vpc_security_group.pilot.id]
    nat                = true
    nat_ip_address     = data.yandex_vpc_address.pilot.external_ipv4_address[0].address
  }
  metadata = {
    "ssh-keys" = "ubuntu:${trimspace(var.ssh_public_key)}"
    "user-data" = join("\n", ["#cloud-config", yamlencode({
      users = [{
        name                = "concierge"
        shell               = "/bin/bash"
        sudo                = "ALL=(ALL) NOPASSWD:ALL"
        lock_passwd         = true
        ssh_authorized_keys = [trimspace(var.ssh_public_key)]
      }]
      ssh_pwauth   = false
      disable_root = true
    })])
  }
  lifecycle {
    prevent_destroy = true
    precondition {
      condition     = data.yandex_vpc_address.pilot.reserved && data.yandex_vpc_address.pilot.external_ipv4_address[0].zone_id == data.yandex_vpc_subnet.existing.zone
      error_message = "A reserved IPv4 in the subnet zone is required."
    }
  }
}
output "ydb_dsn" {
  value     = replace(yandex_ydb_database_serverless.memory.ydb_full_endpoint, "/?database=", "")
  sensitive = true
}
output "operator_id" {
  value = yandex_iam_service_account.operator.id
}
output "vm_id" {
  value = yandex_compute_instance.pilot.id
}
output "folder_id" {
  value = yandex_resourcemanager_folder.memory.id
}
