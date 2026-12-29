// What the Action urbex-deploy (deploy.ts) does next, without Komodo:
// how the runs asked for close together - pushes, urbex, the schedule -
// become one run of the Procedure urbex-gitops at a time.
// urbforge/urbex-cli#213.
// urbex bootstrap puts this file, without its exports, in front of
// deploy.ts; deno test platform/komodo tests it.

/**
 * Komodo keeps a repo it has pulled for a few seconds, and a run that
 * starts within them doesn't see a push made meanwhile.
 */
export const CACHE_MS = 6000;

export interface Situation {
  /** This run of the Action. */
  id: string;
  /** The last run of the Action that started; "" if unknown. */
  latest: string;
  /** Whether the Procedure is running. */
  running: boolean;
  /** When the Procedure's last run ended, in ms; 0 if unknown. */
  ended: number;
  now: number;
}

/**
 * "superseded": a later run deploys what this one would, the GitOps repo
 * as it is by then. "wait": the Procedure is running, or Komodo may still
 * have the repo as it was before the push. "run": it's this run's turn.
 */
export function next(s: Situation): "superseded" | "wait" | "run" {
  if (s.latest !== "" && s.latest !== s.id) return "superseded";
  if (s.running || (s.ended <= s.now && s.now - s.ended < CACHE_MS)) return "wait";
  return "run";
}

/** Whether Komodo refused the Procedure's run because it was running. */
export function refusedAsBusy(logs: { success?: boolean; stdout?: string; stderr?: string }[]): boolean {
  return logs.some((l) => l.success === false && /resource is busy/i.test(`${l.stderr ?? ""} ${l.stdout ?? ""}`));
}
