#!/usr/bin/env bash
# End-to-end test of the urbex CLI: runs the real binary through
# bootstrap, apply, continuous deployment of main to staging, release,
# promote, secrets, pinning, rollback, destroy and re-apply, against
# containers standing in for Proxmox LXCs. See e2e/README.md.
#
# usage: e2e/run.sh [--keep]    (--keep leaves the machines running)
#
# E2E_STOP_AFTER=N (a number or a step's name) stops after that step and
# leaves the machines running - a platform to experiment on, or to look
# at the state a step left.
#
# E2E_ONLY="site,volumes" runs only the steps named (names or numbers),
# on the platform an earlier run left with --keep or E2E_STOP_AFTER: it
# rebuilds urbex and the images, keeps the machines, the GitOps repo and
# the work dir, and refreshes the stacks' urbex.yaml from e2e/. A step
# that needs an earlier one's state says so in e2e/README.md; a project's
# step destroys what an earlier run of it left first.
#
# E2E_RESULT=<file> writes the outcome there, for the nightly run:
# PASSED, FAILED with the step, or RATE-LIMITED, and the log's path.
set -euo pipefail

cd "$(dirname "$0")/.."
REPO=$PWD
WORK=$REPO/e2e/.work
NETWORK=${E2E_NETWORK:-urbex-e2e}
NET=${E2E_NET:-10.89.77} # first three octets of the /24 the machines live in
KEEP=false
[ "${1:-}" = "--keep" ] && KEEP=true
ONLY=${E2E_ONLY:-}
# Steps run on an existing platform leave it running.
[ -n "$ONLY" ] && KEEP=true

command -v podman >/dev/null || { echo "e2e/run.sh needs podman" >&2; exit 1; }

BASE_MACHINES=(urbex-gitea urbex-komodo urbex-technitium urbex-keycloak urbex-observability)

log() { printf '\n== %s\n' "$*"; }

machine() { # machine <hostname> <last-octet>: (re)create a fake LXC
  local name=e2e-$1 holder
  # On a kept platform, a machine an earlier run left may hold the
  # address: an LXC Proxmox has deleted (destroy freed it).
  for holder in $(podman ps -aq --filter "name=^e2e-" 2>/dev/null); do
    holder=$(podman inspect -f "{{.Name}} {{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}" "$holder" 2>/dev/null) || continue
    if [ "${holder#* }" = "$NET.$2" ] && [ "${holder%% *}" != "$name" ]; then
      podman rm -f "${holder%% *}" >/dev/null 2>&1 || true
      podman volume rm -f "${holder%% *}-docker" "${holder%% *}-containerd" >/dev/null 2>&1 || true
    fi
  done
  podman rm -f "$name" >/dev/null 2>&1 || true
  podman volume rm -f "$name-docker" "$name-containerd" >/dev/null 2>&1 || true
  # Docker's data lives on volumes: overlayfs can't nest on the
  # container's own overlay root.
  # The machines with the platform's data have the node's share bound,
  # as the operator's pct set does (step backups): one folder of the
  # work dir, the same in each, as a NAS is; so do the keep project's
  # (step backups-projects).
  local share=()
  case "$1" in urbex-gitea | urbex-komodo | urbex-keycloak | keep-*)
    mkdir -p "$WORK/node-share"
    share=(-v "$WORK/node-share:/mnt/urbex-backup:z") ;;
  esac
  podman run -d --name "$name" --hostname "$1" --privileged --systemd=always \
    --network "$NETWORK" --ip "$NET.$2" \
    -v "$name-docker:/var/lib/docker" -v "$name-containerd:/var/lib/containerd" \
    ${share[@]+"${share[@]}"} urbex-e2e-machine >/dev/null
  # Technitium only, as Terraform sets up a real LXC; Technitium's own
  # machine itself, then the network's resolver, its forwarder (ADR-0027,
  # urbforge/urbex-cli#182). Not with --dns: podman's resolver would
  # forward to Technitium, which forwards back to it.
  local ns="nameserver $NET.202\n"
  [ "$1" = urbex-technitium ] && ns="nameserver $NET.202\nnameserver $NET.1\n"
  podman exec "$name" sh -c "printf '$ns' >/etc/resolv.conf"
}

teardown() {
  local names
  names=$(podman ps -aq --filter "name=^e2e-") || true
  [ -n "$names" ] && podman rm -f $names >/dev/null 2>&1 || true
  names=$(podman volume ls -q --filter "name=^e2e-") || true
  [ -n "$names" ] && podman volume rm -f $names >/dev/null 2>&1 || true
  podman network rm -f "$NETWORK" >/dev/null 2>&1 || true
}

RESULT_WRITTEN=false
result() { # result <outcome> [detail]: for E2E_RESULT
  RESULT_WRITTEN=true
  [ -n "${E2E_RESULT:-}" ] || return 0
  printf '%s %s\ncommit %s\nlogs %s\n' "$1" "${2:-}" "$(git -C "$REPO" rev-parse --short HEAD 2>/dev/null)" "$WORK/logs" >"$E2E_RESULT"
}

# A run that stops outside a step (preparing, or a step's prep) fails
# too, and says so.
[ -n "${E2E_RESULT:-}" ] && rm -f "$E2E_RESULT"
trap 'rc=$?; if [ $rc -ne 0 ] && ! $RESULT_WRITTEN; then result FAILED "outside a step (exit $rc, after step $STEP): see the output"; fi' EXIT

# in_runner <commands>: run commands in the runner container, as a step
# does, outside any step.
in_runner() {
  podman run --rm --network "$NETWORK" -e NET="$NET" \
    -v "$WORK:/work:z" -v "$REPO/e2e:/e2e:ro,z" \
    urbex-e2e-runner sh /e2e/inside.sh "$1"
}

# forget_project <project> <machines...>: what an earlier run of the
# project's steps left - its prod environment destroyed with its
# volumes, its machines removed - so that they run again from scratch.
# Nothing to do in a full run, where the project is new.
forget_project() {
  local project=$1
  shift
  if grep -q "\"$project-" "$WORK/gitops/state/allocations.json" 2>/dev/null; then
    log "Destroying $project prod, left by an earlier run"
    in_runner "cd /work/$project && urbex destroy prod --delete-data" >"$WORK/logs/forget-$project.log" 2>&1 \
      || { echo "--- destroying $project failed: $WORK/logs/forget-$project.log"; tail -n 20 "$WORK/logs/forget-$project.log"; exit 1; }
    local m
    for m in "$@"; do
      sed -i "/^$m\$/d" "$WORK/pve-containers.txt"
    done
  fi
  local m
  for m in "$@"; do
    podman rm -f "e2e-$m" >/dev/null 2>&1 || true
    podman volume rm -f "e2e-$m-docker" "e2e-$m-containerd" >/dev/null 2>&1 || true
  done
}

# selected <number> <name>: whether E2E_ONLY asks for the step (every
# step without it).
selected() {
  [ -z "$ONLY" ] && return 0
  local want
  for want in ${ONLY//,/ }; do
    [ "$want" = "$1" ] || [ "$want" = "$2" ] && return 0
  done
  return 1
}

# step <name> <title> <commands>: run commands in the runner container,
# keeping the (long) output in a log that is only shown if the step
# fails. prep_<name>, if defined, runs first, on the host: the machines
# the step needs. With E2E_ONLY, a step not named is skipped, with its
# prep.
STEP=0
RAN=0
step() {
  STEP=$((STEP + 1))
  local name=$1 title=$2 commands=$3
  selected "$STEP" "$name" || return 0
  RAN=$((RAN + 1))
  local logfile
  logfile=$WORK/logs/$(printf '%02d' $STEP)-$name.log
  log "$STEP $name: $title"
  if declare -F "prep_$name" >/dev/null; then "prep_$name"; fi
  if in_runner "$commands" >"$logfile" 2>&1; then
    # The lines worth seeing: assertions and urbex's own summaries, not
    # Ansible's per-task "ok: [host]".
    grep -E '^(ok: [^[]|pushed |merged |Deployed |Released |Releasing |  [a-z]+ +(http|[0-9])|[a-z]+: .* -> |Nothing|Komodo server|Destroyed|Created |Set |Removed |staging )' "$logfile" || true
    if [ "${E2E_STOP_AFTER:-}" = "$STEP" ] || [ "${E2E_STOP_AFTER:-}" = "$name" ]; then
      log "Stopped after step $STEP ($name) as asked; machines left running (podman ps --filter name=e2e-)"
      result STOPPED "after step $STEP $name"
      exit 0
    fi
  else
    echo "--- step failed; last lines of $logfile:"
    tail -n 60 "$logfile"
    # Docker Hub refusing pulls is no verdict on the change: say so, and
    # exit with a code of its own.
    if grep -q "429 Too Many Requests\|toomanyrequests" "$logfile" "$WORK"/logs/*.log 2>/dev/null; then
      echo "--- RATE-LIMITED: Docker Hub answered 429 Too Many Requests; this run is inconclusive, not a failure of the change. Run again later, or set DOCKERHUB_USERNAME and DOCKERHUB_TOKEN."
      result RATE-LIMITED "at step $STEP $name"
      $KEEP || teardown
      exit 3
    fi
    result FAILED "step $STEP $name: $title (log $logfile)"
    $KEEP || teardown
    exit 1
  fi
}

# ---------------------------------------------------------------- setup
if [ -n "$ONLY" ]; then
  log "Running $ONLY on the platform in $WORK"
  if [ ! -d "$WORK/gitops" ] || ! podman container exists e2e-urbex-komodo; then
    echo "E2E_ONLY runs steps on the platform an earlier run left: run e2e/run.sh --keep, or E2E_STOP_AFTER=bootstrap-again e2e/run.sh, first" >&2
    exit 1
  fi
  mkdir -p "$WORK/logs"
else
  log "Preparing (work dir: $WORK)"
  teardown
  rm -rf "$WORK"
  mkdir -p "$WORK/bin" "$WORK/home" "$WORK/gitops" "$WORK/logs"
  ssh-keygen -q -t ed25519 -N "" -C urbex-e2e -f "$WORK/id_e2e"
fi

# Versions come from mise.toml, like the developer's and the operator's.
pinned() { sed -n "s/^$1 = \"\(.*\)\"\$/\1/p" "$REPO/mise.toml"; }
if command -v go >/dev/null; then
  # For the runner container: Linux, on podman's architecture.
  CGO_ENABLED=0 GOOS=linux GOARCH=$(podman info --format '{{.Host.Arch}}') go build -o "$WORK/bin/urbex" ./cmd/urbex
else
  podman run --rm -v "$REPO:/src:z" -v urbex-e2e-gomod:/go/pkg/mod -w /src \
    "docker.io/library/golang:$(pinned go)" sh -c 'CGO_ENABLED=0 go build -o e2e/.work/bin/urbex ./cmd/urbex'
fi

podman build -q -t urbex-e2e-machine --build-arg "PUBKEY=$(cat "$WORK/id_e2e.pub")" e2e/machine >/dev/null 2>&1
podman build -q -t urbex-e2e-runner --build-arg "MISE_VERSION=$(pinned min_version)" \
  -f e2e/runner/Containerfile "$REPO" >/dev/null 2>&1
HUB_CACHE=$NET.190

# commit_stack <dir> <fixture>: a stack's repo as a developer has it,
# urbex.yaml from e2e/ committed; on an existing platform, a fixture this
# checkout changed gets a commit of its own.
commit_stack() {
  mkdir -p "$WORK/$1"
  cp "$2" "$WORK/$1/urbex.yaml"
  [ -d "$WORK/$1/.git" ] || git -C "$WORK/$1" init -q -b main
  git -C "$WORK/$1" add -A
  git -C "$WORK/$1" diff --cached --quiet || git -C "$WORK/$1" -c user.email=e2e@urbex.test -c user.name=urbex-e2e commit -qm "$1"
}

if [ -n "$ONLY" ]; then
  # What the steps named need of their stacks; the rest stays as the
  # earlier run left it.
  commit_stack site e2e/images/urbex.yaml
  commit_stack shop e2e/linked/urbex.yaml
  commit_stack box e2e/groups/urbex.yaml
  commit_stack vpn e2e/network/urbex.yaml
  commit_stack keep e2e/backups/urbex.yaml
else
podman network create --subnet "$NET.0/24" "$NETWORK" >/dev/null

# Docker Hub's images through a pull-through cache, as a platform's
# docker.registryMirrors (urbforge/urbex-cli#150): its volume outlives
# the run, so later runs pull from it instead of counting against Docker
# Hub's anonymous limit (100 an hour). With DOCKERHUB_USERNAME and
# DOCKERHUB_TOKEN in the environment (never in the repo) its own pulls
# are authenticated.
hub_auth=()
if [ -n "${DOCKERHUB_USERNAME:-}" ] && [ -n "${DOCKERHUB_TOKEN:-}" ]; then
  hub_auth=(-e REGISTRY_PROXY_USERNAME="$DOCKERHUB_USERNAME" -e REGISTRY_PROXY_PASSWORD="$DOCKERHUB_TOKEN")
fi
podman run -d --name e2e-hub-cache --network "$NETWORK" --ip "$HUB_CACHE" \
  -e REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io ${hub_auth[@]+"${hub_auth[@]}"} \
  -v urbex-e2e-hub-cache:/var/lib/registry docker.io/library/registry:3.1.2 >/dev/null
podman run --rm -v "$WORK:/work:z" urbex-e2e-runner age-keygen -o /work/age.key 2>/dev/null

# The app repo, as a developer has it locally: one commit on main.
cp -r e2e/app "$WORK/app"
git -C "$WORK/app" init -q -b main
git -C "$WORK/app" add -A
git -C "$WORK/app" -c user.email=e2e@urbex.test -c user.name=urbex-e2e commit -qm "hello v1"

# A second stack, of a published image only, in a repo of its own; a
# third, of applications linked together.
commit_stack site e2e/images/urbex.yaml
commit_stack shop e2e/linked/urbex.yaml

# A fourth stack, two applications grouped on one machine and one alone.
commit_stack box e2e/groups/urbex.yaml

# A fifth, whose data the backups' file layer copies.
commit_stack keep e2e/backups/urbex.yaml

# A fifth: an application joining another's network, on one machine.
commit_stack vpn e2e/network/urbex.yaml

# Machines at the addresses urbex allocates: base services from .200,
# project services from .210 in the order they are first applied.
octet=200
for m in "${BASE_MACHINES[@]}"; do
  machine "$m" $octet
  octet=$((octet + 1))
done
machine hello-api-staging 210
machine hello-api-prod 211
fi

# ------------------------------------------------------------- scenario
step scaffold "bootstrap: scaffold urbex.platform.yaml" '
  urbex bootstrap
  test -f /work/gitops/urbex.platform.yaml'

prep_bootstrap() {
cat >"$WORK/gitops/urbex.platform.yaml" <<EOF
domain: urbex.test
timezone: Asia/Tokyo
git:
  forgeUrl: http://$NET.200:3000
  org: urbex
proxmox:
  apiUrl: http://127.0.0.1:8006/api2/json
  node: pve
  storagePool: local-zfs
  lxcTemplate: local:vztmpl/debian-13-standard_13.1-2_amd64.tar.zst
  sshPublicKey: "$(cat "$WORK/id_e2e.pub")"
  vmIdBase: 9000
  pool: urbex
  network:
    cidr: $NET.0/24
    gateway: $NET.1
    baseHostOffset: 200
docker:
  registryMirrors: ["http://$HUB_CACHE:5000"]
EOF
# On macOS the gateway's DNS is gvproxy's, which answers NXDOMAIN when
# the Mac's resolver fails for a moment: Technitium caches that for five
# minutes, and image pulls fail. Public resolvers answer for themselves.
if [ "$(uname -s)" = Darwin ]; then
  printf 'dns:\n  forwarders: [1.1.1.1, 9.9.9.9]\n' >>"$WORK/gitops/urbex.platform.yaml"
fi
}

step bootstrap "bootstrap: base services and platform setup" '
  urbex bootstrap
  expect_status $GITEA/api/v1/version 200
  expect_status $KOMODO/ 200
  expect_status http://$NET.202:5380/ 200
  expect_status http://$NET.203:8080/ 302
  expect_status http://$NET.204:3000/api/health 200
  expect_status http://$NET.204:9090/-/ready 200
  # Loki answers ready as soon as its ring is: one look is enough, with
  # no wait that only starts at the first look (urbforge/urbex-cli#69).
  _deadline=$(( $(date +%s) + 180 ))
  until [ "$(curl -s -m 5 -o /tmp/loki-ready -w %{http_code} http://$NET.204:3100/ready)" = 200 ]; do
    grep -q "after being ready" /tmp/loki-ready && fail "Loki waits after its first /ready: $(cat /tmp/loki-ready)"
    [ "$(date +%s)" -ge "$_deadline" ] && fail "Loki /ready never answered 200: $(cat /tmp/loki-ready)"
    sleep 2
  done
  [ "$(stat -c %a /work/home/.urbex/credentials.yaml)" = 600 ] || fail "credentials file is not mode 600"
  [ -n "$(cred komodoOnboardingKey)" ] || fail "no onboarding key was generated"
  [ -n "$(cred technitiumToken)" ] || fail "no technitium api token was generated"
  curl -s "$TECHNITIUM/api/zones/list?token=$(cred technitiumToken)" | grep -q '"urbex.urbex.test"' || fail "technitium has no urbex.urbex.test zone"
  [ "$(technitium_record git.urbex.urbex.test)" = "$NET.200" ] || fail "no internal dns record for gitea"
  [ "$(technitium_record auth.urbex.urbex.test)" = "$NET.203" ] || fail "no internal dns record for keycloak"
  [ "$(technitium_resolve loki.urbex.urbex.test)" = "$NET.204" ] || fail "technitium does not resolve loki by its internal name"
  # The first forwarded lookups can time out while Technitium warms up.
  for _ in $(seq 10); do [ -n "$(technitium_resolve deb.debian.org)" ] && break; sleep 3; done
  [ -n "$(technitium_resolve deb.debian.org)" ] || fail "technitium does not resolve public names through its forwarders"
  servers="urbex-gitea urbex-keycloak urbex-komodo urbex-observability urbex-technitium"
  [ "$(komodo_names Servers)" = "$servers" ] || fail "unexpected komodo servers: $(komodo_names Servers)"
  for name in $servers; do
    [ "$(komodo_tags Server $name)" = platform ] || fail "komodo server $name should be tagged platform, has: $(komodo_tags Server $name)"
  done
  git -C /work/gitops log --oneline | grep -q "urbex bootstrap" || fail "gitops repo was not committed"
  # Komodo adopted the bootstrap services as Stacks with their compose
  # files on the servers (ADR-0027); copies for review in the GitOps repo,
  # without secrets.
  for svc in technitium gitea komodo keycloak observability; do
    state=""
    for _ in $(seq 1 12); do
      state=$(komodo_stack_state urbex-$svc)
      [ "$state" = running ] && break
      sleep 5
    done
    [ "$state" = running ] || fail "komodo stack urbex-$svc should be running, is: ${state:-missing}"
    [ "$(komodo_tags Stack urbex-$svc)" = platform ] || fail "stack urbex-$svc tags: $(komodo_tags Stack urbex-$svc)"
    [ -f /work/gitops/platform/$svc/compose.yaml ] || fail "no $svc compose file in the gitops repo"
  done
  # Keycloak and the observability stack come from the GitOps repo, their
  # secrets encrypted there.
  # The telemetry agent of every LXC is a Stack of its own, kind agent.
  for host in urbex-gitea urbex-komodo urbex-technitium urbex-keycloak urbex-observability; do
    [ "$(komodo_stack_state urbex-telemetry-$host)" = running ] || fail "telemetry stack of $host: $(komodo_stack_state urbex-telemetry-$host)"
    [ "$(komodo_tags Stack urbex-telemetry-$host)" = agent ] || fail "telemetry stack of $host tags: $(komodo_tags Stack urbex-telemetry-$host)"
  done
  # The builder'"'"'s cache is pruned by a Stack on Komodo'"'"'s LXC
  # (urbforge/urbex-cli#92), with no secrets.
  [ "$(komodo_stack_state urbex-build-cache)" = running ] || fail "build-cache stack: $(komodo_stack_state urbex-build-cache)"
  grep -q "^KEEP_STORAGE=3GB$" /work/gitops/platform/build-cache/config.env || fail "build-cache config.env: $(cat /work/gitops/platform/build-cache/config.env)"
  [ ! -e /work/gitops/platform/build-cache/secrets.sops.env ] || fail "build-cache should have no secrets file"
  # Java4Shell (urbforge/urbex-cli#130): Keycloak'"'"'s JVM runs without
  # the Base64 intrinsic (its processes, as the host sees them).
  ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.203 "docker ps -q --filter label=urbex.service=keycloak | xargs -n1 docker top" | grep -q -- "-XX:-UseBASE64Intrinsics" || fail "keycloak runs its JVM with the Base64 intrinsic"
  # ... and on an OpenJDK with the fix (21.0.13.1 or later).
  kc_java=$(ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.203 "docker ps -q --filter label=urbex.service=keycloak | head -n1 | xargs -I{} docker exec {} java -version 2>&1" | sed -n '"'"'s/^openjdk version "\([0-9.]*\)".*/\1/p'"'"')
  [ "$(printf "%s\n21.0.13.1\n" "$kc_java" | sort -V | head -n1)" = 21.0.13.1 ] || fail "keycloak runs OpenJDK $kc_java, before the Java4Shell fix (21.0.13.1)"
  # Keycloak 26.8.3 or later: the fix for CVE-2026-127227 and others
  # (urbforge/urbex-cli#217).
  kc_version=$(ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.203 "docker ps -q --filter label=urbex.service=keycloak | head -n1 | xargs -I{} docker exec {} cat /opt/keycloak/version.txt" | sed -n '"'"'s/^Keycloak - Version \([0-9.]*\).*/\1/p'"'"')
  [ "$(printf "%s\n26.8.3\n" "$kc_version" | sort -V | head -n1)" = 26.8.3 ] || fail "keycloak runs $kc_version, before the security fixes of 26.8.3"
  for svc in keycloak observability; do
    grep -q "^sops_" /work/gitops/platform/$svc/secrets.sops.env || fail "platform/$svc/secrets.sops.env is not sops-encrypted"
  done
  # No generated secret is in plaintext anywhere under platform/.
  for name in keycloakAdminPassword keycloakDbPassword grafanaAdminPassword technitiumAdminPassword komodoDbPassword komodoAdminPassword forgeAdminPassword; do
    value=$(cred $name)
    [ -n "$value" ] || fail "no $name in the credentials"
    ! grep -rqF "$value" /work/gitops/platform || fail "$name in plaintext in the gitops repo: $(grep -rlF "$value" /work/gitops/platform)"
  done
  # Docker Hub through the cache (docker.registryMirrors, urbex-cli#150).
  ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.201 cat /etc/docker/daemon.json | grep -q "\"http://$NET.190:5000\"" || fail "the machines should use the Docker Hub mirror"
  # Every LXC resolves through Technitium only, and the LXC of Technitium
  # through itself, then its forwarder (ADR-0027): an Alpine client - musl asks every
  # nameserver at once - finds internal names every time, on the host
  # network and on a Docker network (urbforge/urbex-cli#182).
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.$1 "$2"; }
  [ "$(on 201 "grep ^nameserver /etc/resolv.conf")" = "nameserver $NET.202" ] || fail "the komodo LXC should resolve through technitium only: $(on 201 "grep ^nameserver /etc/resolv.conf")"
  [ "$(on 202 "grep ^nameserver /etc/resolv.conf | tr -s \"\n\" \" \"")" = "nameserver $NET.202 nameserver $NET.1 " ] || fail "the technitium LXC should resolve through itself, then its forwarder: $(on 202 "grep ^nameserver /etc/resolv.conf")"
  probe="n=0; for i in \$(seq 50); do getent hosts git.urbex.urbex.test >/dev/null || n=\$((n+1)); done; echo \$n"
  for net in host bridge; do
    misses=$(echo "$probe" | on 201 "docker run -i --rm --network $net --entrypoint sh docker.io/library/docker:29.9.3-cli")
    [ "$misses" = 0 ] || fail "an Alpine client on the $net network missed git.urbex.urbex.test $misses times in 50"
  done
  curl -s http://$NET.190:5000/v2/_catalog | grep -q "library/" || fail "nothing came through the Docker Hub cache: $(curl -s http://$NET.190:5000/v2/_catalog)"
  echo "ok: platform is up"'

# From here on Proxmox "has" the base services, as after a real apply.
prep_bootstrap-again() { printf '%s\n' "${BASE_MACHINES[@]}" >"$WORK/pve-containers.txt"; }
step bootstrap-again "bootstrap again: idempotent" '
  urbex bootstrap >/tmp/again.log 2>&1 || { cat /tmp/again.log; fail "second bootstrap failed"; }
  cat /tmp/again.log
  if grep -E "changed=[1-9]" /tmp/again.log; then fail "a second bootstrap changed something"; fi
  # Its progress, phase by phase: the template is not on the fake
  # Proxmox, and there is no Cloudflare.
  urbex status --progress | tee /tmp/progress.txt
  grep -q "^urbex bootstrap: done in" /tmp/progress.txt || fail "status --progress should show the bootstrap done"
  grep -q "✓ Install Forgejo and Komodo" /tmp/progress.txt || fail "status --progress should show the parallel play done"
  grep -q "skipped: no Cloudflare" /tmp/progress.txt || fail "status --progress should show Cloudflare skipped"
  echo "ok: second bootstrap changed nothing"'

prep_apply-staging() { echo hello-api-staging >>"$WORK/pve-containers.txt"; }
step apply-staging "apply staging: it follows main, and runs main's head right away" '
  urbex apply staging >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply staging failed"; }
  cat /tmp/apply.log
  grep -q "staging follows main" /tmp/apply.log || fail "apply should say staging follows main"
  expect_http http://$NET.210:8080/ "hello v1 from urbex (staging)" 5
  for f in compose.yaml config.env secrets.sops.env version.env; do
    test -f /work/gitops/environments/staging/hello/api/$f || fail "missing environments/staging/hello/api/$f"
  done
  grep -q "^TRACK=main$" /work/gitops/environments/staging/hello/api/version.env || fail "staging does not follow main"
  [ "$(komodo_names Builds)" = "hello-api" ] || fail "unexpected builds: $(komodo_names Builds)"
  urbex status staging | grep -E "version=[0-9a-f]{7}\(follows-main\) stack=running" || fail "status should show staging following main"
  urbex status --progress | tee /tmp/progress.txt
  grep -q "^urbex apply staging (hello): done in" /tmp/progress.txt && grep -q "✓ Build main" /tmp/progress.txt || fail "status --progress should show the apply done, main built"
  [ "$(komodo_tags Stack hello-api-staging)" = "app hello staging" ] || fail "stack tags: $(komodo_tags Stack hello-api-staging)"
  [ "$(komodo_tags Build hello-api)" = "app hello" ] || fail "build tags: $(komodo_tags Build hello-api)"
  [ "$(keycloak_realm hello-staging)" = 200 ] || fail "no Keycloak realm for the project in staging"
  [ "$(technitium_record api.staging.hello.urbex.urbex.test)" = "$NET.210" ] || fail "no internal dns record for staging api"
  urbex status staging | grep -F "dns=api.staging.hello.urbex.urbex.test" | grep -qv "(missing)\|(points to" || fail "status should show the staging api internal dns name"
  # Only the issuer may be an address: without Cloudflare it is what the
  # users browsers reach Keycloak at, not how a service reaches it.
  ! grep -rnE "([0-9]{1,3}[.]){3}[0-9]{1,3}" /work/gitops/environments | grep -v KEYCLOAK_ISSUER || fail "the environments in the gitops repo hold addresses, not names"
  grep -q "image: git.urbex.urbex.test:3000/urbex/hello-api" /work/gitops/environments/staging/hello/api/compose.yaml || fail "the image should come from the registry by name"
  urbex status | grep -F "Forgejo" | grep -F "http://git.urbex.urbex.test:3000" | grep -F "http://$NET.200:3000" | grep -qv "(missing)\|(points to" || fail "status should show gitea by internal name and LAN address, with its record"
  echo "ok: staging follows main"'

step push "a push to main is deployed to staging, with no command" '
  push_main v2
  expect_http http://$NET.210:8080/ "hello v2 from urbex (staging)" 240
  git -C /work/gitops pull -q "$(gitops_remote)" main 2>/dev/null
  git -C /work/gitops log -1 --format=%s | grep -q "hello main@" || fail "the deploy is not a commit to the gitops repo"
  # The build ran in the slice whose memory is limited (urbforge/urbex-cli#226).
  slice=$(ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.201 "cat /sys/fs/cgroup/urbexbuild.slice/memory.max /sys/fs/cgroup/urbexbuild.slice/memory.peak" | xargs)
  echo "$slice" | grep -qE "^[1-9][0-9]+ [1-9][0-9]+$" || fail "the builds slice: limit and peak are \"$slice\", want two sizes"
  echo "ok: the build ran under its memory limit (limit and peak: $slice)"'

step telemetry "logs and resource metrics reach the observability stack, tagged platform, app or agent" '
  for _ in $(seq 1 30); do
    curl -s -o /dev/null http://$NET.210:8080/
    found=$(loki_lines "{kind=\"app\", project=\"hello\", service=\"api\", env=\"staging\"}" hello-app)
    [ "$found" -gt 0 ] && break
    sleep 5
  done
  [ "$found" -gt 0 ] || fail "no log line of hello api (staging) in Loki"
  others=$(loki_lines "{host=\"hello-api-staging\", kind=\"app\", container!~\"hello-api-staging-.*\"}")
  [ "$others" = 0 ] || fail "only the Stack containers are the app, found $others app lines from others"
  agents=$(loki_lines "{host=\"hello-api-staging\", kind=\"agent\"}")
  [ "$agents" -gt 0 ] || fail "no log line of the agents (Periphery, Alloy) of hello api (staging), as agent"
  for svc in gitea komodo keycloak grafana; do
    [ "$(loki_lines "{kind=\"platform\", service=\"$svc\"}")" -gt 0 ] || fail "no log line of the platform service $svc in Loki"
  done
  for _ in $(seq 1 12); do
    app=$(prom_series "node_memory_MemTotal_bytes{kind=\"app\", project=\"hello\", service=\"api\", env=\"staging\"}")
    platform=$(prom_series "node_memory_MemTotal_bytes{kind=\"platform\"}")
    container=$(prom_series "container_memory_working_set_bytes{kind=\"app\", project=\"hello\", service=\"api\", env=\"staging\"}")
    agent=$(prom_series "container_memory_working_set_bytes{kind=\"agent\", host=\"hello-api-staging\"}")
    [ "$app" -gt 0 ] && [ "$platform" -ge 5 ] && [ "$container" -gt 0 ] && [ "$agent" -gt 0 ] && break
    sleep 5
  done
  [ "$app" -gt 0 ] || fail "no resource metrics of hello api (staging) in Prometheus"
  [ "$platform" -ge 5 ] || fail "resource metrics of only $platform platform LXCs in Prometheus"
  [ "$container" -gt 0 ] || fail "no per-container metrics of hello api (staging), as app"
  [ "$agent" -gt 0 ] || fail "no per-container metrics of the agents of hello api (staging), as agent"
  nameless=$(prom_series "container_memory_working_set_bytes{container=\"\"}")
  [ "$nameless" = 0 ] || fail "$nameless per-container series without a container: the LXC'"'"'s own cgroup must be dropped"
  pass=$(cred grafanaAdminPassword)
  for uid in datasources/uid/urbex-loki datasources/uid/urbex-prometheus dashboards/uid/urbex-logs dashboards/uid/urbex-resources; do
    curl -sf -u "admin:$pass" http://$NET.204:3000/api/$uid >/dev/null || fail "Grafana lacks $uid"
  done
  echo "ok: $found app log lines, $agents agent lines, platform logs and metrics of $platform base LXCs, per-container metrics; Grafana has both dashboards"'

step keycloak "Keycloak: a realm per environment, a test user per role, an endpoint for members only" '
  urbex users staging | tee /tmp/users.log
  pass=$(awk "\$1 == \"test-member\" {print \$2; exit}" /tmp/users.log)
  [ -n "$pass" ] || fail "no password for test-member"
  code=$(curl -s -o /dev/null -w "%{http_code}" http://$NET.210:8080/member)
  [ "$code" = 401 ] || fail "/member without a token: $code, want 401"
  token=$(curl -s http://$NET.203:8080/realms/hello-staging/protocol/openid-connect/token \
    -d grant_type=password -d client_id=urbex-test -d username=test-member --data-urlencode "password=$pass" |
    python3 -c "import json,sys; print(json.load(sys.stdin)[\"access_token\"])")
  curl -s -H "Authorization: Bearer $token" http://$NET.210:8080/member | tee /tmp/member.txt
  grep -q "hello member test-member" /tmp/member.txt || fail "test-member was not let in"
  forged="${token%.*}.AAAA"
  code=$(curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer $forged" http://$NET.210:8080/member)
  [ "$code" = 401 ] || fail "/member with a forged token: $code, want 401"
  echo "ok: 401 without a token or with a forged one, 200 for test-member"'

step release "release: the commit staging runs, tagged - nothing rebuilt" '
  runs=$(komodo_api read/ListUpdates "{}" | python3 -c "import sys,json;print(sum(1 for u in json.load(sys.stdin)[\"updates\"] if u[\"operation\"]==\"RunBuild\"))")
  urbex release >/tmp/release.log 2>&1 || { cat /tmp/release.log; fail "release failed"; }
  cat /tmp/release.log
  grep -q "from the commit staging runs" /tmp/release.log || fail "release should release what staging runs"
  expect_image hello-api 0.1.0 5
  after=$(komodo_api read/ListUpdates "{}" | python3 -c "import sys,json;print(sum(1 for u in json.load(sys.stdin)[\"updates\"] if u[\"operation\"]==\"RunBuild\"))")
  [ "$runs" = "$after" ] || fail "a release must not rebuild ($runs builds before, $after after)"
  echo "ok: 0.1.0 is the image staging runs, retagged"'

step tag "a tag pushed by hand is a release too" '
  push_main v3
  expect_http http://$NET.210:8080/ "hello v3 from urbex (staging)" 240
  push_tag v0.2.0
  expect_image hello-api 0.2.0'

prep_apply-prod() { echo hello-api-prod >>"$WORK/pve-containers.txt"; }
step apply-prod "apply prod: empty until promoted; promote: the release staging runs" '
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply prod failed"; }
  grep -q "no version to run yet" /tmp/apply.log || fail "a new prod must start empty"
  urbex promote
  expect_http http://$NET.211:8080/ "hello v3 from urbex (prod)" 5
  grep -q "^VERSION=0.2.0$" /work/gitops/environments/prod/hello/api/version.env || fail "prod should run release 0.2.0"
  if grep -q TRACK /work/gitops/environments/prod/hello/api/version.env; then fail "prod must not follow main"; fi
  [ "$(keycloak_realm hello-prod)" = 200 ] || fail "no Keycloak realm for prod"
  [ "$(technitium_record api.hello.urbex.urbex.test)" = "$NET.211" ] || fail "no internal dns record for prod api"
  urbex users prod | grep -q "No test users in prod" || fail "prod must have no test users"
  urbex promote | grep "Nothing to promote" || fail "promote did not notice there is nothing left to promote"'

step promote-unreleased "promote refuses what was never released" '
  push_main v4
  expect_http http://$NET.210:8080/ "hello v4 from urbex (staging)" 240
  urbex promote >/tmp/promote.log 2>&1 && fail "promoting an unreleased commit should fail"
  grep -q "not a release" /tmp/promote.log || { cat /tmp/promote.log; fail "unexpected promote error"; }
  expect_http http://$NET.211:8080/ "hello v3 from urbex (prod)" 5'

step secrets "secrets: encrypted in the GitOps repo, decrypted only on the LXC" '
  # Set from inside the GitOps repo: sops must not trip on its .sops.yaml.
  (cd /work/gitops && printf %s "s3cr3t-e2e" | urbex secret set --file /work/app/urbex.yaml staging api API_TOKEN)
  expect_http http://$NET.210:8080/secret "token=s3cr3t-e2e" 90
  [ "$(urbex secret list staging api)" = "API_TOKEN" ] || fail "secret list does not show API_TOKEN"
  if grep -rq "s3cr3t-e2e" /work/gitops; then fail "the secret is in the GitOps repo in plaintext"; fi
  grep -q "^sops_" /work/gitops/environments/staging/hello/api/secrets.sops.env || fail "the secrets file is not sops-encrypted"
  expect_http http://$NET.211:8080/secret "token=" 5
  urbex secret unset staging api API_TOKEN
  for _ in $(seq 1 45); do [ "$(curl -s http://$NET.210:8080/secret)" = "token=" ] && break; sleep 2; done
  [ "$(curl -s http://$NET.210:8080/secret)" = "token=" ] || fail "the secret is still set after unset"
  echo "ok: secret set (from inside the GitOps repo), delivered, listed, and removed"'

# Pushes made by hand are spaced out: Komodo caches a repo for a few
# seconds after pulling it, and a push landing in that window is only
# picked up by the next one or by the 15-minute reconcile. The urbex
# commands deal with this themselves.
step config "configuration edited by hand in the GitOps repo; an unrelated commit restarts nothing" '
  sleep 6
  cd /work/gitops
  git pull -q "$(gitops_remote)" main 2>/dev/null
  sed -i "s/^GREETING_ENV=.*/GREETING_ENV=edited-by-hand/" environments/staging/hello/api/config.env
  git commit -qam "Change staging greeting" && git push -q "$(gitops_remote)" HEAD:main 2>/dev/null
  expect_http http://$NET.210:8080/ "hello v4 from urbex (edited-by-hand)" 90
  sleep 6
  echo "# note" >>README.md && git add README.md && git commit -qm "Unrelated" && git push -q "$(gitops_remote)" HEAD:main 2>/dev/null
  unchanged_http http://$NET.211:8080/ "hello v3 from urbex (prod)" 20'
step unrelated "the unrelated commit did not restart staging either" '
  started() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.210 "docker inspect -f {{.State.StartedAt}} hello-api-staging-app-1"; }
  before=$(started); sleep 20; after=$(started)
  [ -n "$before" ] && [ "$before" = "$after" ] || fail "staging was restarted ($before -> $after)"
  echo "ok: staging untouched since $before"'

step env "variables added, changed and removed in urbex.yaml reach the service; one edited by hand stays (urbforge/urbex-cli#230)" '
  vars() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.210 "docker exec hello-api-staging-app-1 env" | grep -E "^(E2E_ONE|E2E_TWO|GREETING_ENV)=" | sort | tr "\n" " "; }
  with() { sed "s/^        GREETING_ENV: staging/&\n$1/" urbex.yaml >/tmp/env.yaml; }
  with "        E2E_ONE: one\n        E2E_TWO: two"
  urbex apply staging --file /tmp/env.yaml | tee /tmp/env.log
  grep -q "api: added E2E_ONE, E2E_TWO - it restarts" /tmp/env.log || fail "apply should name the added variables"
  grep -q "GREETING_ENV: kept as edited by hand" /tmp/env.log || fail "apply should name the value edited by hand"
  [ "$(vars)" = "E2E_ONE=one E2E_TWO=two GREETING_ENV=edited-by-hand " ] || fail "added: the container has $(vars)"
  with "        E2E_ONE: other"
  urbex plan staging --file /tmp/env.yaml | tee /tmp/env.log
  grep -q "api: changed E2E_ONE; removed E2E_TWO - apply restarts it" /tmp/env.log || fail "plan should name the changed and removed variables"
  if grep -q "E2E_ONE.*other" /tmp/env.log; then fail "plan prints a value"; fi
  urbex apply staging --file /tmp/env.yaml
  [ "$(vars)" = "E2E_ONE=other GREETING_ENV=edited-by-hand " ] || fail "changed and removed: the container has $(vars)"
  urbex apply staging
  [ "$(vars)" = "GREETING_ENV=edited-by-hand " ] || fail "back to urbex.yaml: the container has $(vars)"
  # The platform'"'"'s time zone (urbforge/urbex-cli#227); the image has tzdata.
  zone=$(ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.210 "docker exec hello-api-staging-app-1 date +%Z")
  [ "$zone" = JST ] || fail "the service is in $zone, want the platform'"'"'s JST"
  echo "ok: the container follows urbex.yaml, and keeps what was edited by hand"'

step literal "values with \$, #, quotes, backslashes and several lines reach the container as they are, from urbex.yaml and as secrets (urbforge/urbex-cli#244)" '
  get() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.210 "docker exec hello-api-staging-app-1 printenv $1"; }
  line="pa\$sword \${HOME} \$\$ #1 \"q\" \\ back\\n"
  lines="$line
\"second\" \$line #2"
  export line lines
  python3 -c "
import json, os
s = open(\"urbex.yaml\").read()
at = \"        GREETING_ENV: staging\n\"
assert at in s
new = \"\".join(\"        %s: %s\n\" % (k, json.dumps(os.environ[v])) for k, v in ((\"E2E_LINE\", \"line\"), (\"E2E_LINES\", \"lines\")))
open(\"/tmp/literal.yaml\", \"w\").write(s.replace(at, at + new))"
  urbex apply staging --file /tmp/literal.yaml | tee /tmp/literal.log
  grep -q "api: added E2E_LINE, E2E_LINES - it restarts" /tmp/literal.log || fail "apply should name the added variables"
  [ "$(get E2E_LINE)" = "$line" ] || fail "E2E_LINE is $(get E2E_LINE), want $line"
  [ "$(get E2E_LINES)" = "$lines" ] || fail "E2E_LINES is $(get E2E_LINES), want $lines"
  printf %s "$line" | urbex secret set staging api E2E_SECRET_LINE
  printf %s "$lines" | urbex secret set staging api E2E_SECRET_LINES
  for _ in $(seq 1 45); do [ "$(get E2E_SECRET_LINES)" = "$lines" ] && break; sleep 2; done
  [ "$(get E2E_SECRET_LINE)" = "$line" ] || fail "E2E_SECRET_LINE is $(get E2E_SECRET_LINE), want $line"
  [ "$(get E2E_SECRET_LINES)" = "$lines" ] || fail "E2E_SECRET_LINES is $(get E2E_SECRET_LINES), want $lines"
  urbex secret unset staging api E2E_SECRET_LINE
  urbex secret unset staging api E2E_SECRET_LINES
  urbex apply staging
  if get E2E_LINE; then fail "E2E_LINE is still there"; fi
  echo "ok: the container has every value as it was set"'

step pushes "pushes in a row, and secrets set in a row: the last values run, no run of the Procedure fails" '
  cd /work/gitops
  git pull -q "$(gitops_remote)" main 2>/dev/null
  for i in 1 2 3 4; do
    sed -i "s/^GREETING_ENV=.*/GREETING_ENV=burst-$i/" environments/staging/hello/api/config.env
    git commit -qam "Burst $i" && git push -q "$(gitops_remote)" HEAD:main 2>/dev/null
    sleep 1
  done
  expect_http http://$NET.210:8080/ "hello v4 from urbex (burst-4)" 90
  cd /work/app
  for i in 1 2 3; do echo "value-$i" | urbex secret set staging api E2E_BURST >/dev/null || fail "secret set $i failed"; done
  for _ in $(seq 1 45); do
    got=$(ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.210 "docker exec hello-api-staging-app-1 printenv E2E_BURST" || true)
    [ "$got" = value-3 ] && break; sleep 2
  done
  [ "$got" = value-3 ] || fail "the container has E2E_BURST=$got, want value-3"
  failed=$(komodo_api read/ListUpdates "{\"query\":{\"operation\":\"RunProcedure\",\"success\":false}}" | python3 -c "import sys,json;print(len(json.load(sys.stdin)[\"updates\"]))")
  [ "$failed" = 0 ] || fail "$failed runs of a Procedure failed since bootstrap (urbforge/urbex-cli#213)"
  echo "ok: the last values run, no failed run"'

# The other two pushes land while the first one's build runs: before it
# starts, or once it has ended, main's head is the second commit for a
# moment, and building that is right. If the build ended before the third
# push landed, there was nothing to check: they are made again.
step superseded "three pushes to main in a row: the last runs, the one in the middle is never built" '
  built() { case "$(gitea_api GET "/packages/urbex/container/hello-api/$1")" in *"\"version\""*) ;; *) return 1 ;; esac; }
  building() { komodo_api read/GetBuildActionState "{\"build\":\"hello-api\"}" | python3 -c "import sys,json;sys.exit(not json.load(sys.stdin)[\"building\"])"; }
  for try in 1 2 3; do
    v=v4-$(date +%s)
    shas=""
    for i in 1 2 3; do
      push_main "$v-$i"
      shas="$shas $(git -C /work/dev rev-parse --short=7 HEAD)"
      [ "$i" = 1 ] || continue
      for _ in $(seq 1 120); do building && break; sleep 0.5; done
      building || fail "the build of main@${shas# } never started"
    done
    set -- $shas
    in_time=true
    if built "$1"; then in_time=false; fi
    expect_http http://$NET.210:8080/ "hello $v-3 from urbex" 300
    if $in_time; then break; fi
    echo "main@$1 was built before main@$3 was pushed: again"
  done
  $in_time || fail "the first build always ended before the third push"
  expect_image hello-api "$1" 5
  expect_image hello-api "$3" 5
  if built "$2"; then fail "main@$2 was built, though $3 was pushed while main@$1 was being built"; fi
  echo "ok: no image for main@$2 (urbforge/urbex-cli#236)"'

step pin "pin staging to a release: main no longer moves it; --follow-main resumes" '
  urbex deploy staging --version 0.1.0 | tee /tmp/pin.log
  grep -q "no longer follows main" /tmp/pin.log || fail "deploy should say staging stopped following main"
  expect_http http://$NET.210:8080/ "hello v2 from urbex" 5
  push_main v5
  unchanged_http http://$NET.210:8080/ "hello v2 from urbex" 45
  urbex deploy staging --follow-main
  expect_http http://$NET.210:8080/ "hello v5 from urbex" 5'

step rollback "rollback: deploying an older release" '
  urbex deploy prod --version 0.1.0
  expect_http http://$NET.211:8080/ "hello v2 from urbex (prod)" 5
  urbex deploy prod --version 9.9.9 >/tmp/bad.log 2>&1 && fail "deploying a release that does not exist should fail"
  grep -q "has no image" /tmp/bad.log || { cat /tmp/bad.log; fail "unexpected error for a missing release"; }
  echo "ok: a missing release is refused"'

step destroy-staging "destroy staging: prod and the project Builds untouched" '
  urbex destroy staging
  [ "$(komodo_names Stacks)" = "hello-api-prod urbex-build-cache urbex-gitea urbex-keycloak urbex-komodo urbex-observability urbex-technitium urbex-telemetry-hello-api-prod urbex-telemetry-urbex-gitea urbex-telemetry-urbex-keycloak urbex-telemetry-urbex-komodo urbex-telemetry-urbex-observability urbex-telemetry-urbex-technitium" ] || fail "unexpected stacks left (prod and the platform'"'"'s expected): $(komodo_names Stacks)"
  [ "$(komodo_names Builds)" = "hello-api" ] || fail "the project build should stay while prod exists: $(komodo_names Builds)"
  test ! -e /work/gitops/environments/staging/hello || fail "the staging folder is still in the gitops repo"
  expect_http http://$NET.211:8080/ "hello v2 from urbex (prod)"
  [ -z "$(technitium_record api.staging.hello.urbex.urbex.test)" ] || fail "internal dns record for staging api was not removed"
  echo "ok: staging is gone from komodo, the gitops repo, and technitium"'

# What terraform does for real: the destroyed LXC is gone, and the next
# apply creates a new one - at the address destroy freed, the lowest free
# one - with a Periphery identity Komodo has never seen under that name.
prep_reapply-staging() {
  podman rm -f e2e-hello-api-staging >/dev/null
  machine hello-api-staging 210
}
step reapply-staging "apply staging again on a new machine: it rejoins Komodo and follows main" '
  urbex apply staging
  expect_http http://$NET.210:8080/ "hello v5 from urbex (staging)" 5
  [ "$(technitium_record api.staging.hello.urbex.urbex.test)" = "$NET.210" ] || fail "internal dns record was not re-created"'

prep_site() {
  # The project steps take the addresses from .212 in their order: what
  # an earlier run of any of them left goes first.
  forget_project box box-pair-prod box-solo-prod
  forget_project shop shop-db-prod shop-api-prod shop-web-prod
  forget_project site site-web-prod
  machine site-web-prod 212
  echo site-web-prod >>"$WORK/pve-containers.txt"
}
step site "an application from a published image: pinned to a digest, updated, one environment" '
  cd /work/site
  # A new project whose urbex.yaml is in no git repository is refused
  # before anything is created (urbforge/urbex-cli#129).
  rm -rf /tmp/nogit && mkdir /tmp/nogit && sed "s/^project: site/project: nogit/" urbex.yaml >/tmp/nogit/urbex.yaml
  (cd /tmp/nogit && urbex apply prod) >/tmp/nogit.log 2>&1 && fail "apply without a git repository should be refused"
  grep -q "urbex.yaml isn.t in a git repository" /tmp/nogit.log || { cat /tmp/nogit.log; fail "the refusal should say urbex.yaml is in no git repository"; }
  grep -q nogit /work/gitops/state/allocations.json && fail "a refused apply should allocate nothing"
  urbex apply staging >/tmp/staging.log 2>&1 && fail "a prod-only stack has no staging"
  grep -q "has no staging environment" /tmp/staging.log || { cat /tmp/staging.log; fail "unexpected apply staging error"; }
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply prod failed"; }
  cat /tmp/apply.log
  expect_http http://$NET.212/ "Welcome to nginx" 5
  web() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.212 "$@"; }
  web "docker exec site-web-prod-app-1 sh -c \"command -v wget\"" && fail "nginx'"'"'s image should have no wget, for the curl fallback to be tested"
  health=""
  for i in $(seq 1 20); do
    health=$(web "docker inspect -f {{.State.Health.Status}} site-web-prod-app-1")
    [ "$health" = healthy ] && break
    sleep 5
  done
  [ "$health" = healthy ] || fail "the healthcheck should pass with curl only: $health, $(web "docker inspect -f {{json .State.Health.Log}} site-web-prod-app-1" | tail -c 600)"
  grep -qE "^VERSION=1[.]29@sha256:[0-9a-f]{64}$" /work/gitops/environments/prod/site/web/version.env || fail "version.env should pin the tag to its digest"
  grep -q "image: docker.io/library/nginx:\${VERSION}" /work/gitops/environments/prod/site/web/compose.yaml || fail "the stack should pull the published image"
  [ "$(komodo_names Builds)" = "hello-api" ] || fail "an application from an image needs no Build: $(komodo_names Builds)"
  [ "$(technitium_record web.site.urbex.urbex.test)" = "$NET.212" ] || fail "no internal dns record for site web"
  urbex deploy prod --update | tee /tmp/update.log
  grep -q "already runs docker.io/library/nginx:1.29" /tmp/update.log || fail "an unchanged tag should change nothing"
  urbex deploy prod --app web --version 1.28 | tee /tmp/version.log
  grep -qE "^VERSION=1[.]28@sha256:[0-9a-f]{64}$" /work/gitops/environments/prod/site/web/version.env || fail "deploy --version should pin the other tag"
  ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.212 "docker inspect -f {{.Config.Image}} site-web-prod-app-1" | grep -q "nginx:1.28@sha256:" || fail "the container does not run the pinned 1.28 digest"
  expect_http http://$NET.212/ "Welcome to nginx" 5
  urbex promote >/tmp/promote.log 2>&1 && fail "promote should not apply to a prod-only stack"
  grep -q "only prod" /tmp/promote.log || { cat /tmp/promote.log; fail "unexpected promote error"; }
  urbex release >/tmp/release.log 2>&1 && fail "release should not apply to a prod-only stack"
  grep -q "only prod" /tmp/release.log || { cat /tmp/release.log; fail "unexpected release error"; }
  echo "ok: site runs nginx from its published image, pinned, updated by tag, healthy with curl only"'

# What Proxmox does for a mount point, on the machine standing in for the
# LXC: a folder that is a mount point, with the lost+found of an ext4 one.
prep_volumes() {
  podman exec e2e-site-web-prod sh -c 'mkdir -p /srv/volumes/web/data/lost+found && mount --bind /srv/volumes/web/data /srv/volumes/web/data'
}
step volumes "volumes: a named volume is a mount point, kept across redeploys; destroy asks for --delete-data" '
  cd /work/site
  site_volume() { # site_volume <size>: the site stack, with a volume of that size
    cat >urbex.yaml <<YAML
apiVersion: urbex/v1
project: site
environments: [prod]
services:
  - name: web
    image: docker.io/library/nginx
    version: "1.29"
    port: 80
    volumes:
      - { name: data, path: /data, size: $1 }
YAML
  }
  lxc() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.212 "$@"; }
  mounts() { cat /work/pve-lxc-*.json; }

  site_volume 2Gi
  urbex apply prod >/tmp/volume.log 2>&1 || { cat /tmp/volume.log; fail "apply prod with a volume failed"; }
  grep -q "web: volume data, 2 GB, mounted at /data (mp0)" /tmp/volume.log || { cat /tmp/volume.log; fail "apply should say it mounted the volume"; }
  [ "$(ls /work/pve-lxc-*.json | wc -l)" = 1 ] || fail "only the LXC with a volume should have mount points"
  mounts | grep -q "mp=/srv/volumes/web/data,backup=1,size=2G" || fail "the volume should be a mount point of 2G with backup=1: $(mounts)"
  grep -q "      - data:/data" /work/gitops/environments/prod/site/web/compose.yaml && grep -q "device: /srv/volumes/web/data" /work/gitops/environments/prod/site/web/compose.yaml || fail "the stack should have a Docker volume on the folder of the mount point"
  [ "$(lxc docker volume inspect -f "{{.Options.device}}" site-web-prod_data)" = /srv/volumes/web/data ] || fail "the Docker volume is not on the folder of the mount point"
  lxc docker inspect -f \"{{range .Mounts}}{{.Name}}:{{.Destination}} {{end}}\" site-web-prod-app-1 | grep -q "site-web-prod_data:/data" || fail "the container does not have the volume"
  lxc test ! -e /srv/volumes/web/data/lost+found || fail "the empty lost+found of the new volume should have been removed, for Docker to fill the volume"
  lxc "docker exec site-web-prod-app-1 sh -c \"echo kept >/data/keep\""

  urbex apply prod >/tmp/again.log 2>&1 || { cat /tmp/again.log; fail "apply prod again failed"; }
  if grep -q "mounted at" /tmp/again.log; then fail "a re-apply should not add the volume again"; fi
  urbex deploy prod --app web --version 1.29
  lxc docker exec site-web-prod-app-1 cat /data/keep | grep -q kept || fail "the volume lost its data when the container was replaced"

  site_volume 3Gi
  urbex apply prod >/tmp/grow.log 2>&1 || { cat /tmp/grow.log; fail "apply prod with a bigger volume failed"; }
  grep -q "volume data grown from 2 to 3 GB" /tmp/grow.log || { cat /tmp/grow.log; fail "apply should say it grew the volume"; }
  mounts | grep -q "size=3G" || fail "the volume should be 3G now: $(mounts)"
  site_volume 1Gi
  urbex apply prod >/tmp/shrink.log 2>&1 && fail "a smaller volume should be refused"
  grep -q "can.t shrink" /tmp/shrink.log || { cat /tmp/shrink.log; fail "unexpected error for a smaller volume"; }

  urbex destroy prod >/tmp/destroy.log 2>&1 && fail "destroy should refuse an environment with named volumes"
  grep -q "web/data" /tmp/destroy.log && grep -q -- "--delete-data" /tmp/destroy.log || { cat /tmp/destroy.log; fail "destroy should name the volume and the flag"; }
  [ "$(komodo_stack_state site-web-prod)" = running ] || fail "a refused destroy should leave the stack alone"
  urbex destroy prod --delete-data
  [ -z "$(komodo_stack_state site-web-prod)" ] || fail "the stack should be gone after destroy --delete-data"
  echo "ok: the volume was mounted, kept, grown, never shrunk, and deleted only with --delete-data"'

# site's LXC went with destroy --delete-data, and its address (.212) with
# it. One machine per application, at the addresses apply allocates in
# the manifest's order, the lowest free first.
prep_linked() {
  forget_project box box-pair-prod box-solo-prod
  forget_project site site-web-prod
  forget_project shop shop-db-prod shop-api-prod shop-web-prod
  machine shop-db-prod 212
  machine shop-api-prod 213
  machine shop-web-prod 214
  printf '%s\n' shop-db-prod shop-api-prod shop-web-prod >>"$WORK/pve-containers.txt"
  # The PostgreSQL's volume, a mount point as Proxmox makes it (see the
  # volumes step).
  podman exec e2e-shop-db-prod sh -c 'mkdir -p /srv/volumes/db/data/lost+found && mount --bind /srv/volumes/db/data /srv/volumes/db/data'
}
step linked "linked applications: each starts once what it uses is ready, with what it needs to reach it" '
  cd /work/shop
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply prod of the linked stack failed"; }
  cat /tmp/apply.log
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.$1 "$2"; }
  # first <octet> <container> <event>: when the container first did it, in
  # ns. Docker events, not inspect: every deploy of the Stack runs the
  # one-shot wait again (it exits at once), and inspect keeps only the last.
  first() { on $1 "docker events --since 2h --until $(date +%s) --filter container=$2 --filter event=$3 --format {{.TimeNano}}" | head -n 1; }
  later() { [ -n "$1" ] && [ -n "$2" ] && [ "$1" -ge "$2" ]; }
  dir=/work/gitops/environments/prod/shop

  # What the PoC measured, for each consumer: its wait saw each provider
  # ready and exited 0, the application started only then, and never
  # restarted.
  consumer() { # consumer <octet> <service> <provider>...
    octet=$1 svc=$2; shift 2
    for p in "$@"; do
      on $octet "docker logs shop-$svc-prod-wait-1" 2>&1 | grep -q "wait: $p is ready" || fail "$svc: the wait did not see $p ready: $(on $octet "docker logs shop-$svc-prod-wait-1" 2>&1)"
    done
    [ "$(on $octet "docker inspect -f {{.State.ExitCode}} shop-$svc-prod-wait-1")" = 0 ] || fail "$svc: the wait did not exit 0"
    later "$(first $octet shop-$svc-prod-app-1 start)" "$(first $octet shop-$svc-prod-wait-1 die)" || fail "$svc started before its wait was done"
    [ "$(on $octet "docker inspect -f {{.RestartCount}} shop-$svc-prod-app-1")" = 0 ] || fail "$svc restarted"
    [ "$(komodo_stack_state shop-$svc-prod)" = running ] || fail "$svc: Komodo shows the Stack $(komodo_stack_state shop-$svc-prod), not running (ignore_services)"
  }
  consumer 213 api db
  consumer 214 web api db
  [ "$(komodo_stack_state shop-db-prod)" = running ] || fail "db: Komodo shows the Stack $(komodo_stack_state shop-db-prod)"
  later "$(first 213 shop-api-prod-app-1 start)" "$(first 212 shop-db-prod-app-1 start)" || fail "api started before db"
  later "$(first 214 shop-web-prod-app-1 start)" "$(first 213 shop-api-prod-app-1 start)" || fail "web started before api"

  # The probes: the PostgreSQL takes connections, the api answers its
  # healthcheck (a port that answers is not enough); a budget per level.
  grep -q "host=db.shop.urbex.urbex.test; probe() { PGPASSWORD=\"\$\$URBEX_PASSWORD_DB\" PGCONNECT_TIMEOUT=2 psql -X -w -q -A -t -h \"\$\$1\" -p 5432 -U api -d shop -c .select 1. >/dev/null 2>&1; }" $dir/api/compose.yaml || fail "api should wait for db by logging in with its role: $(grep wait_for $dir/api/compose.yaml)"
  grep -q "host=api.shop.urbex.urbex.test; probe() { wget -q -O /dev/null -T 2 --header \"Host: api.shop.urbex.urbex.test:80\" \"http://\$\$1:80/\"; }" $dir/web/compose.yaml || fail "web should probe the healthcheck of api: $(grep wait_for $dir/web/compose.yaml)"
  grep -q "+ 110 ))" $dir/api/compose.yaml && grep -q "+ 190 ))" $dir/web/compose.yaml || fail "the wait should be the ready_within along the chain (db 90 s, api 60 s) plus the stable window per level"
  if grep -q wait_for $dir/db/compose.yaml; then fail "db uses nothing and should not wait"; fi

  # What the consumers get to reach what they use.
  [ "$(on 213 "docker exec shop-api-prod-app-1 printenv PGHOST")" = db.shop.urbex.urbex.test ] || fail "api has no PGHOST"
  on 213 "docker exec shop-api-prod-app-1 printenv DATABASE_URL" | grep -q "^postgres://api:.*@db.shop.urbex.urbex.test:5432/shop$" || fail "api has no DATABASE_URL"
  [ "$(on 214 "docker exec shop-web-prod-app-1 printenv API_ADDRESS")" = http://api.shop.urbex.urbex.test:80 ] || fail "the reference to api.url did not resolve"
  [ "$(on 214 "docker exec shop-web-prod-app-1 printenv API_URL")" = http://api.shop.urbex.urbex.test:80 ] || fail "web has no API_URL"
  if grep -rq "$(on 213 "docker exec shop-api-prod-app-1 printenv PGPASSWORD")" $dir; then fail "a generated password is in plaintext in the GitOps repo"; fi

  # Each consumer has its own role and schema on db (ADR-0030): it logs
  # in with its DATABASE_URL, writes and reads in its schema without
  # naming it, and can touch neither the other one'"'"'s schema nor public.
  # The client is the Debian image, not Alpine: on the host network musl
  # asks both of the LXC'"'"'s nameservers at once and takes the first
  # answer, and the network'"'"'s resolver says NXDOMAIN for db.<project>.
  sql() { # sql <octet> <service> <statement>: as the service, from its LXC
    on $1 "docker run --rm --network host docker.io/library/postgres:17 psql \"\$(docker exec shop-$2-prod-app-1 printenv DATABASE_URL)\" -X -q -A -t -v ON_ERROR_STOP=1 -c \"$3\"" 2>&1
  }
  sql 213 api "CREATE TABLE notes (v text); INSERT INTO notes VALUES ('"'"'from api'"'"')" || fail "api cannot write in its schema"
  sql 214 web "CREATE TABLE notes (v text); INSERT INTO notes VALUES ('"'"'from web'"'"')" || fail "web cannot write in its schema"
  [ "$(sql 213 api "SELECT v FROM notes")" = "from api" ] || fail "api reads $(sql 213 api "SELECT v FROM notes"), not its own row"
  [ "$(sql 213 api "SELECT current_schema()")" = api ] || fail "api'"'"'s search_path is not its schema"
  out=$(sql 213 api "SELECT v FROM web.notes" || true); echo "$out" | grep -q "permission denied" || fail "api can read web'"'"'s schema: $out"
  out=$(sql 214 web "CREATE TABLE public.t (v int)" || true); echo "$out" | grep -q "permission denied" || fail "web can create in public: $out"
  # The admin, password and all, is no application'"'"'s.
  if on 213 "docker exec shop-api-prod-app-1 printenv" | grep -q "^POSTGRES_PASSWORD="; then fail "api has the server'"'"'s password"; fi
  urbex status prod >/tmp/status.log 2>&1
  grep -q "role api *schema api *used by api" /tmp/status.log && grep -q "role web *schema web *used by web" /tmp/status.log || fail "status should list the roles and schemas of db: $(cat /tmp/status.log)"
  if grep -q "$(on 213 "docker exec shop-api-prod-app-1 printenv PGPASSWORD")" /tmp/status.log; then fail "status prints a password"; fi
  urbex status prod --output json | tr -d " \n" | grep -qF "{\"role\":\"api\",\"schema\":\"api\",\"use\":\"used\",\"usedBy\":\"api\"}" || fail "status --output json should list the roles of db: $(urbex status prod --output json)"
  urbex secret list prod api | grep -q "^DATABASE_URL  (generated by urbex)$" || fail "secret list should mark DATABASE_URL as generated: $(urbex secret list prod api)"
  urbex secret set prod api PGPASSWORD=x >/tmp/secret.log 2>&1 && fail "secret set should refuse a generated key"

  # A second apply changes nothing on the server, and keeps the data.
  urbex apply prod >/tmp/apply2.log 2>&1 || { cat /tmp/apply2.log; fail "the second apply of the linked stack failed"; }
  if grep -Eq "^db: (created|set|took|gave)" /tmp/apply2.log; then fail "the second apply changed db: $(grep "^db: " /tmp/apply2.log)"; fi
  [ "$(sql 213 api "SELECT v FROM notes")" = "from api" ] || fail "the second apply lost api'"'"'s data"

  # web stops using db: its role and schema stay, with their data, named
  # as unused - until --delete-data.
  cp urbex.yaml /tmp/shop-urbex.yaml
  sed -i "s/uses: \[api, db\]/uses: [api]/" urbex.yaml
  urbex apply prod >/tmp/apply3.log 2>&1 || { cat /tmp/apply3.log; fail "the apply without web on db failed"; }
  grep -q "no application uses the schema and role web any more: kept" /tmp/apply3.log || fail "apply should name web'"'"'s unused schema: $(cat /tmp/apply3.log)"
  urbex status prod | grep -q "role web *schema web *unused" || fail "status should show web'"'"'s schema unused: $(urbex status prod)"
  [ "$(on 212 "docker exec shop-db-prod-app-1 psql -U urbex -d shop -X -A -t -c \"SELECT v FROM web.notes\"")" = "from web" ] || fail "web'"'"'s data should be kept"
  cp /tmp/shop-urbex.yaml urbex.yaml
  urbex apply prod >/tmp/apply4.log 2>&1 || { cat /tmp/apply4.log; fail "the apply with web back on db failed"; }
  [ "$(sql 214 web "SELECT v FROM notes")" = "from web" ] || fail "web back on db should find its data"

  # A provider with no way to tell it is ready is refused: without its
  # healthcheck, api could only be probed on its port.
  rm -rf /tmp/noprobe && cp -r /work/shop /tmp/noprobe && sed -i "/healthcheck: \//d" /tmp/noprobe/urbex.yaml
  (cd /tmp/noprobe && urbex apply prod) >/tmp/noprobe.log 2>&1 && fail "a provider without a healthcheck should be refused"
  grep -q "uses api, which has neither an interface nor a healthcheck" /tmp/noprobe.log || fail "the refusal should name api: $(cat /tmp/noprobe.log)"
  [ "$(komodo_stack_state shop-web-prod)" = running ] || fail "a refused apply should leave the stacks alone"

  # The healthchecks reach Prometheus, for dashboards and alerts.
  for _ in $(seq 1 12); do
    healthy=$(prom_series "container_health_state{kind=\"app\", project=\"shop\", service=~\"db|api|web\", env=\"prod\"} == 1")
    [ "$healthy" = 3 ] && break
    sleep 5
  done
  [ "$healthy" = 3 ] || fail "db, api and web (tcp) should be healthy in Prometheus, $healthy are"
  echo "ok: db, then api, then web, each once what it uses was ready, with no restart; a provider without a healthcheck is refused"'

step reconciler "the reconciler: a change waits for what it needs, a late provider is handled" '
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.$1 "$2"; }
  app() { on $1 "docker inspect -f {{.State.Status}}/{{.Id}}/{{.RestartCount}} shop-$2-prod-app-1" 2>/dev/null; }
  expect_running() { # expect_running <octet> <service> <timeout-seconds>
    _end=$(( $(date +%s) + $3 ))
    until app $1 $2 | grep -q "^running/"; do
      [ "$(date +%s)" -ge "$_end" ] && fail "$2 did not come back by itself: $(app $1 $2)"
      sleep 10
    done
  }
  cd /work/shop
  urbex status prod | grep -q "Reconciler: running, last heard from .* ago\.$" || fail "the reconciler should have run lately: $(urbex status prod | grep -A2 Reconciler)"
  # Its lines reach Loki, and Grafana alerts on them: when they stop
  # coming, and on what it holds back.
  [ "$(loki_lines "{kind=\"platform\", service=\"komodo\", source=\"urbex-reconcile\"}")" -gt 0 ] || fail "no line of the reconciler in Loki"
  for uid in urbex-reconcile-not-running urbex-reconcile-errors; do
    curl -sf -u "admin:$(cred grafanaAdminPassword)" http://$NET.204:3000/api/v1/provisioning/alert-rules/$uid >/dev/null || fail "Grafana lacks the alert rule $uid"
  done

  # 1. A change to api while db is down: the preflight keeps the running
  # api (compose would have replaced it with one waiting for db), and the
  # reconciler deploys the change once db is back.
  before=$(app 213 api)
  on 212 "docker stop shop-db-prod-app-1" >/dev/null
  sleep 6
  cd /work/gitops && git pull -q "$(gitops_remote)" main 2>/dev/null
  echo "RECONCILE_MARK=1" >>environments/prod/shop/api/config.env
  git commit -qam "Change api while db is down" && git push -q "$(gitops_remote)" HEAD:main 2>/dev/null
  # Longer than the preflight waits for db (110 s), from the push on.
  for _ in $(seq 1 30); do
    [ "$(app 213 api)" = "$before" ] || fail "api was touched while db was down: $before -> $(app 213 api)"
    sleep 5
  done
  on 212 "docker start shop-db-prod-app-1" >/dev/null
  # The reconciler deploys it within a minute or two, unless the GitOps
  # Procedure (every quarter of an hour) happens to run first: either way
  # the change lands.
  _deadline=$(( $(date +%s) + 360 ))
  until [ "$(on 213 "docker exec shop-api-prod-app-1 printenv RECONCILE_MARK" 2>/dev/null)" = 1 ]; do
    [ "$(date +%s)" -ge "$_deadline" ] && fail "the change to api was not deployed once db was back; the reconciler: $(reconciler_runs | head -n 3)"
    sleep 10
  done

  # 2. api gone while db is down; db back later than api would wait: the
  # reconciler brings api back, through its wait, once db is ready. Only
  # its runs from now on count: the change above logged the same success.
  since=$(date +%s)000
  on 212 "docker stop shop-db-prod-app-1" >/dev/null
  on 213 "docker rm -f shop-api-prod-app-1" >/dev/null
  sleep 150
  [ -z "$(app 213 api)" ] || fail "api should stay down while db is: $(app 213 api)"
  reconciler_runs | head -n 1 | grep -q "shop-api-prod: waiting for shop-db-prod" || fail "the reconciler should hold api for db: $(reconciler_runs | head -n 1)"
  on 212 "docker start shop-db-prod-app-1" >/dev/null
  expect_running 213 api 360
  expect_reconciler "shop-api-prod: missing - DeployStack started" 60 "$since"
  expect_reconciler "shop-api-prod: the deploy started earlier succeeded" 240 "$since"
  [ "$(app 213 api | cut -d/ -f3)" = 0 ] || fail "api restarted: $(app 213 api)"

  # What the reboot, next, must not recreate.
  on 213 "docker inspect -f {{.Id}} shop-api-prod-app-1" >/work/api-before-reboot
  on 214 "docker inspect -f {{.Id}} shop-web-prod-app-1" >/work/web-before-reboot
  # The runs the next step looks at: from the reboot on.
  date +%s000 >/work/reboot-at
  echo "ok: a change waited for db and a late db was handled, with no deploy on what was not ready"'

# The node of shop reboots: its LXCs are down for a while - long enough
# for the reconciler to run twice without reaching their Periphery - then
# start again, with Docker, Periphery and the applications. One restart
# is no crash loop, and a Stack on an unreachable server is left alone.
prep_reboot() {
  podman stop -t 10 e2e-shop-db-prod e2e-shop-api-prod e2e-shop-web-prod >/dev/null
  sleep 150
  podman start e2e-shop-db-prod e2e-shop-api-prod e2e-shop-web-prod >/dev/null
  for m in db api web; do
    podman exec e2e-shop-$m-prod sh -c "printf 'nameserver $NET.202\n' >/etc/resolv.conf"
  done
  podman exec e2e-shop-db-prod sh -c 'mount --bind /srv/volumes/db/data /srv/volumes/db/data'
}

step reboot "the reconciler: a reboot of the node is no crash loop, a crash loop is" '
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.$1 "$2"; }
  app() { on $1 "docker inspect -f {{.State.Status}}/{{.Id}}/{{.RestartCount}} shop-$2-prod-app-1" 2>/dev/null; }
  expect_running() { # expect_running <octet> <service> <timeout-seconds>
    _end=$(( $(date +%s) + $3 ))
    until app $1 $2 | grep -q "^running/"; do
      [ "$(date +%s)" -ge "$_end" ] && fail "$2 did not come back by itself: $(app $1 $2)"
      sleep 10
    done
  }
  cd /work/shop

  # 3. After the reboot, the applications come back by themselves: the
  # runs while their servers were unreachable leave them alone, and the
  # runs that see them back do not fail, call nothing a crash loop and
  # deploy nothing - api and web are the containers they were.
  _deadline=$(( $(date +%s) + 180 ))
  until [ "$(on 212 "docker inspect -f {{.State.Health.Status}} shop-db-prod-app-1" 2>/dev/null)" = healthy ]; do
    [ "$(date +%s)" -ge "$_deadline" ] && fail "db did not come back healthy after the reboot: $(app 212 db)"
    sleep 5
  done
  expect_running 213 api 60
  expect_running 214 web 60
  # Five runs from then: the ones that see them back, and well past the
  # two they stay unstable for; and the runs while they were down, all
  # from the reboot on (the last run before it may still deploy).
  sleep 300
  runs=$(reconciler_runs "$(cat /work/reboot-at)")
  if echo "$runs" | grep -q "^FAILED"; then fail "a run failed after a reboot: $runs"; fi
  if echo "$runs" | grep -q "crash loop"; then fail "a reboot was called a crash loop: $runs"; fi
  if echo "$runs" | grep -q "DeployStack"; then fail "a reboot should deploy nothing: $runs"; fi
  echo "$runs" | grep -q "its server is unreachable: left alone" || fail "the runs during the reboot should leave the Stacks alone: $runs"
  if urbex status prod | grep -q "crash loop"; then fail "urbex status calls a reboot a crash loop: $(urbex status prod | grep -A3 Reconciler)"; fi
  [ "$(on 213 "docker inspect -f {{.Id}} shop-api-prod-app-1")" = "$(cat /work/api-before-reboot)" ] || fail "api was recreated after the reboot"
  [ "$(on 214 "docker inspect -f {{.Id}} shop-web-prod-app-1")" = "$(cat /work/web-before-reboot)" ] || fail "web was recreated after the reboot"

  # 4. api in a crash loop: web, gone, is not deployed on it, and the runs
  # fail - Komodo shows it; once api stays up, web comes back.
  on 214 "docker rm -f shop-web-prod-app-1" >/dev/null
  on 213 "for i in \$(seq 1 18); do docker exec shop-api-prod-app-1 kill 1 2>/dev/null; sleep 10; done" &
  killer=$!
  expect_reconciler "shop-api-prod is restarting (crash loop): what uses it waits" 240
  reconciler_runs | grep "crash loop" | head -n 1 | grep -q "^FAILED" || fail "a run that sees a crash loop should fail"
  [ -z "$(app 214 web)" ] || fail "web should not be deployed on a crash-looping api: $(app 214 web)"
  wait $killer
  expect_running 214 web 480
  echo "ok: a reboot of the node alerted and deployed nothing; a crash-looping api held web back and failed the runs"'

step reconciler-destroy "the reconciler: an environment destroyed is no longer looked after, its graph read by name" '
  cd /work/shop
  [ -n "$(komodo_variable URBEX_GRAPH_SHOP_PROD)" ] || fail "the graph of shop prod should be in Komodo"
  urbex destroy prod --delete-data >/tmp/destroy.log 2>&1 || { cat /tmp/destroy.log; fail "destroy prod of the linked stack failed"; }
  [ -z "$(komodo_variable URBEX_GRAPH_SHOP_PROD)" ] || fail "destroy should remove the graph of shop prod"
  # The next run reads no graph: hello prod, still there, has no links,
  # so the variable it asks for by name does not exist.
  _deadline=$(( $(date +%s) + 180 ))
  until reconciler_runs | head -n 1 | grep -qF "0 environment(s) with links: nothing to do."; do
    [ "$(date +%s)" -ge "$_deadline" ] && fail "the reconciler still looks after shop prod: $(reconciler_runs | head -n 1)"
    sleep 10
  done
  latest=$(reconciler_runs | head -n 1)
  echo "$latest" | grep -q "^ok " || fail "the run after the destroy failed: $latest"
  if echo "$latest" | grep -q "shop-"; then fail "the run after the destroy still names shop: $latest"; fi
  echo "ok: the graph went with the environment, and the reconciler found no other"'

# shop prod went with its destroy, and its addresses (.212-.214) with it:
# the group first, in the manifest's order, then solo.
prep_group() {
  forget_project site site-web-prod
  forget_project shop shop-db-prod shop-api-prod shop-web-prod
  forget_project box box-pair-prod box-solo-prod
  machine box-pair-prod 212
  machine box-solo-prod 213
  printf '%s\n' box-pair-prod box-solo-prod >>"$WORK/pve-containers.txt"
}
step group "an LXC group: two applications on one machine, each with its own Stack, name and port" '
  cd /work/box
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply prod of the grouped stack failed"; }
  cat /tmp/apply.log
  expect_http http://$NET.212/ "Welcome to nginx" 5
  expect_http http://$NET.212:8081/ "Hostname" 5
  expect_http http://$NET.213/ "Caddy" 5
  [ "$(technitium_record web.box.urbex.urbex.test)" = "$NET.212" ] || fail "web should resolve to the group machine"
  [ "$(technitium_record who.box.urbex.urbex.test)" = "$NET.212" ] || fail "who should resolve to the group machine"
  [ "$(technitium_record solo.box.urbex.urbex.test)" = "$NET.213" ] || fail "solo should resolve to its own machine"
  servers=$(komodo_names Servers)
  echo "$servers" | grep -qw box-pair-prod || fail "no Komodo server for the group: $servers"
  if echo "$servers" | grep -qE "box-(web|who)-prod"; then fail "the grouped applications should have no server of their own: $servers"; fi
  for st in box-web-prod box-who-prod box-solo-prod; do
    [ "$(komodo_stack_state $st)" = running ] || fail "stack $st: $(komodo_stack_state $st)"
  done
  [ "$(komodo_stack_state urbex-telemetry-box-pair-prod)" = running ] || fail "the group machine should have one telemetry agent"
  python3 -c "import json,sys; d=json.load(open(sys.argv[1]))[\"entries\"]; assert \"box-pair-prod\" in d and \"box-web-prod\" not in d, list(d)" /work/gitops/state/allocations.json || fail "the ledger should hold the group machine, not its applications"

  # who moves to the machine of solo and back: it runs on one machine at a
  # time, and web, on the one it leaves, is left alone
  # (urbforge/urbex-cli#250).
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.212 "$1"; }
  on_solo() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.213 "$1"; }
  web=$(on "docker inspect -f {{.State.StartedAt}} box-web-prod-app-1")
  sed "/- name: who/,/- name: solo/s/lxc: pair/lxc: solo/; /- name: solo/a\\    lxc: solo" urbex.yaml >/tmp/moved.yaml
  urbex plan prod --file /tmp/moved.yaml >/tmp/plan.log 2>&1 || { cat /tmp/plan.log; fail "plan with who moved failed"; }
  grep -q "who moves from box-pair-prod to box-solo-prod" /tmp/plan.log || { cat /tmp/plan.log; fail "plan should say that who moves"; }
  [ -n "$(on "docker ps -q --filter name=box-who-prod")" ] || fail "plan took who down"
  urbex apply prod --file /tmp/moved.yaml >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply with who moved failed"; }
  [ -z "$(on "docker ps -aq --filter name=box-who-prod")" ] || fail "who still has a container on the machine it left: $(on "docker ps -a")"
  expect_http http://$NET.213:8081/ "Hostname" 5
  expect_http http://$NET.213/ "Caddy" 5
  [ "$(technitium_record who.box.urbex.urbex.test)" = "$NET.213" ] || fail "who should resolve to its new machine"
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply with who back failed"; }
  [ -z "$(on_solo "docker ps -aq --filter name=box-who-prod")" ] || fail "who still has a container on the machine of solo: $(on_solo "docker ps -a")"
  expect_http http://$NET.212:8081/ "Hostname" 5
  [ "$(on "docker inspect -f {{.State.StartedAt}} box-web-prod-app-1")" = "$web" ] || fail "web was restarted by a move"
  # The copy a move made with an older urbex left there: gone below.
  on_solo "printf \"services:\\n  app:\\n    image: docker.io/library/caddy:2.10\\n\" | docker compose -p box-who-prod -f - up -d" >/dev/null 2>&1 || fail "starting an old copy of who failed"

  # who leaves urbex.yaml: plan names it, apply removes what it has and
  # leaves web, on the same machine, alone (urbforge/urbex-cli#248).
  sed "/- name: who/,/- name: solo/{/- name: solo/!d}" urbex.yaml >/tmp/box.yaml
  urbex plan prod --file /tmp/box.yaml >/tmp/plan.log 2>&1 || { cat /tmp/plan.log; fail "plan without who failed"; }
  grep -q "who is no longer in urbex.yaml: apply deletes its container and Komodo Stack box-who-prod" /tmp/plan.log || { cat /tmp/plan.log; fail "plan should name who and what goes with it"; }
  expect_http http://$NET.212:8081/ "Hostname" 5
  urbex apply prod --file /tmp/box.yaml >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply without who failed"; }
  [ -z "$(on "docker ps -aq --filter name=box-who-prod")" ] || fail "who still has a container: $(on "docker ps -a")"
  [ -z "$(on_solo "docker ps -aq --filter name=box-who-prod")" ] || fail "the old copy of who is still there: $(on_solo "docker ps -a")"
  if komodo_names Stacks | grep -qw box-who-prod; then fail "who still has a Stack"; fi
  test ! -e /work/gitops/environments/prod/box/who || fail "who still has its folder in the gitops repo"
  [ -z "$(technitium_record who.box.urbex.urbex.test)" ] || fail "who still has its internal dns record"
  [ "$(on "docker inspect -f {{.State.StartedAt}} box-web-prod-app-1")" = "$web" ] || fail "web was restarted"
  expect_http http://$NET.212/ "Welcome to nginx" 5
  [ "$(technitium_record web.box.urbex.urbex.test)" = "$NET.212" ] || fail "web lost its internal dns record"
  urbex destroy prod >/tmp/destroy.log 2>&1 || { cat /tmp/destroy.log; fail "destroy of the grouped stack failed"; }
  echo "ok: the group is one machine, its applications each a Stack and a name; one that moves runs on one machine only, one removed from urbex.yaml goes, the other stays up"'

prep_network() {
  forget_project site site-web-prod
  forget_project shop shop-db-prod shop-api-prod shop-web-prod
  forget_project box box-pair-prod box-solo-prod
  forget_project vpn vpn-net-prod
  machine vpn-net-prod 212
  echo vpn-net-prod >>"$WORK/pve-containers.txt"
}
step network "a shared network: who and gw on net's network, gw recreated without who losing it, back after net restarts" '
  cd /work/vpn
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.212 "$1"; }
  started() { on "docker inspect -f {{.State.StartedAt}} $1"; }
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply prod of the shared network failed"; }
  cat /tmp/apply.log
  expect_http http://$NET.212/ "Caddy" 5
  expect_http http://$NET.212:8081/ "Hostname" 5
  net=$(on "docker inspect -f {{.Id}} vpn-gw-prod-net-1")
  for c in vpn-gw-prod-app-1 vpn-who-prod-app-1; do
    [ "$(on "docker inspect -f {{.HostConfig.NetworkMode}} $c")" = "container:$net" ] || fail "$c should be on net'"'"'s network: $(on "docker inspect -f {{.HostConfig.NetworkMode}} $c")"
  done
  on "docker inspect -f {{.HostConfig.CapAdd}} vpn-gw-prod-app-1" | grep -q NET_ADMIN || fail "gw should have NET_ADMIN"
  on "docker port vpn-gw-prod-net-1" | grep -q "^8081/tcp" || fail "net should publish who'"'"'s port: $(on "docker port vpn-gw-prod-net-1")"
  [ "$(komodo_stack_state vpn-gw-prod)" = running ] && [ "$(komodo_stack_state vpn-who-prod)" = running ] || fail "both stacks should run"

  # gw recreated, as a new version does: who keeps the network, untouched.
  who=$(started vpn-who-prod-app-1)
  on "cd /etc/komodo/stacks/vpn-gw-prod/environments/prod/vpn/gw && docker compose -p vpn-gw-prod --env-file version.env up -d --force-recreate --no-deps app" >/dev/null 2>&1 || fail "recreating gw failed"
  expect_http http://$NET.212/ "Caddy" 60
  expect_http http://$NET.212:8081/ "Hostname" 5
  [ "$(started vpn-who-prod-app-1)" = "$who" ] || fail "who should not need a restart when gw is recreated"

  # net restarts, as after a reboot: rejoin puts gw and who back on it.
  on "docker restart vpn-gw-prod-net-1" >/dev/null
  _deadline=$(( $(date +%s) + 120 ))
  until [ "$(started vpn-who-prod-app-1)" != "$who" ]; do
    [ "$(date +%s)" -ge "$_deadline" ] && fail "who was not restarted after net: $(on "docker logs vpn-gw-prod-rejoin-1 2>&1 | tail -n 5")"
    sleep 5
  done
  expect_http http://$NET.212/ "Caddy" 60
  expect_http http://$NET.212:8081/ "Hostname" 60
  on "docker logs vpn-gw-prod-rejoin-1 2>&1" | grep -q "vpn-who-prod-app-1: joining vpn-gw-prod-net-1" || fail "rejoin should say what it restarted"
  urbex destroy prod >/tmp/destroy.log 2>&1 || { cat /tmp/destroy.log; fail "destroy of the shared network failed"; }
  echo "ok: who and gw share net'"'"'s network, gw is recreated without who noticing, and both are back after net restarts"'

step technitium "Technitium down: doctor says so and what breaks, Grafana alerts, and both clear once it answers again" '
  # urbex-cli#185: Technitium is every LXC s only nameserver.
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.202 "$1"; }
  pass=$(cred grafanaAdminPassword)
  # alert_state: the Grafana state of the rule (inactive, pending, firing).
  alert_state() {
    curl -s -u "admin:$pass" http://$NET.204:3000/api/prometheus/grafana/api/v1/rules | python3 -c "
import json, sys
for g in json.load(sys.stdin)[\"data\"][\"groups\"]:
    for r in g[\"rules\"]:
        if r[\"name\"] == \"Technitium is not answering\":
            print(r[\"state\"])
"
  }
  urbex doctor >/tmp/doctor.log 2>&1 || true
  grep -qE "^  ok +internal names +git.urbex.urbex.test -> $NET.200" /tmp/doctor.log || fail "doctor should resolve the forge through Technitium: $(grep -A1 -E "internal names|technitium" /tmp/doctor.log)"
  grep -qE "^  ok +external names" /tmp/doctor.log || fail "doctor should resolve an external name through Technitium: $(grep -A1 "external names" /tmp/doctor.log)"
  for _ in $(seq 1 24); do
    [ "$(prom_series "probe_success{job=\"technitium\"} == 1")" = 2 ] && break
    sleep 5
  done
  [ "$(prom_series "probe_success{job=\"technitium\"} == 1")" = 2 ] || fail "Prometheus should have both probes of Technitium, succeeding"
  [ "$(alert_state)" = inactive ] || fail "the Technitium alert should be provisioned and inactive, is \"$(alert_state)\""

  on "cd /opt/urbex && docker compose stop technitium" >/dev/null 2>&1 || fail "stopping Technitium failed"
  stopped=$(date +%s)
  trap "on \"cd /opt/urbex && docker compose start technitium\" >/dev/null 2>&1" EXIT
  urbex doctor >/tmp/doctor.log 2>&1 || true
  sed -n "/^dns:/,/^\$/p" /tmp/doctor.log
  grep -qE "^  fail +technitium +doesn.t answer at $NET.202:53.*only nameserver" /tmp/doctor.log || fail "doctor should say Technitium is down and every machine depends on it: $(grep -A1 -E "^dns:" /tmp/doctor.log; grep -A1 technitium /tmp/doctor.log)"
  grep -q "docker compose up -d" /tmp/doctor.log || fail "doctor should say how to start it again"
  _deadline=$(( $(date +%s) + 480 ))
  until [ "$(alert_state)" = firing ]; do
    [ "$(date +%s)" -ge "$_deadline" ] && fail "the Technitium alert should fire within 8 minutes, is \"$(alert_state)\" (probes: $(prom_series "probe_success{job=\"technitium\"} == 0") failing)"
    [ -n "$(on "cd /opt/urbex && docker compose ps -q technitium")" ] && fail "something started Technitium again before the alert fired"
    sleep 15
  done
  fired=$(date +%s)
  echo "ok: doctor says Technitium is down; the alert fired $(( fired - stopped ))s after it stopped"

  on "cd /opt/urbex && docker compose start technitium" >/dev/null 2>&1 || fail "starting Technitium failed"
  trap - EXIT
  # The whole report never passes here: the Proxmox API is a stub. The
  # dns group does.
  dns_ok() { urbex doctor >/tmp/doctor.log 2>&1; grep -qE "^  ok +internal names" /tmp/doctor.log && grep -qE "^  ok +external names" /tmp/doctor.log; }
  for _ in $(seq 1 24); do
    dns_ok && break
    sleep 5
  done
  dns_ok || fail "doctor should resolve both names once Technitium answers again: $(grep -A1 -E "^  [a-z]+ +(technitium|internal names|external names)" /tmp/doctor.log)"
  _deadline=$(( $(date +%s) + 300 ))
  until [ "$(alert_state)" = inactive ]; do
    [ "$(date +%s)" -ge "$_deadline" ] && fail "the Technitium alert should resolve within 5 minutes, is \"$(alert_state)\""
    sleep 15
  done
  echo "ok: doctor resolves through Technitium, fails while it is down and passes again; Grafana s alert fired and resolved ($(( $(date +%s) - fired ))s after it fired)"'

step backups "backups, the file layer: once its share is bound, restic copies the forge, Komodo and Keycloak; switched off, it goes without touching them" '
  gitea() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.200 "$1"; }
  # The share on the node and the target in it, kept only for this step.
  grep -q "^backups:" /work/gitops/urbex.platform.yaml ||
    printf "storage:\n  shares:\n    nas:\n      path: /mnt/pve/e2e-nas\nbackups:\n  files:\n    target: share:nas/urbex\n" >>/work/gitops/urbex.platform.yaml
  # From scratch, also when run again: no binding, no repository, no
  # password yet.
  rm -rf /work/pve-lxc-9000.json /work/pve-lxc-9001.json /work/pve-lxc-9003.json /work/node-share/urbex
  sed -i "/^backupPassword:/d" /work/home/.urbex/credentials.yaml
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap with the file layer failed"; }
  for vmid in 9000 9001 9003; do
    grep -q "pct set $vmid -mp0 /mnt/pve/e2e-nas,mp=/mnt/urbex-backup" /tmp/bootstrap.log || fail "no pct set for $vmid: $(grep -A4 "share isn" /tmp/bootstrap.log)"
  done
  grep -q "pct set 9002" /tmp/bootstrap.log && fail "Technitium has no data to back up"
  [ -n "$(cred backupPassword)" ] || fail "no backup password was generated"
  grep -qF "$(cred backupPassword)" /tmp/bootstrap.log || fail "the backup password should be shown once"
  [ -z "$(komodo_stack_state urbex-backup-gitea)" ] || fail "the file layer should wait for its share"
  [ -e /work/node-share/urbex/urbex.platform.yaml ] && fail "no copy next to the backups before the share is bound"

  # The operator binds the share into the three LXCs.
  for vmid in 9000 9001 9003; do
    echo "{\"mp0\": \"/mnt/pve/e2e-nas,mp=/mnt/urbex-backup\"}" >/work/pve-lxc-$vmid.json
  done
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap with the share bound failed"; }
  grep -qF "$(cred backupPassword)" /tmp/bootstrap.log && fail "the backup password should be shown only the first time"
  grep -q "restic to share:nas/urbex" /tmp/bootstrap.log || fail "bootstrap should say the file layer runs: $(grep Backups /tmp/bootstrap.log)"
  for svc in gitea komodo keycloak; do
    [ "$(komodo_stack_state urbex-backup-$svc)" = running ] || fail "urbex-backup-$svc should run: $(komodo_stack_state urbex-backup-$svc)"
  done
  [ "$(komodo_variable URBEX_BACKUP_REPOSITORY)" = /repo/urbex ] || fail "repository variable: $(komodo_variable URBEX_BACKUP_REPOSITORY)"
  # The copy next to the backups, for bootstrap --restore (#123).
  cmp -s /work/node-share/urbex/urbex.platform.yaml /work/gitops/urbex.platform.yaml || fail "urbex.platform.yaml should be copied next to the backups"
  head -n 1 /work/node-share/urbex/urbex.credentials.age | grep -qx -- "-----BEGIN AGE ENCRYPTED FILE-----" || fail "the credentials copy should be there, encrypted"
  grep -qF "$(cred forgeAdminPassword)" /work/node-share/urbex/urbex.credentials.age && fail "the credentials copy must not be in clear"

  # Two runs: a snapshot per machine each, in the one repository.
  for run in 1 2; do
    out=$(run_action urbex-backup)
    case "$out" in ok*) ;; *) fail "backup run $run: $out" ;; esac
  done
  [ -f /work/node-share/urbex/config ] || fail "no restic repository in the share"
  hosts=$(gitea "docker exec urbex-backup-restic-1 restic snapshots --json" | python3 -c "import json, sys; print(*sorted(set(s[\"hostname\"] for s in json.load(sys.stdin))))")
  [ "$hosts" = "urbex-gitea urbex-keycloak urbex-komodo" ] || fail "the three machines should share one repository, the forge sees: $hosts"
  # The retention, run from one Stack, covers every machine.
  forgets=$(gitea "docker exec urbex-backup-restic-1 restic forget --dry-run --json --tag platform --group-by host,tags --keep-daily 7 --keep-weekly 4 --keep-monthly 6" | python3 -c "import json, sys; print(*sorted(g[\"host\"] for g in json.load(sys.stdin)))")
  [ "$forgets" = "urbex-gitea urbex-keycloak urbex-komodo" ] || fail "the retention should cover the three machines, covers: $forgets"
  files=$(for h in urbex-gitea urbex-keycloak urbex-komodo; do gitea "docker exec urbex-backup-restic-1 restic ls latest --host $h"; done)
  printf "%s\n" "$files" | grep -qx "/data/gitea/urbex-dumps/gitea.db" || fail "the forge'"'"'s SQLite copy is not in the backup"
  printf "%s\n" "$files" | grep -qx "/data/keycloak/keycloak.dump" || fail "Keycloak'"'"'s dump is not in the backup"
  printf "%s\n" "$files" | grep -q "^/data/komodo/." || fail "Komodo'"'"'s database backup is not in the backup"
  # credentials.yaml, without the main Proxmox and Cloudflare tokens.
  creds=$(gitea "docker exec urbex-backup-restic-1 restic dump latest /data/credentials/credentials.yaml --host urbex-komodo")
  printf "%s\n" "$creds" | grep -q "^forgeAdminPassword: " || fail "credentials.yaml is not in the backup"
  printf "%s\n" "$creds" | grep -qE "^(proxmoxToken|cloudflareToken):" && fail "the main tokens should stay out of the backup"
  urbex doctor >/tmp/doctor.log 2>&1 || true
  grep -q "ok .*file layer" /tmp/doctor.log || fail "doctor should say the file layer runs: $(grep -A1 "file layer" /tmp/doctor.log)"
  grep -q "warn .*backup secrets" /tmp/doctor.log || fail "doctor should warn until the secrets are stored"

  # The monitoring (urbex-cli#124): each machine s last snapshot in the
  # state, in the metrics file Komodo s telemetry agent sends, in
  # Prometheus, in urbex status and doctor; the alerts are provisioned.
  komodo_variable URBEX_BACKUP_STATE | python3 -c "
import json, sys
s = json.load(sys.stdin)
assert s[\"run\"][\"ok\"], s[\"run\"]
files = {m: l[\"files\"] for m, l in s[\"machines\"].items() if \"files\" in l}
assert sorted(files) == [\"urbex-gitea\", \"urbex-keycloak\", \"urbex-komodo\"], s
assert all(f.get(\"last\", 0) > 0 and f.get(\"size\", 0) > 0 for f in files.values()), s
" || fail "the backup state should have a snapshot of each machine: $(komodo_variable URBEX_BACKUP_STATE)"
  metrics=$(ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.201 cat /etc/komodo/metrics/urbex-backup.prom)
  printf "%s\n" "$metrics" | grep -q "^urbex_backup_last_success_timestamp_seconds{machine=\"urbex-gitea\",layer=\"files\"} [0-9]" || fail "no metrics file on Komodo s LXC: $metrics"
  printf "%s\n" "$metrics" | grep -qx "urbex_backup_last_run_success 1" || fail "the metrics should say the last run succeeded: $metrics"
  for _ in $(seq 1 24); do
    seen=$(prom_series "urbex_backup_last_success_timestamp_seconds{layer=\"files\", host=\"urbex-komodo\"}")
    [ "$seen" = 3 ] && break
    sleep 5
  done
  [ "$seen" = 3 ] || fail "Prometheus should have the last backup of the three machines, has $seen"
  [ "$(prom_series "urbex_backup_last_run_success == 1")" = 1 ] || fail "Prometheus should have the last run, succeeded"
  urbex status >/tmp/status.log 2>&1 || { cat /tmp/status.log; fail "urbex status failed"; }
  for h in urbex-gitea urbex-keycloak urbex-komodo; do
    grep -qE "^  $h +files +[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9:]{5}  [0-9.]+ [KMG]?B$" /tmp/status.log || fail "urbex status should show the last backup of $h: $(grep -A6 "^Backups" /tmp/status.log)"
  done
  grep -q "^  last run .*: ok$" /tmp/status.log || fail "urbex status should show the last run: $(grep -A6 "^Backups" /tmp/status.log)"
  grep -q "ok .*last backups.*3 backups of files" /tmp/doctor.log || fail "doctor should say the last backups are fine: $(grep "last backups" /tmp/doctor.log)"
  pass=$(cred grafanaAdminPassword)
  for uid in urbex-backup-stale urbex-backup-failed; do
    curl -sf -u "admin:$pass" http://$NET.204:3000/api/v1/provisioning/alert-rules/$uid >/dev/null || fail "Grafana lacks the alert $uid"
  done

  # Switched off: its Stacks and variables go; the forge, Komodo and
  # Keycloak stay up - the Stacks are a compose project of their own.
  sed -i "/^storage:/,\$d" /work/gitops/urbex.platform.yaml
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap with the file layer off failed"; }
  for svc in gitea komodo keycloak; do
    [ -z "$(komodo_stack_state urbex-backup-$svc)" ] || fail "urbex-backup-$svc should be gone"
  done
  [ -z "$(komodo_variable URBEX_BACKUP_PASSWORD)" ] || fail "the password should be gone from Komodo"
  [ -n "$(cred backupPassword)" ] || fail "the workspace keeps the backup password"
  expect_status $GITEA/api/v1/version 200
  expect_status http://$NET.203:8080/ 302
  [ "$(komodo_stack_state urbex-gitea)" = running ] || fail "the forge should still run"
  rm -f /work/pve-lxc-9000.json /work/pve-lxc-9001.json /work/pve-lxc-9003.json
  echo "ok: the file layer waits for its share, copies the forge, Komodo and Keycloak with their dumps and credentials.yaml (without the main tokens) into one repository, its retention covers every machine, each machine s last backup reaches the state, Prometheus, status and doctor, and it goes without touching them"'


step restore-platform "restore platform: the forge, Komodo and Keycloak back to one backup run, from the file layer; bootstrap brings the GitOps repo's newer commits back" '
  # Keycloak'"'"'s admin API, as the e2e reads it in keycloak_realm.
  kc() { token=$(curl -s -X POST "http://$NET.203:8080/realms/master/protocol/openid-connect/token" \
      -d grant_type=password -d client_id=admin-cli -d username=admin --data-urlencode "password=$(cred keycloakAdminPassword)" |
      python3 -c "import json,sys; print(json.load(sys.stdin)[\"access_token\"])")
    curl -s -o /dev/null -w "%{http_code}" -X "$1" -H "Authorization: Bearer $token" -H "content-type: application/json" "http://$NET.203:8080/admin/realms$2" ${3:+-d "$3"}; }
  repo_status() { curl -s -o /dev/null -w "%{http_code}" -H "authorization: token $(cred forgeToken)" "$GITEA/api/v1/repos/urbex/$1"; }
  # The commit made after the backup, left by an earlier run, goes first:
  # bootstrap would push it before the backup.
  if [ -e /work/gitops/restore-newer.txt ]; then
    (cd /work/gitops && git rm -q restore-newer.txt && git commit -qm "e2e: cleanup") || fail "could not remove restore-newer.txt"
  fi
  # The file layer on a share, as the backups step sets it up.
  grep -q "^backups:" /work/gitops/urbex.platform.yaml ||
    printf "storage:\n  shares:\n    nas:\n      path: /mnt/pve/e2e-nas\nbackups:\n  files:\n    target: share:nas/urbex\n" >>/work/gitops/urbex.platform.yaml
  for vmid in 9000 9001 9003; do
    echo "{\"mp0\": \"/mnt/pve/e2e-nas,mp=/mnt/urbex-backup\"}" >/work/pve-lxc-$vmid.json
  done
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap with the file layer failed"; }
  # Before the backup: what must come back. After it: what must go -
  # gone before the backup too, also when an earlier run left it.
  komodo_api write/DeleteVariable "{\"name\": \"URBEX_RESTORE_GONE\"}" >/dev/null
  gitea_api DELETE /repos/urbex/restore-gone >/dev/null
  kc DELETE /restore-gone >/dev/null
  gitea_api POST /orgs/urbex/repos "{\"name\": \"restore-kept\"}" >/dev/null
  [ "$(kc POST "" "{\"realm\": \"restore-kept\", \"enabled\": true}")" = 201 ] || [ "$(keycloak_realm restore-kept)" = 200 ] || fail "could not create the realm restore-kept"
  out=$(run_action urbex-backup)
  case "$out" in ok*) ;; *) fail "backup run: $out" ;; esac
  gitea_api DELETE /repos/urbex/restore-kept >/dev/null
  gitea_api POST /orgs/urbex/repos "{\"name\": \"restore-gone\"}" >/dev/null
  [ "$(kc DELETE /restore-kept)" = 204 ] || fail "could not delete the realm restore-kept"
  [ "$(kc POST "" "{\"realm\": \"restore-gone\", \"enabled\": true}")" = 201 ] || fail "could not create the realm restore-gone"
  komodo_api write/CreateVariable "{\"name\": \"URBEX_RESTORE_GONE\", \"value\": \"after the backup\"}" >/dev/null
  [ "$(komodo_variable URBEX_RESTORE_GONE)" = "after the backup" ] || fail "could not create the Komodo variable"
  date +%s%N >/work/gitops/restore-newer.txt
  (cd /work/gitops && git add restore-newer.txt && git commit -qm "e2e: a commit after the backup" && git push -q "$(gitops_remote)" HEAD:main) || fail "could not push to the GitOps repo"

  # Without --yes: what it would restore, nothing restored.
  urbex restore platform >/tmp/restore.log 2>&1 || { cat /tmp/restore.log; fail "restore platform without --yes failed"; }
  grep -q "Run again with --yes" /tmp/restore.log || fail "restore without --yes should ask for it: $(cat /tmp/restore.log)"
  for svc in gitea komodo keycloak; do grep -q "^  $svc .*snapshot" /tmp/restore.log || fail "no snapshot of $svc picked: $(cat /tmp/restore.log)"; done
  [ "$(komodo_variable URBEX_RESTORE_GONE)" = "after the backup" ] || fail "nothing should be restored without --yes"

  urbex restore platform --yes >/tmp/restore.log 2>&1 || { cat /tmp/restore.log; fail "restore platform failed"; }
  grep -q "^Restored gitea, komodo, keycloak" /tmp/restore.log || fail "restore should say it restored the three: $(tail -5 /tmp/restore.log)"
  [ "$(repo_status restore-kept)" = 200 ] || fail "the forge should have the repo of before the backup back"
  [ "$(repo_status restore-gone)" = 404 ] || fail "the forge should not have the repo made after the backup"
  [ "$(keycloak_realm restore-kept)" = 200 ] || fail "Keycloak should have the realm of before the backup back"
  [ "$(keycloak_realm restore-gone)" = 404 ] || fail "Keycloak should not have the realm made after the backup"
  [ -z "$(komodo_variable URBEX_RESTORE_GONE)" ] || fail "Komodo should not have the variable made after the backup"
  # restore waits until Komodo knows the Stacks'"'"' state (#188); polled
  # anyway, as the bootstrap step does, for a Stack still starting.
  for svc in gitea keycloak; do
    state=""
    for _ in $(seq 1 12); do
      state=$(komodo_stack_state urbex-$svc)
      [ "$state" = running ] && break
      sleep 5
    done
    [ "$state" = running ] || fail "the $svc Stack should run, is: ${state:-missing}"
  done
  gitea_api GET /repos/urbex/gitops/contents/restore-newer.txt | grep -q "\"name\"" && fail "the GitOps repo on the forge should be as of the backup"

  # bootstrap pushes the working copy'"'"'s newer commits back.
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap after the restore failed"; }
  gitea_api GET /repos/urbex/gitops/contents/restore-newer.txt | grep -q "\"name\"" || fail "bootstrap should push the newer commit back to the forge"

  # Clean up, and the file layer off again, as the backups step leaves it.
  gitea_api DELETE /repos/urbex/restore-kept >/dev/null
  kc DELETE /restore-kept >/dev/null
  (cd /work/gitops && git rm -q restore-newer.txt && git commit -qm "e2e: cleanup") || fail "could not remove restore-newer.txt"
  sed -i "/^storage:/,\$d" /work/gitops/urbex.platform.yaml
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap with the file layer off failed"; }
  rm -f /work/pve-lxc-9000.json /work/pve-lxc-9001.json /work/pve-lxc-9003.json
  echo "ok: restore platform picks one run, says what it would do, then brings the forge, Komodo and Keycloak back to it; bootstrap pushes the newer GitOps commits back"'

# The keep project on two machines, with the node's share in them (see
# machine); the others' machines go, their addresses with them.
prep_backups-projects() {
  forget_project site site-web-prod
  forget_project shop shop-db-prod shop-api-prod shop-web-prod
  forget_project box box-pair-prod box-solo-prod
  forget_project vpn vpn-net-prod
  forget_project keep keep-db-prod keep-files-prod
  # The addresses apply will give them: the lowest free from .210, in the
  # manifest's order - on a platform kept from bootstrap-again hello's
  # have never been taken.
  python3 -c "
import json, sys
try:
    entries = json.load(open(sys.argv[1]))[\"entries\"].values()
except FileNotFoundError:
    entries = []
used = {int(e[\"ip\"].rsplit(\".\", 1)[1]) for e in entries}
print(*[o for o in range(210, 250) if o not in used][:2])" "$WORK/gitops/state/allocations.json" >"$WORK/keep-octets"
  read -r db files <"$WORK/keep-octets"
  machine keep-db-prod "$db"
  machine keep-files-prod "$files"
  printf '%s\n' keep-db-prod keep-files-prod >>"$WORK/pve-containers.txt"
  # The named volumes, mount points as Proxmox makes them (see the
  # volumes step).
  podman exec e2e-keep-db-prod sh -c 'mkdir -p /srv/volumes/db/data/lost+found && mount --bind /srv/volumes/db/data /srv/volumes/db/data'
  podman exec e2e-keep-files-prod sh -c 'for v in data cache; do mkdir -p /srv/volumes/files/$v/lost+found && mount --bind /srv/volumes/files/$v /srv/volumes/files/$v; done'
}
step backups-projects "backups, the projects: a backup Stack on each LXC with data once the share is bound; volumes and dumps copied; urbex restore <env> puts them back" '
  cd /work/keep
  read -r DB FILES </work/keep-octets
  on() { ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -q root@$NET.$1 "$2"; }
  psql_db() { on $DB "docker exec keep-db-prod-app-1 psql -U urbex -d keep -X -A -t -v ON_ERROR_STOP=1 -c \"$1\""; }
  vmid() { python3 -c "import json,sys; print(json.load(open(sys.argv[1]))[\"entries\"][sys.argv[2]][\"vmid\"])" /work/gitops/state/allocations.json "$1"; }
  # The platform s file layer, on a share bound into its LXCs.
  grep -q "^backups:" /work/gitops/urbex.platform.yaml ||
    printf "storage:\n  shares:\n    nas:\n      path: /mnt/pve/e2e-nas\nbackups:\n  files:\n    target: share:nas/urbex\n" >>/work/gitops/urbex.platform.yaml
  for v in 9000 9001 9003; do echo "{\"mp0\": \"/mnt/pve/e2e-nas,mp=/mnt/urbex-backup\"}" >/work/pve-lxc-$v.json; done
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap with the file layer failed"; }

  # Until the share is bound into the project s LXCs, their backup Stacks
  # wait, not the applications.
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply prod of keep failed"; }
  for m in keep-db-prod keep-files-prod; do
    v=$(vmid $m)
    key=$(grep -o "pct set $v -mp[0-9]* /mnt/pve/e2e-nas,mp=/mnt/urbex-backup" /tmp/apply.log | grep -o "mp[0-9]*" | head -n 1)
    [ -n "$key" ] || fail "no pct set binding the backups share into $m: $(grep -A3 "backups. share" /tmp/apply.log)"
    [ -z "$(komodo_stack_state urbex-backup-$m)" ] || fail "urbex-backup-$m should wait for the share"
    # The operator runs it.
    python3 -c "import json,sys; p=sys.argv[1]; c=json.load(open(p)); c[sys.argv[2]]=\"/mnt/pve/e2e-nas,mp=/mnt/urbex-backup\"; json.dump(c, open(p, \"w\"))" /work/pve-lxc-$v.json $key
  done
  [ "$(komodo_stack_state keep-files-prod)" = running ] || fail "files runs all the same"
  urbex apply prod >/tmp/apply.log 2>&1 || { cat /tmp/apply.log; fail "apply prod with the share bound failed"; }
  grep -q "pct set" /tmp/apply.log && fail "nothing should wait for the share now: $(grep "pct set" /tmp/apply.log)"
  for m in keep-db-prod keep-files-prod; do
    [ "$(komodo_stack_state urbex-backup-$m)" = running ] || fail "urbex-backup-$m should run: $(komodo_stack_state urbex-backup-$m)"
  done
  komodo_variable URBEX_BACKUP_STACKS_KEEP_PROD | python3 -c "
import json, sys
s = {x[\"host\"]: x for x in json.load(sys.stdin)}
assert sorted(s) == [\"keep-db-prod\", \"keep-files-prod\"], s
assert s[\"keep-db-prod\"][\"excludes\"] == [\"/data/db/data/pgdata\"], s
assert s[\"keep-files-prod\"][\"paths\"] == [\"/data/files/data\"], s
assert s[\"keep-files-prod\"][\"before\"][0][\"stack\"] == \"keep-files-prod\", s
" || fail "the environment s backup Stacks: $(komodo_variable URBEX_BACKUP_STACKS_KEEP_PROD)"

  # The data of before the backup.
  on $FILES "docker exec keep-files-prod-app-1 sh -c \"echo before >/data/keep; echo cached >/cache/c\""
  psql_db "CREATE TABLE IF NOT EXISTS notes (v text); DELETE FROM notes; INSERT INTO notes VALUES ($(printf "\047before\047"))" >/dev/null || fail "could not write in db"
  out=$(run_action urbex-backup)
  case "$out" in ok*) ;; *) fail "backup run: $out" ;; esac
  restic_ls() { on $DB "docker exec urbex-backup-restic-1 restic ls latest --host $1 --tag project:keep,env:prod"; }
  restic_ls keep-db-prod | grep -qx "/data/db/data/urbex-dumps/keep.dump" || fail "the db s dump is not in the backup: $(restic_ls keep-db-prod)"
  restic_ls keep-db-prod | grep -q "pgdata" && fail "the db s live files should stay out of the backup"
  restic_ls keep-files-prod | grep -qx "/data/files/data/keep" || fail "files s volume is not in the backup: $(restic_ls keep-files-prod)"
  restic_ls keep-files-prod | grep -qx "/data/files/data/flushed" || fail "backup.before should run before the copy"
  restic_ls keep-files-prod | grep -q "cache" && fail "a volume with backup: false should stay out of the backup"
  komodo_variable URBEX_BACKUP_STATE | python3 -c "
import json, sys
m = json.load(sys.stdin)[\"machines\"]
assert all(m.get(h, {}).get(\"files\", {}).get(\"last\", 0) > 0 for h in [\"keep-db-prod\", \"keep-files-prod\"]), m
" || fail "the backup state should have the project s machines: $(komodo_variable URBEX_BACKUP_STATE)"

  # After the backup: changed, added.
  on $FILES "docker exec keep-files-prod-app-1 sh -c \"echo after >/data/keep; echo new >/data/new\""
  psql_db "INSERT INTO notes VALUES ($(printf "\047after\047"))" >/dev/null || fail "could not write in db"

  urbex restore prod >/tmp/restore.log 2>&1 || { cat /tmp/restore.log; fail "restore prod without --yes failed"; }
  grep -q "Run again with --yes" /tmp/restore.log && grep -q "^  db .*from their dumps, snapshot" /tmp/restore.log && grep -q "^  files .*its volumes, snapshot" /tmp/restore.log || fail "restore without --yes should say what it would do: $(cat /tmp/restore.log)"
  [ "$(on $FILES "docker exec keep-files-prod-app-1 cat /data/keep")" = after ] || fail "nothing should be restored without --yes"

  urbex restore prod --yes >/tmp/restore.log 2>&1 || { cat /tmp/restore.log; fail "restore prod failed"; }
  grep -q "^Restored db, files" /tmp/restore.log || fail "restore should say it restored both: $(tail -5 /tmp/restore.log)"
  [ "$(komodo_stack_state keep-files-prod)" = running ] || fail "files should run again: $(komodo_stack_state keep-files-prod)"
  [ "$(on $FILES "docker exec keep-files-prod-app-1 cat /data/keep")" = before ] || fail "files s volume should be as of the backup"
  on $FILES "docker exec keep-files-prod-app-1 test -e /data/new" && fail "a file added after the backup should be gone"
  [ "$(on $FILES "docker exec keep-files-prod-app-1 cat /cache/c")" = cached ] || fail "a volume with backup: false should be left alone"
  [ "$(psql_db "SELECT string_agg(v, $(printf "\047,\047")) FROM notes")" = before ] || fail "db should be as of the backup: $(psql_db "SELECT v FROM notes")"

  # --app: one application only.
  on $FILES "docker exec keep-files-prod-app-1 sh -c \"echo again >/data/keep\""
  psql_db "INSERT INTO notes VALUES ($(printf "\047again\047"))" >/dev/null
  urbex restore prod --app files --yes >/tmp/restore.log 2>&1 || { cat /tmp/restore.log; fail "restore prod --app files failed"; }
  [ "$(on $FILES "docker exec keep-files-prod-app-1 cat /data/keep")" = before ] || fail "--app files should restore files"
  [ "$(psql_db "SELECT count(*) FROM notes")" = 2 ] || fail "--app files should leave db alone"

  # destroy takes the backup Stacks and the variable with the
  # environment; the file layer off again, as the backups step leaves it.
  urbex destroy prod --delete-data >/tmp/destroy.log 2>&1 || { cat /tmp/destroy.log; fail "destroy of keep failed"; }
  for m in keep-db-prod keep-files-prod; do
    [ -z "$(komodo_stack_state urbex-backup-$m)" ] || fail "urbex-backup-$m should be gone with the environment"
  done
  [ -z "$(komodo_variable URBEX_BACKUP_STACKS_KEEP_PROD)" ] || fail "the backup Stacks list should be gone"
  sed -i "/^storage:/,\$d" /work/gitops/urbex.platform.yaml
  urbex bootstrap >/tmp/bootstrap.log 2>&1 || { cat /tmp/bootstrap.log; fail "bootstrap with the file layer off failed"; }
  rm -f /work/pve-lxc-9000.json /work/pve-lxc-9001.json /work/pve-lxc-9003.json
  echo "ok: the project s backup Stacks wait for the share, copy its volumes after backup.before and its PostgreSQL as dumps, leave backup: false out; urbex restore <env> and --app put them back; destroy takes them"'

if [ -n "$ONLY" ]; then
  [ "$RAN" -gt 0 ] || { echo "E2E_ONLY=$ONLY names no step: see e2e/README.md for their names" >&2; exit 1; }
  log "PASSED ($RAN of $STEP steps: $ONLY)"
  result PASSED "$RAN of $STEP steps: $ONLY"
else
  log "PASSED ($STEP steps)"
  result PASSED "$STEP steps"
fi
if $KEEP; then
  echo "Machines left running (podman ps --filter name=e2e-); the next run removes them."
else
  teardown
fi
