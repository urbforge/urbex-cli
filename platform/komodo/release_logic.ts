// What the release Action (release.ts) decides about builds, without
// Komodo or the forge: how a failed build is reported and whether it ran
// out of memory. urbforge/urbex-cli#226.
// urbex bootstrap puts this file, without its exports, in front of
// release.ts; deno test platform/komodo tests it.

/**
 * The cgroup every build's RUN steps run in: a systemd slice on Komodo's
 * LXC whose memory limit leaves room for Komodo and Periphery (Ansible
 * role komodo). Docker's builder takes it as a path, not as a unit name:
 * without a "-" the two are the same.
 */
export const BUILD_CGROUP = "urbexbuild.slice";

/**
 * A Build's extra arguments for docker build: those set by hand in
 * Komodo stay, but for the cgroup, which is urbex's.
 */
export function buildArguments(current: string[]): string[] {
  const kept: string[] = [];
  for (let i = 0; i < current.length; i++) {
    if (current[i].trim() === "--cgroup-parent") i++; // and its value
    else if (!/^\s*--cgroup-parent[=\s]/.test(current[i])) kept.push(current[i]);
  }
  return [...kept, `--cgroup-parent=${BUILD_CGROUP}`];
}

/**
 * The newer commit main has moved on to, if a run for `commit` has
 * nothing left to do: that commit's own run builds and deploys it.
 * undefined while `commit` is main's head, and if the head is unknown.
 */
export function supersededBy(head: string | undefined, commit: string): string | undefined {
  return head && head !== commit ? head : undefined;
}

/** One stage of a Komodo Update. */
export interface StageLog {
  stage?: string;
  success?: boolean;
  stdout?: string;
  stderr?: string;
}

const LOG_LINES = 40;
const LOG_CHARS = 1800;

function text(log: StageLog): string {
  return [log.stdout, log.stderr].map((s) => (s ?? "").replace(/<[^>]+>/g, "").trim()).filter(Boolean).join("\n");
}

function failedStages(logs: StageLog[]): StageLog[] {
  return logs.filter((l) => l.success === false);
}

/**
 * Whether Komodo refused the run because the Build is already running.
 * Its answer is a line of its own ("Build busy", "Resource is busy"): a
 * build's output that says "busybox" is a failure like any other.
 */
export function refusedAsBusy(logs: StageLog[]): boolean {
  return failedStages(logs).some((l) => /\b(build|resource)( is)? busy\b/i.test(text(l)));
}

/** Whether a build was stopped, or gave up, for lack of memory. */
export function outOfMemory(logs: StageLog[]): boolean {
  return failedStages(logs).some((l) =>
    /ResourceExhausted|cannot allocate memory|exit code: 137\b|OutOfMemoryError|heap out of memory/i.test(text(l))
  );
}

/** Why a build failed, for urbex apply and Komodo: the end of its log. */
export function buildFailure(name: string, commit: string, logs: StageLog[]): string {
  const failed = failedStages(logs)[0];
  const lines = [`build of ${commit.slice(0, 7)} failed for ${name}`];
  if (outOfMemory(logs)) {
    lines.push(
      "It ran out of memory: the builds share the memory of Komodo's LXC, less 768 MiB for Komodo. " +
        "For more, raise resources.komodo.memory in urbex.platform.yaml (2Gi by default) and run 'urbex bootstrap'; " +
        "or make the build need less: see 'A build ran out of memory' in Urbex's docs, docs/cookbook.md.",
    );
  }
  let end = failed ? text(failed).split("\n").slice(-LOG_LINES).join("\n") : "";
  if (end.length > LOG_CHARS) end = "..." + end.slice(-LOG_CHARS);
  if (end) lines.push(`The end of its log (stage "${failed.stage ?? "?"}"):`, end);
  lines.push(`The whole log: Komodo > Builds > ${name}.`);
  return lines.join("\n");
}
