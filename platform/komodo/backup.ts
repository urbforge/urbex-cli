// Komodo Action "urbex-backup" - managed by urbex bootstrap; the
// Procedure urbex-backup runs it every day (backups.schedule). See
// backup_logic.ts, which bootstrap puts in front of this file, ADR-0036
// in urbforge/urbex and urbforge/urbex-cli#121.
//
// A run, in order:
//  1. dumps the databases into their volumes, so that the machines'
//     backups hold a consistent copy next to the live files: Komodo's
//     own (BackupCoreDatabase, into /etc/komodo/backups on its LXC),
//     Forgejo's SQLite and Keycloak's PostgreSQL, the projects'
//     PostgreSQL servers;
//  2. with the Proxmox layer, backs up the pool's machines with vzdump,
//     through the Proxmox API, with the backup token (VM.Backup on the
//     pool, Datastore.* on the storage: nothing else), to
//     backups.proxmox.storage, and waits for each task;
//  3. with the file layer (urbforge/urbex-cli#122), copies the forge's,
//     Komodo's and Keycloak's data with restic, from the backup Stack next
//     to each, into the platform's repository; then the projects' named
//     volumes and dumps, from the backup Stack urbex apply puts on each
//     of their LXCs with data, after each application's backup.before
//     (urbforge/urbex-cli#123); then forgets the snapshots beyond
//     backups.files.keep, prunes on Sundays and checks a sample on the
//     1st of the month;
//  4. reads each machine's last backup in each layer - from the storage's
//     list of backups, from restic's snapshots - and keeps them in the
//     variable URBEX_BACKUP_STATE, for urbex status and doctor, and in
//     METRICS_FILE, which the Komodo LXC's telemetry agent sends to
//     Prometheus: Grafana alerts when one is older than 36 hours, or when
//     the run failed (urbforge/urbex-cli#124).
// A failed dump doesn't stop the backups: the machine is still saved,
// with its last good dump. The run fails at the end, so Komodo shows it,
// and sends a line per failure to Loki, where Grafana alerts on them.
//
// Proxmox is called with curl, in Komodo Core's container: Deno's fetch
// can't skip the check of a self-signed certificate - Proxmox's default -
// that proxmox.insecure asks for. The token reaches curl on its stdin,
// never on its command line.

const CONFIG: BackupConfig = JSON.parse(String.raw`[[URBEX_BACKUP_CONFIG]]`);
const TOKEN = "[[URBEX_PROXMOX_BACKUP_TOKEN]]";
const LOKI_PUSH_URL = "[[URBEX_LOKI_PUSH_URL]]";
const LOKI_LABELS = { kind: "platform", service: "komodo", source: "urbex-backup" };
const STATE_VARIABLE = "URBEX_BACKUP_STATE";
const CALL_TIMEOUT_MS = 60_000;
// A dump of a large database, a vzdump of many machines: long, but not
// forever.
const DUMP_TIMEOUT_MS = 60 * 60_000;
const TASK_TIMEOUT_MS = 6 * 60 * 60_000;
const TASK_POLL_MS = 10_000;

function deadline<T>(promise: Promise<T>, ms: number, what: string): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`${what}: no answer in ${ms / 1000} s`)), ms);
  });
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer));
}

function message(err: unknown): string {
  if (err instanceof Error) return err.message;
  try {
    return JSON.stringify(err);
  } catch {
    return String(err);
  }
}

/** Sends the run's summary and its failures to Loki; a failure to send is only logged. */
async function report(summary: string, failures: string[]): Promise<void> {
  const ns = `${Date.now()}000000`;
  const streams = [{ stream: { ...LOKI_LABELS, level: "info" }, values: [[ns, summary]] }];
  if (failures.length > 0) streams.push({ stream: { ...LOKI_LABELS, level: "error" }, values: failures.map((f) => [ns, f]) });
  try {
    const res = await deadline(
      fetch(LOKI_PUSH_URL, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ streams }) }),
      CALL_TIMEOUT_MS,
      "sending to Loki",
    );
    if (!res.ok) console.log(`Loki answered ${res.status}: ${await res.text()}`);
  } catch (err) {
    console.log(`could not send to Loki (${message(err)})`);
  }
}

/** Calls the Proxmox API and returns its data. */
async function pve(method: string, path: string, form?: Record<string, string>): Promise<any> {
  const args = ["-sS", "--max-time", "60", "--config", "-", "-X", method];
  if (CONFIG.insecure) args.push("-k");
  if (form) args.push("--data", new URLSearchParams(form).toString());
  args.push(CONFIG.api + path);
  const child = new Deno.Command("curl", { args, stdin: "piped", stdout: "piped", stderr: "piped" }).spawn();
  const writer = child.stdin.getWriter();
  await writer.write(new TextEncoder().encode(
    `write-out = "\\n%{http_code}"\nheader = "Authorization: PVEAPIToken=${TOKEN}"\n`,
  ));
  await writer.close();
  const out = await child.output();
  const text = new TextDecoder().decode(out.stdout);
  if (!out.success) throw new Error(`proxmox ${method} ${path}: ${new TextDecoder().decode(out.stderr).trim()}`);
  const cut = text.lastIndexOf("\n");
  const status = Number(text.slice(cut + 1));
  const body = text.slice(0, cut);
  if (status !== 200) throw new Error(`proxmox ${method} ${path}: ${status} ${body.trim()}`);
  return JSON.parse(body).data;
}

/** Waits for a Proxmox task and returns its exit status. */
async function waitTask(upid: string): Promise<string> {
  const started = Date.now();
  for (;;) {
    const st = await pve("GET", `/nodes/${CONFIG.node}/tasks/${encodeURIComponent(upid)}/status`);
    if (st?.status === "stopped") return String(st.exitstatus ?? "");
    if (Date.now() - started > TASK_TIMEOUT_MS) return `still running after ${TASK_TIMEOUT_MS / 3_600_000} h`;
    await new Promise((r) => setTimeout(r, TASK_POLL_MS));
  }
}

/** The last lines of a task's log, for the report. */
async function taskLog(upid: string): Promise<string> {
  try {
    const lines: any[] = await pve("GET", `/nodes/${CONFIG.node}/tasks/${encodeURIComponent(upid)}/log?limit=1000`);
    return lines.map((l) => l.t).filter((t) => /ERROR|error|WARN|failed/.test(t)).slice(-5).join(" | ");
  } catch (err) {
    return `(no log: ${message(err)})`;
  }
}

/** Runs a command in a Stack's service, through a Komodo terminal: its output and exit code. */
async function runIn(d: { stack: string; service: string }, command: string): Promise<{ output: string; code: string }> {
  const lines: string[] = [];
  let code = "";
  const terminal = `urbex-backup-${d.service}`;
  await deadline(
    komodo.execute_stack_service_terminal(
      { stack: d.stack, service: d.service, terminal, command, init: { command: "sh", recreate: "Always" as any } },
      { onLine: (l: string) => void lines.push(l), onFinish: (c: string) => void (code = c) },
    ),
    DUMP_TIMEOUT_MS,
    `dump in ${d.stack}`,
  );
  try {
    await komodo.write("DeleteTerminal", { target: { type: "Stack", params: { stack: d.stack, service: d.service } }, terminal });
  } catch { /* gone with its container, or never made */ }
  return { output: lines.join("\n").trim(), code: code.trim() };
}

/** Komodo's Stacks: their names and tags, the tags' names, their states. */
interface Stacks {
  list: { name: string; tags: string[] }[];
  tagNames: Record<string, string>;
  states: Record<string, string>;
}

async function listStacks(): Promise<Stacks> {
  const stacks: any[] = await deadline(komodo.read("ListStacks", {}), CALL_TIMEOUT_MS, "listing stacks");
  const tags: any[] = await deadline(komodo.read("ListTags", {}), CALL_TIMEOUT_MS, "listing tags");
  const tagNames: Record<string, string> = {};
  for (const t of tags) tagNames[t._id?.$oid ?? t.id ?? ""] = t.name;
  const states: Record<string, string> = {};
  for (const s of stacks) states[s.name] = String(s.info?.state ?? "");
  return { list: stacks.map((s) => ({ name: s.name, tags: s.tags ?? [] })), tagNames, states };
}

/** Dumps the databases; returns the failures. */
async function dumpDatabases(stacks: Stacks, log: (line: string) => void): Promise<string[]> {
  const failures: string[] = [];
  if (dumpsPlatform(CONFIG)) {
    try {
      const update: any = await deadline(komodo.execute_and_poll("BackupCoreDatabase", {}), DUMP_TIMEOUT_MS, "Komodo's database");
      if (update?.success === false) throw new Error("BackupCoreDatabase failed: see its update in Komodo");
      log("komodo: database backed up to /etc/komodo/backups");
    } catch (err) {
      failures.push(`komodo: database not dumped (${message(err)})`);
    }
  }
  const { states } = stacks;
  const projects = projectDumps(stacks.list, stacks.tagNames);
  for (const d of dumps(CONFIG, projects)) {
    if (states[d.stack] !== undefined && states[d.stack] !== "running") {
      failures.push(`${d.stack}: not dumped, the stack is ${states[d.stack] || "unknown"}`);
      continue;
    }
    try {
      const { output, code } = await runIn(d, dumpCommand(d));
      if (code !== "0") throw new Error(`exit ${code || "unknown"}: ${output.split("\n").slice(-3).join(" | ")}`);
      log(`${d.stack}: ${d.kind} dumped`);
    } catch (err) {
      failures.push(`${d.stack}: ${d.kind} not dumped (${message(err)})`);
    }
  }
  return failures;
}

/** Backs up the pool's machines with vzdump; returns the failures, and what it then sees on the storage. */
async function backUpMachines(log: (line: string) => void): Promise<{ failures: string[]; seen: Seen }> {
  const resources: Resource[] = await pve("GET", "/cluster/resources?type=vm");
  const machines = selectMachines(resources, CONFIG);
  if (machines.length === 0) return { seen: [], failures: [`no machine of pool ${CONFIG.pool} on ${CONFIG.node} to back up: does the backup token have Pool.Audit and VM.Audit on the pool? Proxmox names a machine's pool only with Pool.Audit`] };
  const storage = await pve("GET", `/nodes/${CONFIG.node}/storage/${encodeURIComponent(CONFIG.storage)}/status`);
  const failures: string[] = [];
  for (const run of runs(machines, CONFIG)) {
    try {
      const upid: string = await pve("POST", `/nodes/${CONFIG.node}/vzdump`, vzdumpForm(run, CONFIG, String(storage?.type ?? "")));
      const exit = await waitTask(upid);
      if (!taskSucceeded(exit)) throw new Error(`${exit}: ${await taskLog(upid)}`);
      log(`vzdump ${run.mode} of ${run.names.join(", ")} to ${CONFIG.storage}: ${exit}`);
    } catch (err) {
      failures.push(`vzdump ${run.mode} of ${run.names.join(", ")} to ${CONFIG.storage} failed (${message(err)})`);
    }
  }
  // The retention, machine by machine: only the backed-up machines'
  // backups, never another guest's.
  let removed = 0;
  for (const m of machines) {
    const path = prunePath(CONFIG, m.vmid);
    try {
      const gone = pruned(await pve("GET", path));
      if (gone.length === 0) continue;
      const upid = await pve("DELETE", path);
      if (typeof upid === "string" && upid.startsWith("UPID:")) {
        const exit = await waitTask(upid);
        if (!taskSucceeded(exit)) throw new Error(exit);
      }
      removed += gone.length;
      log(`${m.name}: ${gone.length} old backup(s) removed (${gone.join(", ")})`);
    } catch (err) {
      failures.push(`${m.name}: old backups not pruned (${message(err)})`);
    }
  }
  if (removed === 0) log(`retention ${pruneBackups(CONFIG.keep)}: nothing to remove`);
  // What the storage has now, machine by machine.
  const seen: Seen = [];
  for (const m of machines) {
    const machine = m.name ?? String(m.vmid);
    try {
      seen.push({ machine, latest: proxmoxLatest(await pve("GET", backupsPath(CONFIG, m.vmid))) ?? null });
    } catch (err) {
      seen.push({ machine, latest: undefined });
      failures.push(`${machine}: its backups on ${CONFIG.storage} not listed (${message(err)})`);
    }
  }
  return { failures, seen };
}

/** The projects' backup Stacks, from their environments' variables; returns them and the failures. */
async function projectStacks(stacks: Stacks): Promise<{ stacks: FileStack[]; failures: string[] }> {
  const out: FileStack[] = [];
  const failures: string[] = [];
  for (const name of projectBackupVariables(stacks.list, stacks.tagNames)) {
    try {
      const value = await variable(name);
      if (value === undefined) continue; // the environment is going: urbex destroy removes it first
      const parsed = parseProjectStacks(value);
      if (!parsed) throw new Error("not a list of backup Stacks: run urbex apply for the environment");
      out.push(...parsed);
    } catch (err) {
      failures.push(`${name}: not read, so its environment isn't backed up (${message(err)})`);
    }
  }
  return { stacks: out, failures };
}

/** The file layer: restic in each backup Stack, then the retention; returns the failures, and the snapshots it then sees. */
async function backUpFiles(files: FilesConfig, all: Stacks, log: (line: string) => void): Promise<{ failures: string[]; seen: Seen }> {
  const failures: string[] = [];
  const projects = await projectStacks(all);
  failures.push(...projects.failures);
  const stacks = [...files.stacks, ...projects.stacks];
  let first: FileStack | undefined; // the first Stack that backed up
  for (const s of stacks) {
    // A command that fails is reported, and the volumes are copied
    // anyway: a copy without the flush beats none.
    for (const b of s.before ?? []) {
      try {
        const { output, code } = await runIn(b, beforeCommand(b));
        if (code !== "0") throw new Error(`exit ${code || "unknown"}: ${output.split("\n").slice(-3).join(" | ")}`);
        log(`${b.stack}: backup.before done`);
      } catch (err) {
        failures.push(`${b.stack}: backup.before failed, its volumes copied anyway (${message(err)})`);
      }
    }
    try {
      const { output, code } = await runIn({ stack: s.stack, service: "restic" }, resticBackupCommand(s));
      if (code !== "0") throw new Error(`exit ${code || "unknown"}: ${output.split("\n").slice(-3).join(" | ")}`);
      log(`restic ${s.host}: ${resticSummary(output)}`);
      first ??= s;
    } catch (err) {
      failures.push(`restic ${s.host}: not backed up (${message(err)})`);
    }
  }
  // The retention, once for the repository, from the first Stack that
  // backed up: no snapshot is forgotten on a day nothing was saved.
  if (first) failures.push(...await resticMaintenance(files, first, log));
  // Each machine's last snapshot, saved today or not.
  const seen: Seen = [];
  for (const s of stacks) {
    try {
      const { output, code } = await runIn({ stack: s.stack, service: "restic" }, resticLatestCommand(s));
      const latest = code === "0" ? resticLatest(output) : undefined;
      if (latest === undefined) throw new Error(`exit ${code || "unknown"}: ${output.split("\n").slice(-3).join(" | ")}`);
      seen.push({ machine: s.host, latest });
    } catch (err) {
      seen.push({ machine: s.host, latest: undefined });
      failures.push(`restic ${s.host}: snapshots not listed (${message(err)})`);
    }
  }
  return { failures, seen };
}

/** restic forget, prune and check, from the Stack first; returns the failures. */
async function resticMaintenance(files: FilesConfig, first: FileStack, log: (line: string) => void): Promise<string[]> {
  const failures: string[] = [];
  const m = maintenance(new Date());
  const steps: [string, string][] = [[`forget${m.prune ? " and prune" : ""}`, resticForgetCommand(files.keep, m.prune)]];
  if (m.check) steps.push(["check", RESTIC_CHECK]);
  for (const [what, command] of steps) {
    try {
      const { output, code } = await runIn({ stack: first.stack, service: "restic" }, command);
      if (code !== "0") throw new Error(`exit ${code || "unknown"}: ${output.split("\n").slice(-3).join(" | ")}`);
      log(`restic ${what}: done`);
    } catch (err) {
      failures.push(`restic ${what} failed (${message(err)})`);
    }
  }
  return failures;
}

// Variables are read by name, never listed (urbforge/urbex-cli#55), as
// the reconciler does: GetVariable answers this for one that doesn't
// exist.
const NO_VARIABLE = "no variable found";

/** The named variable's value; undefined if it doesn't exist. */
async function variable(name: string): Promise<string | undefined> {
  try {
    const v: any = await deadline(komodo.read("GetVariable", { name }), CALL_TIMEOUT_MS, `reading ${name}`);
    return String(v?.value ?? "");
  } catch (err) {
    if (message(err).includes(NO_VARIABLE)) return undefined;
    throw err;
  }
}

/**
 * Keeps the run's state in URBEX_BACKUP_STATE and writes it to
 * METRICS_FILE (written aside, then renamed: a scrape never reads half of
 * it); returns the failures.
 */
async function saveState(seen: Partial<Record<Layer, Seen>>, run: { at: number; ok: boolean; failures: string[] }): Promise<string[]> {
  const failures: string[] = [];
  let prev: string | undefined;
  try {
    prev = await variable(STATE_VARIABLE);
  } catch (err) {
    failures.push(`state: ${STATE_VARIABLE} not read (${message(err)})`);
  }
  const layers: Layer[] = [...(CONFIG.proxmox ? ["proxmox" as Layer] : []), ...(CONFIG.files ? ["files" as Layer] : [])];
  const state = nextBackupState(parseBackupState(prev), layers, seen, run);
  const value = JSON.stringify(state);
  try {
    const call = prev !== undefined
      ? komodo.write("UpdateVariableValue", { name: STATE_VARIABLE, value })
      : komodo.write("CreateVariable", { name: STATE_VARIABLE, value, description: "Managed by urbex-backup: each machine's last backups, the last run", is_secret: false });
    await deadline(call, CALL_TIMEOUT_MS, `saving ${STATE_VARIABLE}`);
  } catch (err) {
    failures.push(`state: ${STATE_VARIABLE} not saved (${message(err)})`);
  }
  try {
    await Deno.writeTextFile(`${METRICS_FILE}.tmp`, backupMetrics(state));
    await Deno.rename(`${METRICS_FILE}.tmp`, METRICS_FILE);
  } catch (err) {
    failures.push(`state: ${METRICS_FILE} not written, so Grafana doesn't see the backups (${message(err)}): run urbex bootstrap`);
  }
  return failures;
}

async function main(): Promise<void> {
  const lines: string[] = [];
  const log = (line: string) => {
    lines.push(line);
    console.log(line);
  };
  const started = Date.now();
  const failures: string[] = [];
  const seen: Partial<Record<Layer, Seen>> = {};
  let stacks: Stacks | undefined;
  try {
    stacks = await listStacks();
    failures.push(...await dumpDatabases(stacks, log));
  } catch (err) {
    failures.push(`dumps: ${message(err)}`);
  }
  if (ARGS?.DUMPS_ONLY) {
    log("dumps only: no backups this run");
  } else {
    if (CONFIG.proxmox) {
      try {
        const r = await backUpMachines(log);
        failures.push(...r.failures);
        seen.proxmox = r.seen;
      } catch (err) {
        failures.push(`proxmox: ${message(err)}`);
      }
    }
    if (CONFIG.files) {
      try {
        const r = await backUpFiles(CONFIG.files, stacks ?? { list: [], tagNames: {}, states: {} }, log);
        failures.push(...r.failures);
        seen.files = r.seen;
      } catch (err) {
        failures.push(`files: ${message(err)}`);
      }
    }
    // The state says whether the run failed: what fails saving it
    // can't be in it, but fails the run and goes to Loki.
    const at = Math.floor(Date.now() / 1000);
    failures.push(...await saveState(seen, { at, ok: failures.length === 0, failures: [...failures] }));
  }
  for (const f of failures) console.log(`FAILED ${f}`);
  const took = Math.round((Date.now() - started) / 1000);
  await report(`backup ${failures.length === 0 ? "ok" : "failed"} in ${took} s: ${lines.join("; ")}`, failures);
  if (failures.length > 0) throw new Error(failures.join("; "));
}

await main();
