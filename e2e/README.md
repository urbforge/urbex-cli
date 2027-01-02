# End-to-end test

`e2e/run.sh` runs the real `urbex` binary through a whole project
lifecycle and checks the result at every step. It needs only `podman`
(rootless is fine) and takes about an hour.

```sh
e2e/run.sh          # run, then remove everything
e2e/run.sh --keep   # leave the machines running afterwards, to poke at them
E2E_STOP_AFTER=4 e2e/run.sh   # stop after step 4 (or a step's name), machines running
E2E_ONLY=site,volumes e2e/run.sh   # only these steps, on the platform an earlier run left
```

## Which test to run

The team's rule ([`docs/development.md`](https://github.com/urbforge/redemptor/blob/main/docs/development.md)
in urbforge/redemptor):

- **A PR** runs the unit tests, lint and CI, then **its feature's
  steps** on a platform that stays up: `E2E_ONLY=<steps>`.
- **The whole test** on a PR only when it changes bootstrap, the
  platform's services, or the flow every project goes through (apply,
  deploy, the reconciler).
- **Every night**, the whole test on `main` (`e2e/nightly.sh`, below).
- Before a release, a run from scratch on a real Proxmox node, and an
  upgrade from the previous release.

A platform to run steps on, once (about 20 minutes), and then as often
as you like:

```sh
E2E_STOP_AFTER=bootstrap-again e2e/run.sh   # the platform, left running
E2E_ONLY=site,volumes e2e/run.sh            # a change to applications from images and volumes
E2E_ONLY=site,volumes e2e/run.sh            # again: the steps clean up after themselves
```

`E2E_ONLY` rebuilds `urbex` and the images from this checkout and keeps
the machines, the GitOps repo and `e2e/.work`. It refreshes the stacks'
`urbex.yaml` from `e2e/images`, `e2e/linked`, `e2e/groups` and `e2e/network`, with a commit when this
checkout changed them, and leaves the machines running. Steps run in the
file's order, whatever order you name them in.

| Step | What it needs first |
|---|---|
| `scaffold`, `bootstrap`, `bootstrap-again` | nothing: the platform itself |
| `apply-staging` ... `reapply-staging` (the `hello` project: `push`, `telemetry`, `keycloak`, `release`, `tag`, `apply-prod`, `promote-unreleased`, `secrets`, `config`, `unrelated`, `pin`, `rollback`, `destroy-staging`) | each the ones before it: run them together, or the whole test |
| `site` | the platform; it destroys a `site`, `shop` or `box` an earlier run left |
| `volumes` | `site` |
| `linked` | the platform; it destroys a `site`, `shop` or `box` an earlier run left |
| `reconciler`, `reboot`, `reconciler-destroy` | `linked`, then each the one before it |
| `group` | `apply-staging` and `apply-prod`, whose machines take the first two addresses; it destroys a `site`, `shop` or `box` an earlier run left |
| `network` | the platform; it destroys a `site`, `shop`, `box` or `vpn` an earlier run left |
| `technitium` | the platform; it stops Technitium for about five minutes, then starts it again |
| `backups` | the platform, built by a run that has this step (its machines bind the node's share); it switches the file layer on, then off again |
| `restore-platform` | as `backups`: it switches the file layer on, backs up, restores, then switches it off again |

## What is real and what isn't

The only thing the test can't have is a Proxmox server, so it replaces
exactly what depends on one:

| | In the test |
|---|---|
| LXCs | Debian 13 systemd containers (`e2e/machine`), reachable over SSH as root, at the static IPs urbex allocates. Privileged, so Docker runs inside them, as `nesting` allows in an LXC. |
| `terraform` | A stub (`e2e/runner/terraform`) that logs its arguments and leaves a state file. `run.sh` creates the machines instead. |
| Proxmox API | A stub (`e2e/fakepve.py`) for the calls urbex makes itself: listing a node's containers, and an LXC's mount points (they apply at once: there is nothing to restart, which the unit tests cover). |

Everything else is the real thing: the `urbex` binary built from this
checkout, `ansible-playbook` over SSH with the embedded roles, Docker,
Gitea, Komodo (Core, Periphery, its database), Technitium, Keycloak,
Prometheus/Loki/Grafana, `sops` with a freshly generated age key, and
the images Komodo builds and deploys.

The "operator's machine" is a container too (`e2e/runner`): it holds the
binary, the GitOps repo working copy, the app repo, and
`~/.urbex/credentials.yaml`, all under `e2e/.work/` on the host.

## What it covers

`run.sh` is the scenario; read it top to bottom. Each `step` runs in the
runner and fails the test on the first assertion that doesn't hold:

1. `urbex bootstrap` scaffolds the platform config; a second run
   provisions the five base services and sets up Gitea and Komodo, mints
   a Technitium API token and creates its zone (`urbex.urbex.test`) with
   a name per platform service, resolved by Technitium along with
   public names (through its forwarders); a third changes nothing.
2. `urbex apply staging` for the sample app (`e2e/app`): the environment
   exists - folder in the GitOps repo, Build, Stack, internal DNS record
   in Technitium - follows `main`, and runs `main`'s head.
3. A push to `main` reaches staging with no command, through a commit
   to the GitOps repo.
4. Logs and resource metrics reach Loki and Prometheus: the service's,
   labelled `kind="app"`, `project`, `service`, `env` (only its own
   containers' logs), and the base services', labelled
   `kind="platform"`; Grafana has the data sources and the *Urbex logs*
   and *Urbex resources* dashboards.
5. Keycloak: the project has a realm per environment; staging has a test
   user per role (`urbex users staging`), and the sample app's `/member`
   lets `test-member` in and refuses no token or a forged one.
6. `urbex release` tags the commit staging runs and publishes its image
   without a new build; a tag pushed with plain git is a release too.
7. `urbex apply prod` starts empty, with its own internal DNS record;
   `urbex promote` gives it the release staging runs; an unreleased
   commit on staging is refused.
8. `urbex secret set`: the secret reaches the service, is nowhere in
   plaintext in the GitOps repo, and goes away with `unset`.
9. `config.env` edited by hand and pushed with plain git is deployed; an
   unrelated commit restarts nothing.
10. `urbex deploy staging --version` pins staging (a push to `main` no
   longer moves it); `--follow-main` resumes.
11. Rollback with `urbex deploy prod --version`; a release that doesn't
   exist is refused.
12. `urbex destroy staging` leaves production and the project's Builds
    alone, and removes its internal DNS record.
13. `urbex apply staging` on a brand-new machine: it rejoins Komodo,
    follows `main` again, and gets its internal DNS record at the new
    address.
14. A second stack, `site`, of a published image only and with production
    only (`environments: [prod]`): `apply` pins nginx's tag to its
    digest with no Build, `deploy --update` keeps an unchanged digest,
    `deploy --app web --version` moves to another tag; `apply staging`,
    `promote` and `release` are refused.
15. A named volume on `site`: a mount point of the LXC (`backup=1`) that
    is a Docker volume on its folder (whose empty `lost+found` is
    removed), whose data survives a re-apply and the container being
    replaced; a bigger `size` grows it, a smaller one is
    refused; `destroy` refuses without `--delete-data`, naming the
    volume, and removes everything with it.
16. A third stack, `shop`, of applications linked together (`e2e/linked`):
    a PostgreSQL, an api that uses it and a web that uses both, as in
    the dependency PoC (`e2e/poc-deps`). Each consumer's wait sees what
    it uses ready (`pg_isready`, the api's healthcheck) and exits 0, the
    application starts only then and never restarts, Komodo shows every
    Stack running, and the consumers get their connection variables
    and `${api.url}` resolved, with no password in plaintext in the
    GitOps repo. The waits are the `ready_within` along the chain, plus
    the 20 s each provider must answer without a failure; an
    api without a healthcheck is refused, and the healthchecks reach
    Prometheus (`container_health_state`), web's `tcp` one too.
17. The reconciler (Komodo Action `urbex-reconcile`), on `shop`:
    `urbex status` shows it ran lately; a change to api pushed while db
    is down leaves the running api alone (the preflight of
    `urbex-compose`) and is deployed once db is back; api removed while
    db is down is held, then brought back through its wait once db is
    ready.
18. The node of shop reboots: its three LXCs are down for two and a
    half minutes, then start again. The runs while they are down leave
    the Stacks alone; db, api and web come back by themselves; no run
    fails, nothing is called a crash loop and nothing is deployed. Then,
    while api is in a crash loop, web is not deployed on it and
    the runs fail, and web comes back once api stays up. The circuit
    breaker and the backoff are covered by `deno test platform/komodo`:
    opening one takes five failed deploys over a quarter of an hour.
19. `destroy prod --delete-data` of `shop` removes its graph, and the
    next run of the reconciler finds no environment with links and
    succeeds: it reads the graphs by name, from the Stacks Komodo lists,
    and a missing one, as for `hello`, which has no links, is skipped.
20. The file layer of the backups (`backups`): with a share target,
    bootstrap prints the operator's `pct set` for the forge's, Komodo's
    and Keycloak's LXCs and waits; once they are bound (the fake node's
    configuration; the machines bind one folder of the work dir), it
    deploys restic next to each, and two runs of the backup Action leave
    one snapshot per machine, with the dumps, in one repository in the
    share. Switched off, its Stacks and variables go and the services
    stay up.
21. `urbex restore platform` (`restore-platform`): after a backup run, a
    repository and a Keycloak realm deleted, others created, a Komodo
    variable added and a commit pushed to the GitOps repo; without
    `--yes` it only names the run's snapshots, with it the forge, Komodo
    and Keycloak are as the run left them - what was deleted is back,
    what was added is gone, their Stacks run - and `urbex bootstrap`
    pushes the working copy's newer commit back to the forge.

## When a step fails

The output of every step is in `e2e/.work/logs/NN-<step>.log`; the last
lines of the failing one are printed. With `--keep` the machines stay up:

```sh
podman ps --filter name=e2e-
podman exec -it e2e-urbex-komodo bash         # a "base-service LXC"
podman exec e2e-hello-api-staging docker ps   # what runs on a "project LXC"
ls e2e/.work/gitops/environments/             # the GitOps repo's working copy
```

Gitea is at `http://10.89.77.200:3000` and Komodo at
`http://10.89.77.201:9120` from inside the test network (user
`urbex-admin`, passwords in `e2e/.work/home/.urbex/credentials.yaml`).

`E2E_NET` (default `10.89.77`) and `E2E_NETWORK` (default `urbex-e2e`)
change the /24 and the podman network name if they clash with yours.

## Every night

`e2e/nightly.sh [<clone dir>] [<results dir>]` updates a clone of its
own to `origin/main`, runs the whole test from scratch, and keeps
`result` (PASSED, FAILED with the step and its log, or RATE-LIMITED),
`run.log` and the steps' logs in a folder per run, with `latest`
pointing to the last one. It exits as `run.sh` does: 0, 1, or 3 when
Docker Hub refused pulls. The timer that runs it on the team's LXC, and
tells the sessions, is in urbforge/urbex-community.

`E2E_RESULT=<file> e2e/run.sh` writes the same `result` file for any
run.

## Limits

It does not prove the Terraform modules create LXCs on a real Proxmox
(pool placement, the `keyctl` feature, the Debian 13 template): that
needs a real node, and was checked by hand - see `docs/status.md` in
urbforge/urbex. `terraform validate` on `platform/terraform` checks
their syntax against the real provider. The same goes for the volumes:
the test proves what urbex asks of the API and what the container gets, not
that Proxmox allocates the volume, mounts it after a restart, or includes it
in a backup; nor does it bind a share, which needs `root@pam` on the node.
