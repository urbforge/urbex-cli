package platform

import (
	"os"
	"strings"
)

const templateContent = `domain: example.com

{{timezone}}
git:
  forgeUrl: https://git.example.com
  org: urbex

# Public endpoints on Cloudflare (optional: leave accountId and zoneId
# empty to keep everything on the LAN). See
# docs/reference/platform-config.md in urbforge/urbex.
cloudflare:
  accountId: ""
  zoneId: ""             # the zone of "domain" above
  # name: urbex          # last label of every hostname
  # hostnames: flat      # flat: auth-urbex.example.com (any plan)
  #                      # nested: auth.urbex.example.com (needs Advanced Certificate Manager)
  # access:
  #   emails: [you@example.com]   # who may open Gitea and Komodo

proxmox:
  apiUrl: https://proxmox.example.internal:8006/api2/json
  insecure: false
  node: pve
  storagePool: local-lvm
  # Debian 13; list what your node has with: pveam list local
  lxcTemplate: local:vztmpl/debian-13-standard_13.1-2_amd64.tar.zst
  sshPublicKey: "ssh-ed25519 AAAA... you@example.com"
  vmIdBase: 9000
  # pool: urbex   # required if your API token is scoped to a resource pool
  # keyctl: true  # only with a root@pam token, if Docker needs it (see docs/reference/credentials.md)
  # Debian 13 cloud image for applications with machine: vm (see docs/reference/platform-config.md)
  # vmImage: local:import/debian-13-genericcloud-amd64.qcow2
  network:
    cidr: 192.168.1.0/24
    gateway: 192.168.1.1
    baseHostOffset: 200 # base services get .200-.204
    bridge: vmbr0
    # dnsServers: [192.168.1.1] # nameservers of the LXCs; default: the Proxmox host's

dns:
  technitiumUrl: http://urbex-technitium.example.internal:5380
  # zone: urbex.example.com # the services' internal names; default: <cloudflare.name>.<domain>
  # forwarders: [192.168.1.1] # resolve everything else; default: network.dnsServers, or the gateway

keycloak:
  baseUrl: https://auth.example.com
  platformRealm: platform

# resources:
#   komodo:
#     memory: 2Gi # Komodo's LXC; image builds get it less 768 MiB

# storage:
#   shares: # folders of the Proxmox node that applications mount by name
#     media:
#       path: /mnt/pve/nas/media

# backups: # nothing is backed up until a target is set (ADR-0036)
#   schedule: "03:00" # every day; default 03:00
#   timezone: Europe/Rome # default: the timezone above
#   proxmox: # whole machines with vzdump; needs proxmox.pool and the proxmoxBackupToken credential
#     storage: pbs # a Proxmox Backup Server datastore on another device, or a storage with the backup content
#     # machines: [platform, projects] # default both
#     # mode: snapshot # or suspend, stop; per machine in modes: {urbex-gitea: stop}
#     # keep: {daily: 7, weekly: 4, monthly: 6}
#   files: # the platform's and the projects' data with restic, off the node
#     target: s3:https://s3.eu-central-003.backblazeb2.com/my-bucket/urbex # needs backupS3AccessKeyId and backupS3SecretAccessKey
#     # target: share:media/urbex-backups # or a folder of one of storage.shares
#     # keep: {daily: 7, weekly: 4, monthly: 6}
`

// WriteTemplate writes a starter urbex.platform.yaml to path, to be edited
// before running urbex bootstrap again. Credentials never go in this file
// - see docs/decisions/0012-platform-config-and-credentials.md.
func WriteTemplate(path string) error {
	return os.WriteFile(path, []byte(strings.Replace(templateContent, "{{timezone}}", TimezoneLines(), 1)), 0o644)
}
