// deno test platform/komodo - the backup Action's decisions (backup_logic.ts).
import {
  type BackupConfig,
  backupMetrics,
  backupsPath,
  type BackupState,
  nextBackupState,
  parseBackupState,
  proxmoxLatest,
  resticLatest,
  resticLatestCommand,
  beforeCommand,
  parseProjectStacks,
  projectBackupVariable,
  projectBackupVariables,
  shq,
  dumpCommand,
  dumps,
  dumpsPlatform,
  type FilesConfig,
  maintenance,
  RESTIC_CHECK,
  resticBackupCommand,
  resticSummary,
  resticForgetCommand,
  FORGEJO_DUMP,
  POSTGRES_DUMP,
  projectDumps,
  pruned,
  pruneBackups,
  prunePath,
  type Resource,
  runs,
  selectMachines,
  taskSucceeded,
  vzdumpForm,
} from "./backup_logic.ts";

function assert(cond: unknown, msg: string): asserts cond {
  if (!cond) throw new Error(msg);
}
function eq<T>(got: T, want: T, what: string) {
  assert(JSON.stringify(got) === JSON.stringify(want), `${what}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
}

const cfg = (o: Partial<BackupConfig> = {}): BackupConfig => ({
  api: "https://pve:8006/api2/json",
  insecure: true,
  node: "pve",
  pool: "urbex",
  storage: "pbs",
  machines: ["platform", "projects"],
  mode: "snapshot",
  modes: {},
  keep: { daily: 7, weekly: 4, monthly: 6 },
  platform_hosts: ["urbex-gitea", "urbex-komodo", "urbex-keycloak"],
  proxmox: true,
  files: null,
  ...o,
});

const files: FilesConfig = {
  stacks: [
    { stack: "urbex-backup-gitea", host: "urbex-gitea", paths: ["/data/gitea"] },
    { stack: "urbex-backup-komodo", host: "urbex-komodo", paths: ["/data/komodo"] },
  ],
  keep: { daily: 7, weekly: 4, monthly: 6 },
};

const resources: Resource[] = [
  { vmid: 9003, name: "urbex-keycloak", node: "pve", pool: "urbex", type: "lxc" },
  { vmid: 9001, name: "urbex-gitea", node: "pve", pool: "urbex", type: "lxc" },
  { vmid: 9020, name: "shop-db-prod", node: "pve", pool: "urbex", type: "lxc" },
  { vmid: 9021, name: "shop-api-prod", node: "pve", pool: "urbex", type: "qemu" },
  // Not urbex's: another pool, no pool, a template, another node.
  { vmid: 100, name: "pbs", node: "pve", type: "lxc" },
  { vmid: 200, name: "nas", node: "pve", pool: "other", type: "qemu" },
  { vmid: 9090, name: "urbex-template", node: "pve", pool: "urbex", template: 1, type: "lxc" },
  { vmid: 9030, name: "shop-web-prod", node: "pve2", pool: "urbex", type: "lxc" },
];

Deno.test("only the pool's machines on the node, never a template", () => {
  eq(selectMachines(resources, cfg()).map((m) => m.vmid), [9001, 9003, 9020, 9021], "vmids");
});

Deno.test("machines: platform or projects", () => {
  eq(selectMachines(resources, cfg({ machines: ["platform"] })).map((m) => m.name), ["urbex-gitea", "urbex-keycloak"], "platform");
  eq(selectMachines(resources, cfg({ machines: ["projects"] })).map((m) => m.name), ["shop-db-prod", "shop-api-prod"], "projects");
});

Deno.test("one vzdump per mode, snapshot first; modes override by hostname", () => {
  const c = cfg({ modes: { "shop-db-prod": "stop", "urbex-gitea": "suspend" } });
  eq(runs(selectMachines(resources, c), c), [
    { mode: "snapshot", vmids: [9003, 9021], names: ["urbex-keycloak", "shop-api-prod"] },
    { mode: "suspend", vmids: [9001], names: ["urbex-gitea"] },
    { mode: "stop", vmids: [9020], names: ["shop-db-prod"] },
  ], "runs");
});

Deno.test("vzdump's form: retention, zstd but on a PBS", () => {
  const run = { mode: "snapshot", vmids: [9001, 9003], names: [] };
  eq(pruneBackups({ daily: 7, weekly: 4, monthly: 6 }), "keep-daily=7,keep-weekly=4,keep-monthly=6", "prune");
  const pbs = vzdumpForm(run, cfg(), "pbs");
  eq(pbs.vmid, "9001,9003", "vmid");
  eq(pbs.storage, "pbs", "storage");
  eq(pbs["prune-backups"], undefined, "no prune-backups: it needs Datastore.Allocate");
  eq(pbs.compress, undefined, "no compress on a PBS");
  eq(vzdumpForm(run, cfg(), "nfs").compress, "zstd", "compress elsewhere");
});

Deno.test("a task with warnings succeeded; an error didn't", () => {
  assert(taskSucceeded("OK"), "OK");
  assert(taskSucceeded("WARNINGS: 1"), "warnings");
  assert(!taskSucceeded("job errors"), "errors");
  assert(!taskSucceeded(""), "empty");
});

Deno.test("dumps: the platform's, and the Stacks tagged dump-postgres", () => {
  const tagNames = { t1: "app", t2: "shop", t3: "prod", t4: "dump-postgres" };
  const stacks = [
    { name: "shop-db-prod", tags: ["t1", "t2", "t3", "t4"] },
    { name: "shop-api-prod", tags: ["t1", "t2", "t3"] },
  ];
  const projects = projectDumps(stacks, tagNames);
  eq(projects, [{ stack: "shop-db-prod", service: "app", kind: "postgres" }], "projects");
  eq(dumps(cfg(), projects).map((d) => d.stack), ["urbex-gitea", "urbex-keycloak", "shop-db-prod"], "both");
  eq(dumps(cfg({ machines: ["projects"] }), projects).map((d) => d.stack), ["shop-db-prod"], "projects only");
  eq(dumps(cfg({ machines: ["platform"] }), projects).map((d) => d.stack), ["urbex-gitea", "urbex-keycloak"], "platform only");
});

Deno.test("the dump commands fit a terminal's line and fail as a whole", () => {
  for (const c of [FORGEJO_DUMP, POSTGRES_DUMP]) {
    assert(c.length < 900, `too long for a terminal line: ${c.length}`);
    assert(!c.includes("\n"), "one line");
    assert(c.startsWith("(set -e;") && c.endsWith(")"), "a subshell that stops at the first failure");
  }
  eq(dumpCommand({ stack: "urbex-gitea", service: "gitea", kind: "forgejo" }), FORGEJO_DUMP, "forgejo");
  eq(dumpCommand({ stack: "x", service: "app", kind: "postgres" }), POSTGRES_DUMP, "postgres");
});

Deno.test("the retention, one machine at a time, with what the token has", () => {
  eq(prunePath(cfg(), 9001), "/nodes/pve/storage/pbs/prunebackups?vmid=9001&prune-backups=keep-daily%3D7%2Ckeep-weekly%3D4%2Ckeep-monthly%3D6", "path");
  eq(pruned([
    { volid: "pbs:backup/ct/9001/2026-11-20T01:00:00Z", mark: "remove" },
    { volid: "pbs:backup/ct/9001/2026-11-24T01:00:00Z", mark: "keep" },
    { volid: "pbs:backup/ct/9001/2026-11-01T01:00:00Z", mark: "protected" },
  ]), ["pbs:backup/ct/9001/2026-11-20T01:00:00Z"], "only what is marked remove");
});

// The file layer (urbforge/urbex-cli#122, #123): the platform's dumps run
// for it even when the Proxmox layer is off or skips the platform; the
// projects' too - it copies their dumps.
Deno.test("dumps for the file layer", () => {
  const projects = [{ stack: "shop-db-prod", service: "app", kind: "postgres" as const }];
  eq(dumps(cfg({ proxmox: false, files }), projects).map((d) => d.stack), ["urbex-gitea", "urbex-keycloak", "shop-db-prod"], "files only");
  eq(dumps(cfg({ proxmox: false }), projects).map((d) => d.stack), [], "neither layer: no dump");
  eq(dumps(cfg({ machines: ["projects"], files }), projects).map((d) => d.stack), ["urbex-gitea", "urbex-keycloak", "shop-db-prod"], "proxmox projects + files");
  assert(!dumpsPlatform(cfg({ proxmox: false })), "neither layer: no platform dump");
  assert(dumpsPlatform(cfg({ proxmox: false, files })), "files: the platform's dumps");
});

Deno.test("restic commands", () => {
  const backup = resticBackupCommand(files.stacks[0]);
  eq(backup, "(set -e; restic cat config >/dev/null 2>&1 || restic init; restic backup --host urbex-gitea --tag platform /data/gitea)", "backup");
  eq(resticForgetCommand(files.keep, false),
    "(set -e; restic forget --tag platform --tag project --group-by host,tags --keep-daily 7 --keep-weekly 4 --keep-monthly 6)", "forget");
  assert(resticForgetCommand(files.keep, true).endsWith(" --prune)"), "forget with prune");
  const withCredentials = resticBackupCommand({ stack: "urbex-backup-komodo", host: "urbex-komodo", paths: ["/data/komodo", "/data/credentials"], credentials: true });
  assert(withCredentials.includes(`printf '%s' "$URBEX_CREDENTIALS" | base64 -d > /data/credentials/credentials.yaml; restic cat config`),
    `credentials.yaml written before restic: ${withCredentials}`);
  assert(withCredentials.includes("[ -n \"$URBEX_CREDENTIALS\" ] ||"), "fails without the copy");
  for (const c of [backup, withCredentials, resticForgetCommand(files.keep, true), RESTIC_CHECK]) {
    assert(!/PASSWORD|AWS_|s3:/.test(c), `no secret or repository on the command line: ${c}`);
    assert(c.length < 1024, `fits a terminal line: ${c}`);
  }
});

Deno.test("maintenance days", () => {
  eq(maintenance(new Date("2026-11-29T03:00:00Z")), { prune: true, check: false }, "a Sunday");
  eq(maintenance(new Date("2026-12-01T03:00:00Z")), { prune: false, check: true }, "the 1st, a Tuesday");
  eq(maintenance(new Date("2026-11-26T03:00:00Z")), { prune: false, check: false }, "a Thursday");
});

Deno.test("resticSummary keeps restic's summary lines, without terminal codes", () => {
  const output = "repository 1234 opened\nno parent snapshot found\n" +
    "Files: 12 new, 0 changed\n\x1b[2KAdded to the repository: 24.935 MiB (15.848 MiB stored)\n" +
    "processed 12 files\r\x1b[2Ksnapshot d03ffc18 saved\n";
  eq(resticSummary(output), "Added to the repository: 24.935 MiB (15.848 MiB stored); snapshot d03ffc18 saved", "summary");
});

Deno.test("monitoring: the newest backup on the storage, none without one", () => {
  eq(backupsPath(cfg(), 9101), "/nodes/pve/storage/pbs/content?content=backup&vmid=9101", "path");
  eq(proxmoxLatest([{ ctime: 100, size: 5 }, { ctime: 300, size: 7 }, { ctime: 200, size: 9 }]), { at: 300, size: 7 }, "newest");
  eq(proxmoxLatest([]), undefined, "none");
});

Deno.test("monitoring: the newest restic snapshot, through a terminal's noise", () => {
  eq(resticLatestCommand(files.stacks[0]), "(set -e; restic snapshots --json --latest 1 --host urbex-gitea --tag platform)", "command");
  eq(resticLatestCommand({ stack: "urbex-backup-shop-db-prod", host: "shop-db-prod", paths: ["/data/db/data"], tags: ["project", "project:shop", "env:prod"] }),
    "(set -e; restic snapshots --json --latest 1 --host shop-db-prod --tag project)", "a project's");
  const out = "\x1b[?2004h$ (set -e; ...)\r\n" +
    JSON.stringify([
      { time: "2026-12-01T03:00:05.5Z", hostname: "urbex-gitea", summary: { total_bytes_processed: 1234 } },
      { time: "2026-11-30T03:00:00Z", hostname: "urbex-gitea", summary: { total_bytes_processed: 99 } },
    ]) + "\r\n\x1b[?2004l";
  eq(resticLatest(out), { at: Date.parse("2026-12-01T03:00:05Z") / 1000, size: 1234 }, "newest");
  eq(resticLatest("[]"), null, "no snapshot yet");
  eq(resticLatest("Fatal: unable to open config file"), undefined, "not a list");
  eq(resticLatest("[{\"time\": \"2026-12-01T03:00:00Z\"}]"), { at: Date.parse("2026-12-01T03:00:00Z") / 1000, size: 0 }, "no summary (an old restic)");
});

Deno.test("monitoring: the state keeps what it can't read again, drops what no longer runs", () => {
  const prev: BackupState = {
    machines: {
      "urbex-gitea": { proxmox: { since: 10, last: 50, size: 5 }, files: { since: 10, last: 40, size: 4 } },
      "urbex-old": { proxmox: { since: 10, last: 30, size: 3 } },
      "urbex-komodo": { files: { since: 10, last: 45, size: 6 } },
    },
  };
  const run = { at: 100, ok: false, failures: ["x"] };
  const next = nextBackupState(prev, ["proxmox", "files"], {
    proxmox: [
      { machine: "urbex-gitea", latest: { at: 90, size: 9 } },
      { machine: "hello-api-prod", latest: null },
    ],
    files: [
      { machine: "urbex-gitea", latest: undefined },
      { machine: "urbex-komodo", latest: null },
    ],
  }, run);
  eq(next, {
    run,
    machines: {
      "urbex-gitea": { proxmox: { since: 10, last: 90, size: 9 }, files: { since: 10, last: 40, size: 4 } },
      "hello-api-prod": { proxmox: { since: 100 } },
      "urbex-komodo": { files: { since: 10 } },
    },
  }, "next");
  // A layer the run couldn't list keeps its machines; one that no
  // longer runs goes.
  eq(nextBackupState(prev, ["proxmox"], {}, run).machines, {
    "urbex-gitea": { proxmox: { since: 10, last: 50, size: 5 } },
    "urbex-old": { proxmox: { since: 10, last: 30, size: 3 } },
  }, "unlisted layer, files off");
  eq(parseBackupState(undefined), { machines: {} }, "no variable yet");
  eq(parseBackupState("not json"), { machines: {} }, "unreadable");
  eq(parseBackupState(JSON.stringify(next)), next, "round trip");
});

Deno.test("monitoring: the metrics, by machine and layer, and the last run", () => {
  const text = backupMetrics({
    run: { at: 100, ok: false, failures: ["x"] },
    machines: { "urbex-gitea": { proxmox: { since: 10, last: 90, size: 9 }, files: { since: 20 } } },
  });
  const lines = text.split("\n").filter((l) => l && !l.startsWith("#"));
  eq(lines, [
    'urbex_backup_last_success_timestamp_seconds{machine="urbex-gitea",layer="proxmox"} 90',
    'urbex_backup_last_size_bytes{machine="urbex-gitea",layer="proxmox"} 9',
    'urbex_backup_expected_since_timestamp_seconds{machine="urbex-gitea",layer="proxmox"} 10',
    'urbex_backup_expected_since_timestamp_seconds{machine="urbex-gitea",layer="files"} 20',
    "urbex_backup_last_run_timestamp_seconds 100",
    "urbex_backup_last_run_success 0",
  ], "samples");
  assert(text.includes("# TYPE urbex_backup_last_run_success gauge\n"), "typed");
  assert(text.endsWith("\n"), "ends with a newline");
  eq(backupMetrics({ machines: {} }), "", "nothing yet");
});

// The projects' backup Stacks (urbforge/urbex-cli#123).
Deno.test("projects: the environments' variables, from the backup Stacks' tags", () => {
  eq(projectBackupVariable("my-shop", "prod"), "URBEX_BACKUP_STACKS_MY_SHOP_PROD", "as bootstrap.ProjectBackupVariable");
  const tags = { t1: "backup", t2: "my-shop", t3: "prod", t4: "staging", t5: "app" };
  const stacks = [
    { name: "urbex-backup-my-shop-db-prod", tags: ["t1", "t2", "t3"] },
    { name: "urbex-backup-my-shop-web-staging", tags: ["t1", "t2", "t4"] },
    { name: "urbex-backup-my-shop-api-prod", tags: ["t1", "t2", "t3"] },
    { name: "urbex-backup-gitea", tags: ["t5"] },
    { name: "my-shop-db-prod", tags: ["t2", "t3"] },
    { name: "urbex-backup-other-db-prod", tags: ["t1", "t2", "t3"] },
  ];
  eq(projectBackupVariables(stacks, tags), ["URBEX_BACKUP_STACKS_MY_SHOP_PROD", "URBEX_BACKUP_STACKS_MY_SHOP_STAGING"],
    "one per environment; not the platform's, not an app's Stack, not a name its tags don't frame");
});

Deno.test("projects: an environment's Stacks from its variable", () => {
  const value = JSON.stringify([{
    stack: "urbex-backup-shop-db-prod", host: "shop-db-prod", paths: ["/data/db/data"], excludes: ["/data/db/data/pgdata"],
    tags: ["project", "project:shop", "env:prod"], before: [{ stack: "shop-db-prod", service: "app", command: "sync" }],
  }]);
  eq(parseProjectStacks(value), [{
    stack: "urbex-backup-shop-db-prod", host: "shop-db-prod", paths: ["/data/db/data"], excludes: ["/data/db/data/pgdata"],
    tags: ["project", "project:shop", "env:prod"], before: [{ stack: "shop-db-prod", service: "app", command: "sync" }],
  }], "as written");
  eq(parseProjectStacks(JSON.stringify([{ stack: "s", host: "h", paths: ["/data/a/b"] }])),
    [{ stack: "s", host: "h", paths: ["/data/a/b"], excludes: [], tags: ["project"], before: [] }], "defaults");
  eq(parseProjectStacks("not json"), undefined, "not JSON");
  eq(parseProjectStacks("{}"), undefined, "not a list");
  eq(parseProjectStacks(JSON.stringify([{ stack: "s", paths: [] }])), undefined, "no host");
});

Deno.test("projects: restic and backup.before commands", () => {
  const s = {
    stack: "urbex-backup-shop-db-prod", host: "shop-db-prod", paths: ["/data/db/data", "/data/api/uploads"],
    excludes: ["/data/db/data/pgdata"], tags: ["project", "project:shop", "env:prod"],
  };
  eq(resticBackupCommand(s),
    "(set -e; restic cat config >/dev/null 2>&1 || restic init; restic backup --host shop-db-prod --tag project --tag project:shop --tag env:prod " +
      "--exclude /data/db/data/pgdata /data/db/data /data/api/uploads)", "tags, excludes, paths");
  eq(shq("it's a b"), `'it'"'"'s a b'`, "quoted");
  eq(beforeCommand({ stack: "shop-api-prod", service: "app", command: `redis-cli save && echo "done"` }),
    `(sh -c 'redis-cli save && echo "done"')`, "one line, quotes kept");
  assert(!resticBackupCommand(s).includes("[" + "["), "no Komodo interpolation");
});
