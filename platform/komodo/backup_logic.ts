// What the backup Action (backup.ts) decides, without Komodo or Proxmox:
// which machines it backs up, how, and the commands that dump the
// databases first, and the file layer's restic commands. ADR-0036
// (urbforge/urbex), urbforge/urbex-cli#121 and #122.
// urbex bootstrap puts this file, without its exports, in front of
// backup.ts; deno test platform/komodo tests it.

/** URBEX_BACKUP_CONFIG, written by urbex bootstrap from backups in urbex.platform.yaml. */
export interface BackupConfig {
  /** The Proxmox API, e.g. https://192.168.1.10:8006/api2/json. */
  api: string;
  /** proxmox.insecure: the node's certificate isn't checked. */
  insecure: boolean;
  node: string;
  /** The pool: only its machines are backed up. */
  pool: string;
  /** backups.proxmox.storage. */
  storage: string;
  /** Which machines: "platform", "projects", or both. */
  machines: string[];
  /** vzdump's mode, and overrides by hostname. */
  mode: string;
  modes: Record<string, string>;
  keep: { daily: number; weekly: number; monthly: number };
  /** The platform's machines' hostnames: every other machine of the pool is a project's. */
  platform_hosts: string[];
  /** Whether the Proxmox layer runs (backups.proxmox.storage). */
  proxmox: boolean;
  /** The file layer (backups.files), null when it doesn't run. */
  files: FilesConfig | null;
}

/** The file layer: restic in a Stack next to each machine's data, one repository. */
export interface FilesConfig {
  stacks: FileStack[];
  /** backups.files.keep: what restic forget keeps. */
  keep: { daily: number; weekly: number; monthly: number };
}

/** A backup Stack: restic, the host its snapshots are named after, what it copies. */
export interface FileStack {
  stack: string;
  host: string;
  paths: string[];
  /** Writes credentials.yaml's backup copy ($URBEX_CREDENTIALS, base64) first. */
  credentials?: boolean;
  /** What restic leaves out of the paths: a project PostgreSQL's data directory. */
  excludes?: string[];
  /** The snapshots' tags; the platform's tag when absent. A project's: project, project:<name>, env:<env>. */
  tags?: string[];
  /** The applications' backup.before, run in their Stacks before restic (urbforge/urbex-cli#123). */
  before?: Before[];
}

/** An application's backup.before: a command run in its Stack's service before its volumes are copied. */
export interface Before {
  stack: string;
  service: string;
  command: string;
}

/** A machine as /cluster/resources?type=vm lists it. */
export interface Resource {
  vmid: number;
  name?: string;
  node?: string;
  pool?: string;
  template?: number;
  type?: string;
}

/**
 * The machines of the pool on the node that the configuration backs up,
 * by VMID. A machine whose pool isn't named - Proxmox names it only to a
 * token with Pool.Audit on the pool - is never backed up.
 */
export function selectMachines(resources: Resource[], cfg: BackupConfig): Resource[] {
  const platform = new Set(cfg.platform_hosts);
  return resources
    .filter((r) => r.pool === cfg.pool && r.node === cfg.node && Number(r.template ?? 0) !== 1)
    .filter((r) => cfg.machines.includes(platform.has(r.name ?? "") ? "platform" : "projects"))
    .sort((a, b) => a.vmid - b.vmid);
}

/** One vzdump run: the machines that share a mode. */
export interface Run {
  mode: string;
  vmids: number[];
  names: string[];
}

/** The machines grouped by their mode, snapshot first: one vzdump each. */
export function runs(machines: Resource[], cfg: BackupConfig): Run[] {
  const byMode = new Map<string, Run>();
  for (const m of machines) {
    const mode = cfg.modes[m.name ?? ""] ?? cfg.mode;
    if (!byMode.has(mode)) byMode.set(mode, { mode, vmids: [], names: [] });
    byMode.get(mode)!.vmids.push(m.vmid);
    byMode.get(mode)!.names.push(m.name ?? String(m.vmid));
  }
  const order = ["snapshot", "suspend", "stop"];
  return [...byMode.values()].sort((a, b) => order.indexOf(a.mode) - order.indexOf(b.mode));
}

/** vzdump's prune-backups. */
export function pruneBackups(keep: BackupConfig["keep"]): string {
  return `keep-daily=${keep.daily},keep-weekly=${keep.weekly},keep-monthly=${keep.monthly}`;
}

/**
 * The form of POST /nodes/{node}/vzdump for a run. A Proxmox Backup
 * Server compresses and deduplicates on its own; any other storage gets
 * zstd. No prune-backups: vzdump takes it only with Datastore.Allocate on
 * the storage - which may create and remove storages - so the retention
 * is applied after, machine by machine (prunePath), with what the backup
 * token has.
 */
export function vzdumpForm(run: Run, cfg: BackupConfig, storageType: string): Record<string, string> {
  const form: Record<string, string> = {
    vmid: run.vmids.join(","),
    storage: cfg.storage,
    mode: run.mode,
    "notes-template": "{{guestname}} - urbex",
  };
  if (storageType !== "pbs") form.compress = "zstd";
  return form;
}

/**
 * The path of a machine's prune on the storage: GET lists what the
 * retention keeps and removes, DELETE removes it. With a vmid, Proxmox
 * asks only Datastore.AllocateSpace on the storage and VM.Backup on the
 * machine - the backup token's - and considers only that machine's
 * backups.
 */
export function prunePath(cfg: BackupConfig, vmid: number): string {
  const q = new URLSearchParams({ vmid: String(vmid), "prune-backups": pruneBackups(cfg.keep) });
  return `/nodes/${cfg.node}/storage/${encodeURIComponent(cfg.storage)}/prunebackups?${q}`;
}

/** What a prune's listing removes: the volumes marked "remove". */
export function pruned(listing: { volid: string; mark: string }[]): string[] {
  return listing.filter((b) => b.mark === "remove").map((b) => b.volid).sort();
}

/** Whether a Proxmox task's exit status is a success: OK, or OK with warnings. */
export function taskSucceeded(exitStatus: string): boolean {
  return exitStatus === "OK" || exitStatus.startsWith("WARNINGS");
}

/** A database to dump before the backup: a compose service of a Stack. */
export interface Dump {
  stack: string;
  service: string;
  /** What it is, for the command and the report. */
  kind: "forgejo" | "postgres";
}

/** The Komodo tag urbex apply gives the Stacks of the projects' PostgreSQL servers. */
export const DUMP_POSTGRES_TAG = "dump-postgres";

/** The platform's databases besides Komodo's own (BackupCoreDatabase). */
export const PLATFORM_DUMPS: Dump[] = [
  { stack: "urbex-gitea", service: "gitea", kind: "forgejo" },
  { stack: "urbex-keycloak", service: "postgres", kind: "postgres" },
];

/** The projects' PostgreSQL servers: the Stacks tagged dump-postgres, their service app. */
export function projectDumps(stacks: { name: string; tags: string[] }[], tagNames: Record<string, string>): Dump[] {
  return stacks
    .filter((s) => s.tags.some((id) => tagNames[id] === DUMP_POSTGRES_TAG))
    .map((s): Dump => ({ stack: s.name, service: "app", kind: "postgres" }))
    .sort((a, b) => a.stack.localeCompare(b.stack));
}

/**
 * Whether the platform's databases are dumped: when the Proxmox layer
 * backs up the platform's machines, or the file layer runs - it copies
 * those dumps.
 */
export function dumpsPlatform(cfg: BackupConfig): boolean {
  return (cfg.proxmox && cfg.machines.includes("platform")) || cfg.files !== null;
}

/**
 * The dumps of a configuration: the platform's (dumpsPlatform), the
 * projects' when the Proxmox layer backs up their machines or the file
 * layer runs - it copies their dumps, never a PostgreSQL's live files.
 */
export function dumps(cfg: BackupConfig, projects: Dump[]): Dump[] {
  return [
    ...(dumpsPlatform(cfg) ? PLATFORM_DUMPS : []),
    ...((cfg.proxmox && cfg.machines.includes("projects")) || cfg.files !== null ? projects : []),
  ];
}

// The commands run in the database's container, through a Komodo
// terminal: one line each (the terminal's shell reads a line, busybox's
// at most 1024 bytes), in a subshell so that a failure ends it with its
// code, not the terminal's shell. Each dump is written aside, then
// renamed: a dump that is there is whole.

/**
 * A consistent copy of Forgejo's SQLite database, with SQLite's backup
 * command, into /data/urbex-dumps: on Forgejo's volume, next to what it
 * copies.
 */
export const FORGEJO_DUMP =
  `(set -e; D=/data/urbex-dumps; mkdir -p $D; sqlite3 /data/gitea/gitea.db ".backup '$D/gitea.db.tmp'"; ` +
  `mv $D/gitea.db.tmp $D/gitea.db; chown -R 1000:1000 $D; ls -l $D/gitea.db)`;

/**
 * pg_dump, in the custom format, of each database of a PostgreSQL
 * server, as its admin user over the local socket, into urbex-dumps next
 * to its data directory: on the server's volume for a project's (PGDATA
 * is <volume>/pgdata), on its own volume for Keycloak's.
 */
export const POSTGRES_DUMP =
  `(set -e; export PGPASSWORD="$POSTGRES_PASSWORD"; D="$(dirname "$PGDATA")/urbex-dumps"; mkdir -p "$D"; ` +
  `for db in $(psql -XAtq -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "select datname from pg_database where datallowconn and not datistemplate"); do ` +
  `pg_dump -Fc -U "$POSTGRES_USER" -d "$db" -f "$D/$db.dump.tmp"; mv "$D/$db.dump.tmp" "$D/$db.dump"; done; ls -l "$D")`;

/** The command that dumps d. */
export function dumpCommand(d: Dump): string {
  return d.kind === "forgejo" ? FORGEJO_DUMP : POSTGRES_DUMP;
}

// The file layer's commands, run in a backup Stack's restic container
// through a Komodo terminal: one line each, in a subshell, as the dumps.
// The repository, its password and the bucket's key are in the
// container's environment (RESTIC_*, AWS_*), never on a command line.

/** The tag of the platform's snapshots. */
export const PLATFORM_SNAPSHOT_TAG = "platform";

/** The tag of every project's snapshots (bootstrap.ProjectSnapshotTag), next to project:<name> and env:<env>. */
export const PROJECT_SNAPSHOT_TAG = "project";

/** The tags of a Stack's snapshots: its own, or the platform's. */
export function snapshotTags(s: FileStack): string[] {
  return s.tags && s.tags.length > 0 ? s.tags : [PLATFORM_SNAPSHOT_TAG];
}

// The projects' backup Stacks (urbforge/urbex-cli#123): urbex apply puts
// one on each LXC of a project with data, named urbex-backup-<LXC>,
// tagged backup, the project and the environment, and lists each
// environment's in a variable, URBEX_BACKUP_STACKS_<PROJECT>_<ENV>: what
// they copy, their tags and the commands to run before.

/** The Komodo tag of the projects' backup Stacks (bootstrap.ProjectBackupTag). */
export const PROJECT_BACKUP_TAG = "backup";

/** The prefix of every backup Stack's name (bootstrap.FileBackupStackPrefix). */
export const BACKUP_STACK_PREFIX = "urbex-backup-";

/** The variable of an environment's backup Stacks (bootstrap.ProjectBackupVariable). */
export function projectBackupVariable(project: string, env: string): string {
  return "URBEX_BACKUP_STACKS_" + `${project}_${env}`.toUpperCase().replace(/[^A-Z0-9]+/g, "_");
}

/**
 * The variables of the environments that have backup Stacks, read by name
 * as the reconciler reads the graphs (urbforge/urbex-cli#55): a Stack
 * tagged backup, named urbex-backup-<LXC>, whose LXC's name the project
 * and the environment among its tags frame (<project>-...-<env>).
 */
export function projectBackupVariables(stacks: { name: string; tags: string[] }[], tagNames: Record<string, string>): string[] {
  const names = new Set<string>();
  for (const s of stacks) {
    const tags = s.tags.map((id) => tagNames[id]).filter((t): t is string => Boolean(t));
    if (!tags.includes(PROJECT_BACKUP_TAG) || !s.name.startsWith(BACKUP_STACK_PREFIX)) continue;
    const host = s.name.slice(BACKUP_STACK_PREFIX.length);
    for (const project of tags) {
      for (const env of tags) {
        if (project !== env && host.length > project.length + env.length + 1 &&
          host.startsWith(`${project}-`) && host.endsWith(`-${env}`)) {
          names.add(projectBackupVariable(project, env));
        }
      }
    }
  }
  return [...names].sort();
}

/**
 * An environment's backup Stacks from its variable's value; undefined for a
 * value that isn't a list of them, so that a broken variable fails only
 * its environment (the run reports it).
 */
export function parseProjectStacks(text: string): FileStack[] | undefined {
  let v: any;
  try {
    v = JSON.parse(text);
  } catch {
    return undefined;
  }
  if (!Array.isArray(v)) return undefined;
  const ok = (x: any) => typeof x === "string" && x.length > 0;
  const stacks: FileStack[] = [];
  for (const s of v) {
    if (!s || !ok(s.stack) || !ok(s.host) || !Array.isArray(s.paths) || !s.paths.every(ok)) return undefined;
    stacks.push({
      stack: s.stack, host: s.host, paths: s.paths,
      excludes: Array.isArray(s.excludes) ? s.excludes.filter(ok) : [],
      tags: Array.isArray(s.tags) && s.tags.every(ok) && s.tags.length > 0 ? s.tags : [PROJECT_SNAPSHOT_TAG],
      before: Array.isArray(s.before) ? s.before.filter((b: any) => b && ok(b.stack) && ok(b.service) && ok(b.command)) : [],
    });
  }
  return stacks;
}

/**
 * A word for the terminal's sh, quoted unless it is only letters, digits
 * and . _ : / - (urbex.yaml's names, the paths built from them).
 */
export function shq(v: string): string {
  return /^[A-Za-z0-9._:\/-]+$/.test(v) ? v : `'${v.replace(/'/g, `'"'"'`)}'`;
}

/** Where the Komodo backup Stack writes credentials.yaml's copy (a tmpfs). */
export const CREDENTIALS_FILE = "/data/credentials/credentials.yaml";

/**
 * Backs up a Stack's paths, creating the repository the first time: one
 * per platform, shared by every machine - restic locks it, and the Action
 * runs one machine at a time.
 */
export function resticBackupCommand(s: FileStack): string {
  const credentials = s.credentials
    ? `[ -n "$URBEX_CREDENTIALS" ] || { echo "no URBEX_CREDENTIALS: run urbex bootstrap" >&2; exit 1; }; ` +
      `printf '%s' "$URBEX_CREDENTIALS" | base64 -d > ${CREDENTIALS_FILE}; `
    : "";
  const tags = snapshotTags(s).map((t) => ` --tag ${shq(t)}`).join("");
  const excludes = (s.excludes ?? []).map((e) => ` --exclude ${shq(e)}`).join("");
  return `(set -e; ${credentials}restic cat config >/dev/null 2>&1 || restic init; ` +
    `restic backup --host ${s.host}${tags}${excludes} ${s.paths.map(shq).join(" ")})`;
}

/**
 * An application's backup.before, in its container: through sh, so that
 * the command is one line whatever it is - its quotes kept - and fails
 * with its code.
 */
export function beforeCommand(b: Before): string {
  return `(sh -c ${shq(b.command)})`;
}

/**
 * restic backup's summary, from its output: the "Added to the repository"
 * and "snapshot ... saved" lines, without the terminal codes restic puts
 * before them.
 */
export function resticSummary(output: string): string {
  return output
    // \x5b is "[": two in a row would be a Komodo variable to interpolate.
    .replace(/\x1b\x5b[0-9;]*[A-Za-z]/g, "")
    .split(/[\r\n]+/)
    .map((l) => l.trim())
    .filter((l) => /^Added to the repository|^snapshot .* saved/.test(l))
    .join("; ");
}

/** What one run does besides the backups: forget always, prune and check on some days. */
export interface Maintenance {
  prune: boolean;
  check: boolean;
}

/**
 * The maintenance of a run on date: restic forget every day; the prune,
 * which frees the forgotten snapshots' data and is the slow part, on
 * Sundays; restic check of a sample of the data on the 1st of the month
 * (ADR-0036, point 6). Days in UTC.
 */
export function maintenance(date: Date): Maintenance {
  return { prune: date.getUTCDay() === 0, check: date.getUTCDate() === 1 };
}

/**
 * restic forget with the retention, of the platform's snapshots, each
 * machine's apart (--group-by host); --prune on prune days. Run from one
 * Stack, it covers every machine: no RESTIC_HOST in the backup Stacks,
 * which would limit it to that Stack's host.
 */
export function resticForgetCommand(keep: FilesConfig["keep"], prune: boolean): string {
  return `(set -e; restic forget --tag ${PLATFORM_SNAPSHOT_TAG} --tag ${PROJECT_SNAPSHOT_TAG} --group-by host,tags ` +
    `--keep-daily ${keep.daily} --keep-weekly ${keep.weekly} --keep-monthly ${keep.monthly}${prune ? " --prune" : ""})`;
}

/** restic check, reading a tenth of the data: the whole over months, without a day's download. */
export const RESTIC_CHECK = "(set -e; restic check --read-data-subset=10%)";

// --- monitoring (urbforge/urbex-cli#124) ----------------------------------
//
// After the backups, each run reads, per machine and per layer, the last
// backup that exists - the Proxmox layer's from the storage's list of
// backups, the file layer's from restic's list of snapshots - so a lost
// state or a backup taken by hand is never wrong for long. It keeps them
// in the variable URBEX_BACKUP_STATE (urbex status and doctor read it)
// and writes them as Prometheus metrics in a file the Komodo LXC's
// telemetry agent sends to Prometheus, where Grafana alerts on them.

/** A layer of the backups. */
export type Layer = "proxmox" | "files";

/** The last backup of a machine in a layer: when (Unix seconds) and its size in bytes. */
export interface Latest {
  at: number;
  size: number;
}

/** A machine's backups in a layer, as the state keeps them. */
export interface LayerState {
  /** Since when the layer backs the machine up (Unix seconds): the alert's start for one never backed up. */
  since: number;
  /** The last backup, if any. */
  last?: number;
  size?: number;
}

/** URBEX_BACKUP_STATE. */
export interface BackupState {
  /** The last run: when it ended (Unix seconds), whether it succeeded, what failed. */
  run?: { at: number; ok: boolean; failures: string[] };
  /** By machine (hostname), by layer. */
  machines: Record<string, Partial<Record<Layer, LayerState>>>;
}

/** The state from the variable's value; an empty one if there is none or it can't be read. */
export function parseBackupState(text: string | undefined): BackupState {
  try {
    const s = JSON.parse(text ?? "");
    if (s && typeof s === "object" && s.machines && typeof s.machines === "object") return s as BackupState;
  } catch { /* none yet, or not ours */ }
  return { machines: {} };
}

/** The path that lists a machine's backups on the storage: ctime and size of each. */
export function backupsPath(cfg: BackupConfig, vmid: number): string {
  const q = new URLSearchParams({ content: "backup", vmid: String(vmid) });
  return `/nodes/${cfg.node}/storage/${encodeURIComponent(cfg.storage)}/content?${q}`;
}

/** The newest of a machine's backups on the storage; undefined if it has none. */
export function proxmoxLatest(content: { ctime?: number; size?: number }[]): Latest | undefined {
  let latest: Latest | undefined;
  for (const b of content) {
    const at = Number(b.ctime ?? 0);
    if (at > 0 && (!latest || at > latest.at)) latest = { at, size: Number(b.size ?? 0) };
  }
  return latest;
}

/** Lists a Stack's host's last snapshot, as JSON: the platform's, or the project's. */
export function resticLatestCommand(s: FileStack): string {
  return `(set -e; restic snapshots --json --latest 1 --host ${s.host} --tag ${shq(snapshotTags(s)[0])})`;
}

/**
 * The newest snapshot in restic snapshots --json's output - its time and
 * the size of what it saved - null if there is none; undefined if the
 * output isn't a list of snapshots.
 */
export function resticLatest(output: string): Latest | null | undefined {
  // restic prints the list on one line; the terminal adds its own around it.
  let snapshots: any;
  for (const line of output.replace(/\x1b\x5b[0-9;?]*[A-Za-z]/g, "").split(/[\r\n]+/)) {
    const t = line.trim();
    if (!t.startsWith("[")) continue;
    try {
      const v = JSON.parse(t);
      if (Array.isArray(v)) snapshots = v;
    } catch { /* not the list */ }
  }
  if (!snapshots) return undefined;
  let latest: Latest | null = null;
  for (const s of snapshots) {
    const at = Math.floor(Date.parse(s?.time ?? "") / 1000);
    if (!Number.isFinite(at)) continue;
    if (!latest || at > latest.at) latest = { at, size: Number(s?.summary?.total_bytes_processed ?? 0) };
  }
  return latest;
}

/**
 * What a run saw of a layer: each machine it backs up and its last
 * backup - null if it has none, undefined if it couldn't be read.
 */
export type Seen = { machine: string; latest: Latest | null | undefined }[];

/**
 * The state after a run. The layers that don't run are dropped; for one
 * that runs, seen lists its machines now - a machine it no longer backs
 * up is dropped - and a layer the run couldn't list (seen absent) keeps
 * what it had. A backup that couldn't be read keeps the last one known.
 */
export function nextBackupState(
  prev: BackupState,
  layers: Layer[],
  seen: Partial<Record<Layer, Seen>>,
  run: { at: number; ok: boolean; failures: string[] },
): BackupState {
  const machines: BackupState["machines"] = {};
  const put = (machine: string, layer: Layer, s: LayerState) => (machines[machine] ??= {})[layer] = s;
  for (const layer of layers) {
    const now = seen[layer];
    if (!now) {
      for (const [m, ls] of Object.entries(prev.machines)) if (ls[layer]) put(m, layer, ls[layer]!);
      continue;
    }
    for (const { machine, latest } of now) {
      const before = prev.machines[machine]?.[layer];
      const s: LayerState = { since: before?.since ?? run.at };
      if (latest) {
        s.last = latest.at;
        s.size = latest.size;
      } else if (latest === undefined && before?.last !== undefined) {
        s.last = before.last;
        s.size = before.size;
      }
      put(machine, layer, s);
    }
  }
  return { run, machines };
}

/** Where the Action writes its metrics: /etc/komodo/metrics on the Komodo LXC, which its telemetry agent reads. */
export const METRICS_FILE = "/metrics/urbex-backup.prom";

const label = (v: string) => v.replace(/\\/g, "\\\\").replace(/"/g, '\\"').replace(/\n/g, "\\n");

/**
 * The state as Prometheus metrics (the text format of node exporter's
 * textfile collector), by machine and layer: the last backup's time and
 * size, since when the layer backs the machine up; and the last run's
 * time and outcome.
 */
export function backupMetrics(state: BackupState): string {
  const families: [string, string, string[]][] = [
    ["urbex_backup_last_success_timestamp_seconds", "When the machine's last backup in the layer was taken.", []],
    ["urbex_backup_last_size_bytes", "The size of the machine's last backup in the layer.", []],
    ["urbex_backup_expected_since_timestamp_seconds", "Since when the layer backs the machine up.", []],
  ];
  for (const machine of Object.keys(state.machines).sort()) {
    for (const layer of ["proxmox", "files"] as Layer[]) {
      const s = state.machines[machine][layer];
      if (!s) continue;
      const l = `{machine="${label(machine)}",layer="${layer}"}`;
      if (s.last !== undefined) {
        families[0][2].push(`${families[0][0]}${l} ${s.last}`);
        families[1][2].push(`${families[1][0]}${l} ${s.size ?? 0}`);
      }
      families[2][2].push(`${families[2][0]}${l} ${s.since}`);
    }
  }
  if (state.run) {
    families.push(["urbex_backup_last_run_timestamp_seconds", "When the last backup run ended.", [`urbex_backup_last_run_timestamp_seconds ${state.run.at}`]]);
    families.push(["urbex_backup_last_run_success", "Whether the last backup run succeeded: 1, or 0 if anything failed.", [`urbex_backup_last_run_success ${state.run.ok ? 1 : 0}`]]);
  }
  return families
    .filter(([, , lines]) => lines.length > 0)
    .map(([name, help, lines]) => `# HELP ${name} ${help}\n# TYPE ${name} gauge\n${lines.join("\n")}\n`)
    .join("");
}
