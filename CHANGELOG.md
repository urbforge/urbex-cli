# Changelog

What changed in each release of urbex-cli: the `urbex` CLI, the
`urbex-op` script and its image `ghcr.io/urbforge/urbex-op`, which are
released together. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), with **Breaking**
and **Upgrading** sections when a release needs them. While urbex is 0.x
a minor release may still change how something works: read Breaking and
Upgrading before you move to it.

The Claude Code plugin and the docs have their own changelog, in
[urbforge/urbex](https://github.com/urbforge/urbex/blob/main/CHANGELOG.md).
Every release also lists its commits, generated from their titles.

Feature and fix pull requests don't touch this file: what users see is
written here in one pull request when a release is prepared (see
`docs/development.md` in urbforge/redemptor), under the release's
version - the release workflow refuses a tag whose version has no entry
here.

## [Unreleased]

## [0.3.2] - 2026-12-19

A security release: Keycloak 26.8.3, with the fix for a login bypass
through an external identity provider (CVE-2026-127227, critical) and
seven other Keycloak vulnerabilities, some of them reachable without an
identity provider - upgrade soon. It also brings `urbex doctor`'s
Technitium check and Grafana's alert when Technitium stops answering.
Moving from 0.3.1 takes one `urbex bootstrap`: read Upgrading.

### Upgrading

From 0.3.1 (urbforge/urbex `docs/upgrading.md`, *From 0.3.1 to 0.3.2*):
upgrade the tools, then run `urbex bootstrap`. It recreates Keycloak on
26.8.3, which migrates its realms at the first start (data, realms and
users stay), and adds the Technitium alert to the observability Stack.
At that first start Keycloak may log one `ERROR ... Split-brain
detected for cluster 'ISPN'`, left by the 26.8.2 container: it can be
ignored, and later starts don't log it. Projects and environments need
nothing.

### Security

- **Keycloak 26.8.3, with the fix for a brokered-login bypass (CVE-2026-127227) and others** (#218): Keycloak 26.8.3, with the fix for a login bypass through an external identity provider (CVE-2026-127227, critical) and seven other Keycloak vulnerabilities, some of them reachable without an identity provider; still on OpenJDK 21.0.13.1. Run `urbex bootstrap` to apply it to an existing platform.

### Added

- **Check that Technitium answers, and alert in Grafana when it doesn't** (#214): `urbex doctor` checks that Technitium, every LXC's only nameserver, answers an internal and an external name. Grafana alerts when it stops answering for three minutes (*Technitium is not answering*), and the alert still reaches its channels while Technitium is down.

## [0.3.1] - 2026-12-17

Fixes: a `runtime: java` application's JVM sized on the application's
memory instead of the Proxmox node's, and `urbex bootstrap` pausing the
GitOps Procedure as `urbex apply` does, so that it no longer stops on
*Stack busy*. Moving from 0.3.0 changes nothing on the platform: read
Upgrading for the `runtime: java` applications.

### Upgrading

From 0.3.0 (urbforge/urbex `docs/upgrading.md`, *From 0.3.0 to 0.3.1*):
upgrade the tools, then run `urbex apply <env>` for each environment
with a `runtime: java` application. Its heap then follows
`resources.memory`: with the default 1 GiB it is at most 192 MiB, where
until now it was sized on the node's memory. If the application needs
more, raise `resources.memory`, or set `-Xmx` in `JAVA_TOOL_OPTIONS` in
its `config.env`. Other environments, and the platform, need nothing.

### Fixed

- **A `runtime: java` application's JVM is sized on its own memory, not the node's** (#210, #202): a `runtime: java` application's JVM now sizes its heap on the application's memory (`resources.memory`), not on the Proxmox node's, so it no longer grows past its LXC, swaps or gets OOM-killed. With the default 1 GiB the heap is at most 192 MiB: raise `resources.memory`, or set `-Xmx` in `JAVA_TOOL_OPTIONS` in `config.env`.
- **`urbex bootstrap` pauses the GitOps Procedure while it deploys, as `urbex apply` does** (#212, #211): `urbex bootstrap` pauses the `urbex-gitops` Procedure while it runs, as `urbex apply` does. An upgrade from 0.2.0 no longer stops on *Stack busy* (`urbex-keycloak`) when the Procedure deploys Keycloak meanwhile. `urbex apply` and `urbex bootstrap` also wait for a run of the Procedure already in progress before they deploy.

## [0.3.0] - 2026-12-11

Backups: every day, the platform's and the projects' machines on
Proxmox (vzdump) and their data off the node with restic, with
`urbex restore` for a machine, the platform's data or an environment's,
and `urbex bootstrap --restore` to rebuild a lost platform on a new
node. All of it is off until you configure it (`backups` in
`urbex.platform.yaml`). Also Keycloak and the `runtime: java` JRE on an
OpenJDK with the Java4Shell fix, applications that share one LXC, use a
device or join a VPN's network, and fixes that make `urbex apply` and
the reconciler steadier. Moving from 0.2.0 is in place: read Upgrading
first, then run `urbex bootstrap` and `urbex apply` for each
environment.

### Upgrading

From 0.2.0 (urbforge/urbex `docs/upgrading.md`, *From 0.2.0 to 0.3.0*):
upgrade the tools, run `urbex bootstrap`, then `urbex apply <env>` for
each environment. Nothing in the workspace, the platform config or the
manifests needs to change. What those commands do once:

- **Each platform LXC restarts once**, one at a time, for 10-20 seconds,
  during the first `urbex bootstrap`; each environment's first
  `urbex apply` does the same to its LXCs. Proxmox applies the new
  nameserver (Technitium) only when an LXC starts (#186).
- **Komodo Core is recreated**, with its telemetry agent, by the first
  `urbex bootstrap` (a new mount for the backups' metrics). The backups'
  state and metrics appear after the first backup run (#187).
- **Keycloak restarts** on 26.8.2, with its heap sized on its LXC's
  memory (#200, #204).
- **`urbex apply` pauses the `urbex-gitops` Procedure** while it deploys,
  and resumes it at the end; pushes made meanwhile are deployed then. An
  apply killed outright can leave it paused: `urbex doctor` warns, and
  the next `urbex bootstrap` or `urbex apply` resumes it (#203).
- **With the backups' file layer on** (`backups.files`), each project's
  machines with named volumes get a backup Stack; with a share target,
  `urbex apply` prints the `pct set` command to run as root on the node
  to bind the share, and every `urbex bootstrap` keeps a copy of the
  platform config and of the credentials (encrypted for the age key)
  next to the backups (#190, #194).

### Security

- **Java4Shell (CVE-2026-114938) fixed, not only mitigated** (#204):
  Keycloak 26.8.2 and the `runtime: java` JRE run OpenJDK 21.0.13.1,
  which has the fix; the `-XX:-UseBASE64Intrinsics` mitigation stays on.
  Run `urbex bootstrap` to apply it to Keycloak; a `runtime: java`
  service gets it with its next build (a push to `main` for staging,
  then a release for production).

### Added

- **Backups on Proxmox, every day** (#167): with `backups.proxmox.storage`
  and the `proxmoxBackupToken` credential, the platform's and the
  projects' machines are backed up with vzdump to a PBS or any backup
  storage, their databases dumped first, with retention.
- **The backups' file layer** (#177, #190): with `backups.files.target`
  (an S3-compatible bucket or a share of the node), restic copies the
  forge's, Komodo's and Keycloak's data, and each environment's named
  volumes and PostgreSQL databases (as dumps), off the node, encrypted
  with the backup password. `backup: false` keeps a volume out,
  `backup.before` runs a command in the application's container first.
- **Restore**: `urbex restore <env|platform> --machine <name> --from proxmox`
  puts a whole machine back from its vzdump backup, onto the same VMID
  (#169); `urbex restore platform` puts the forge's, Komodo's and
  Keycloak's data back from the file layer (#183); `urbex restore <env>
  [--app <name>] [--at <time>]` puts an environment's data back (#190).
- **Rebuild a lost platform** (#194): after a full loss,
  `urbex bootstrap --restore --config <folder>` rebuilds the platform on
  a new node from the copy of its configuration and credentials kept
  next to the backups; `urbex bootstrap --config <folder>` takes over
  machines restored whole from a PBS.
- **The backups' state** (#187): each machine's last backup per layer in
  `urbex status`, `urbex doctor` and Grafana, with alerts when backups
  stop or a run fails.
- **The Proxmox node in Grafana** (#136): its CPU, memory and storages,
  with alerts, from an optional read-only token (`proxmoxMonitorToken`).
  Nothing is installed on the node.
- **Applications sharing one LXC** (#153): `lxc: <group>` on applications
  of a stack puts them on one machine per environment, each keeping its
  own Stack.
- **Devices** (#159): `devices: [/dev/net/tun]` gives an application a
  device of the node; `urbex apply` prints the `pct set` to run as root,
  waits for it, and `urbex doctor` checks it.
- **A shared network** (#166): `network: <app>` makes an application join
  another's network in its group, such as qBittorrent behind Gluetun,
  with `capabilities: [NET_ADMIN]` for the VPN client.
- **`docker.registryMirrors`** (#152): every machine pulls Docker Hub's
  images through your pull-through caches, so a bootstrap or many deploys
  don't hit Docker Hub's anonymous limit.

### Fixed

- **`urbex apply` deploys each Stack once, in order** (#203): the GitOps
  Procedure no longer deploys the same Stacks at the same time; `urbex
  doctor` warns when the Procedure was left paused.
- **`urbex apply` no longer fails when Komodo loses a server for a
  moment** (after an LXC is recreated): it waits for the server and
  deploys again (#199).
- **A realm Keycloak creates slowly no longer stops `urbex apply`** with
  `Client.Timeout exceeded`: it waits for the realm, up to 5 minutes
  (#193).
- **Keycloak no longer slows down over time** (and after `urbex restore
  platform`) on nodes with much more memory than its LXC: its heap is
  sized on the LXC (#200).
- **The reconciler no longer redeploys an application while its node or
  LXC shuts down or boots**; a container removed by hand is redeployed a
  minute later than before (#196).
- **Every LXC resolves through Technitium only** (#186): Alpine-based
  images could get wrong answers for internal names. While Technitium is
  down, nothing resolves on the other LXCs.
- **Healthchecks** work in images without `wget`, with `curl` (#160), and
  probe with a GET, since some endpoints refuse `HEAD` (#175).
- **`urbex apply` refuses an `urbex.yaml` not committed in a git
  repository** before creating anything, and says what to run (#161).
- **Shares and devices in a group**: the applications of a group get
  their LXC's share keys right (#165); the ones that join an application
  still waiting for its device are skipped, with the `pct set` commands
  to run (#174).
- **`urbex restore platform` waits until Komodo knows the platform
  Stacks' state** instead of showing them "unknown" (#189).
- **Re-applying a project with a web frontend no longer fails after 10
  minutes**: `urbex apply` waits for the image the Stack's container
  runs, not the one Komodo's Stack list reports, which could be another
  environment's (#208).

## [0.2.0] - 2026-11-20

The forge is Forgejo 15 LTS in place of Gitea: a platform created by
0.1.0 is started again rather than upgraded (see Breaking and
Upgrading), and `urbex bootstrap` refuses it until then. Also the
Java4Shell mitigation in Keycloak and the `runtime: java` images, alerts
to Telegram, Discord or a webhook, the build cache pruned on Komodo,
and `urbex updates`.

### Breaking

- **The forge is Forgejo 15 LTS** in place of Gitea 1.24 (urbforge/urbex
  ADR-0034, #116). A platform installed with 0.1.0 runs Gitea 1.24, whose
  database Forgejo can't open, so it can't move to this release in place:
  `urbex bootstrap` sees that its forge is Gitea and refuses, changing
  nothing (#134).

### Upgrading

- From 0.1.0: start the platform again to get this release's platform,
  the Java4Shell mitigation included. Back up the applications' named
  volumes, `urbex destroy` every environment, `urbex teardown --yes`, then
  `urbex bootstrap` with this release, push the projects' repositories
  again and `urbex apply` their environments (urbforge/urbex
  `docs/upgrading.md`, *From 0.1.0 to 0.2.0*). Or keep 0.1.0 on that
  platform. The workspace needs no change: the credentials and the
  platform config written by 0.1.0 are still read (`giteaAdminPassword`,
  `giteaToken`, `git.giteaUrl`); the new names (`forgeAdminPassword`,
  `forgeToken`, `git.forgeUrl`) win when both are there.

### Security

- **Java4Shell (CVE-2026-114938) mitigated** (urbforge/urbex-cli#130): Keycloak's JVM, and the images of `runtime: java`, start with `-XX:-UseBASE64Intrinsics`, which turns off the OpenJDK Base64 intrinsic that corrupts memory on x86-64 CPUs with AVX-512 VBMI. Keycloak decodes Base64 before login, and its realms are public with Cloudflare. Run `urbex bootstrap` to apply it to an existing platform, and the `runtime: java` services get it with their next build (a push to `main` for staging, then a release for production). A Keycloak image with a fixed OpenJDK will follow when one is published.

### Added

- **`urbex updates [<env>]`** (#119): for each application from a
  published image, whether a newer image is available - the tag asked
  for moved (`urbex deploy <env> --update`), a newer minor or patch
  (`urbex deploy <env> --app <app> --version <tag>`), a new major
  (listed, not proposed). The tags come from the registry, anonymously.
- **Komodo's build cache is pruned on a schedule**, so its disk stays
  bounded: every day the BuildKit cache older than 7 days, then beyond
  3 GB, and the images no container uses older than 7 days. Change it
  with `komodo.buildCache` in `urbex.platform.yaml`; each run logs what
  it freed (Grafana, Loki). It runs as the platform Stack
  `urbex-build-cache` on Komodo's LXC, created by `urbex bootstrap`.
- **Alerts to Telegram, Discord or a webhook** (urbforge/urbex-cli#95): `observability.alerts` in `urbex.platform.yaml` provisions a Grafana contact point for Urbex's alerts - one short message per alert and machine, its summary, severity, project, service and host, a link to Grafana, and a resolved message; repeated at most every 4 hours. The bot token and the webhooks' URLs are credentials, encrypted in the observability Stack. `urbex doctor` checks them, and `urbex doctor --test-alerts` sends a test message through each channel.

### Changed

- The forge is Forgejo 15 LTS, pinned by digest, and "forge" replaces
  "Gitea" where the name is generic: messages, `urbex status`, the
  credentials and the platform config (see Breaking and Upgrading). The
  LXC, Stack and volume keep their names (`urbex-gitea`, `gitea-data`)
  (#116).
- Releases carry their notes from this file, and fail without them
  (#118).
- **`urbex-op`'s default workspace is `~/urbex-work`**, as in the docs
  and the Claude Code plugin (it was `~/urbex-workspace`). A workspace
  in `~/urbex-workspace` is still found when `~/urbex-work` doesn't
  exist; `-w` and `URBEX_WORKSPACE` choose any other.

### Fixed

- `urbex-op` never pulls an image built locally (`localhost/...`, or
  docker's bare name): it says how to build it instead (#117).
- The allocation ledger frees the addresses of machines that are gone:
  `urbex apply` for an application removed from `urbex.yaml`, `urbex
  destroy` for every machine of the environment's state; `urbex teardown`
  forgets stale entries whose machine is no longer on Proxmox, and names
  those that still are (#120).
- `urbex bootstrap` refuses a platform created by urbex 0.1.0, whose forge
  is still Gitea: Forgejo can't open Gitea 1.24's database, and starting it
  there left the forge down. Nothing is changed; the message says how to
  start the platform again on Forgejo (see Upgrading).

## [0.1.0] - 2026-11-17

The first preview release: urbex as binaries for Linux and macOS (amd64,
arm64) and as `urbex-op` with its published image, instead of a build
from source.

### Added

- **The platform**, from an empty Proxmox node, with one command
  (`urbex bootstrap`): Gitea for repositories and images, Komodo for
  builds and deploys, Technitium for internal DNS, Keycloak for the
  applications' users, Grafana, Prometheus and Loki for logs, metrics and
  alerts, and a Cloudflare tunnel with Access in front of the admin
  tools - or a Quick Tunnel without a Cloudflare account. A prepared LXC
  template makes every new machine quick to create.
- **Projects** from an `urbex.yaml`: `urbex apply <env>` gives each
  service its own LXC (or VM, `machine: vm`), staging follows `main` on
  every push, `urbex release` and `urbex promote` put the very images
  staging ran in production, `urbex deploy` pins or rolls back a version.
- Applications from published images, pinned to their digest; named
  volumes and NAS shares; linked applications, which start once what
  they use is ready; a PostgreSQL per project, with a role and a schema
  per application.
- Configuration and SOPS-encrypted secrets per environment, in the GitOps
  repo (`urbex secret`).
- `urbex status` (also `--progress`, `--output json`), `urbex users`,
  `urbex doctor`, `urbex discover`, `urbex version`, and progress events
  (`--events json`) for programs and the Claude Code plugin.
- `urbex destroy` and `urbex teardown`.
- `urbex-op`: urbex and the tools it runs, in a container, against a
  workspace folder; podman or docker, Linux or macOS.

### Upgrading

The first release: nothing to upgrade from. A workspace built from a
checkout of urbex-cli works with it; see
[Upgrading](https://github.com/urbforge/urbex/blob/main/docs/upgrading.md).

### Known limitations

A preview: no backups of the platform yet, Proxmox only, a single
operator. See the
[known limitations](https://github.com/urbforge/urbex/blob/main/docs/known-limitations.md).

[Unreleased]: https://github.com/urbforge/urbex-cli/compare/v0.3.2...HEAD
[0.3.2]: https://github.com/urbforge/urbex-cli/releases/tag/v0.3.2
[0.3.1]: https://github.com/urbforge/urbex-cli/releases/tag/v0.3.1
[0.3.0]: https://github.com/urbforge/urbex-cli/releases/tag/v0.3.0
[0.2.0]: https://github.com/urbforge/urbex-cli/releases/tag/v0.2.0
[0.1.0]: https://github.com/urbforge/urbex-cli/releases/tag/v0.1.0
