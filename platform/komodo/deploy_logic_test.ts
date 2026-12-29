// deno test platform/komodo - when urbex-deploy runs the Procedure (deploy_logic.ts).
import { CACHE_MS, next, refusedAsBusy } from "./deploy_logic.ts";

function eq<T>(got: T, want: T, what: string) {
  if (JSON.stringify(got) !== JSON.stringify(want)) {
    throw new Error(`${what}: got ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
  }
}

const s = { id: "b", latest: "b", running: false, ended: 0, now: 100_000 };

Deno.test("one run: its turn when the Procedure is idle, and the repo isn't cached", () => {
  eq(next(s), "run", "idle");
  eq(next({ ...s, running: true }), "wait", "running");
  eq(next({ ...s, ended: s.now - CACHE_MS + 1 }), "wait", "just ended");
  eq(next({ ...s, ended: s.now - CACHE_MS }), "run", "ended long enough ago");
  eq(next({ ...s, ended: s.now + 60_000 }), "run", "a clock set back doesn't hold it");
});

Deno.test("a later run supersedes this one; an unknown one doesn't", () => {
  eq(next({ ...s, latest: "c", running: true }), "superseded", "a later run");
  eq(next({ ...s, latest: "" }), "run", "no latest run recorded");
});

Deno.test("refused as busy", () => {
  eq(refusedAsBusy([{ success: false, stderr: "<span>ERROR</span>: Resource is busy" }]), true, "busy");
  eq(refusedAsBusy([{ success: true, stdout: "Resource is busy" }, { success: false, stderr: "boom" }]), false, "another failure");
});

// Pushes at the given times, each deploy lasting `takes`: every run looks
// once a second. Returns the Procedure's runs, as [start, end].
function simulate(pushes: number[], takes: number): number[][] {
  let latest = "", busyUntil = 0, ended = 0;
  const runs: number[][] = [];
  const waiting = new Set<string>();
  for (let now = 100_000; now < 400_000; now += 250) {
    if (busyUntil && now >= busyUntil) [ended, busyUntil] = [busyUntil, 0];
    for (const p of pushes) if (100_000 + p === now) waiting.add(latest = String(p));
    for (const id of [...waiting]) {
      if ((now - 100_000 - Number(id)) % 1000 !== 0) continue;
      const what = next({ id, latest, running: busyUntil > 0, ended, now });
      if (what === "wait") continue;
      waiting.delete(id);
      if (what === "run") {
        busyUntil = now + takes;
        runs.push([now - 100_000, now - 100_000 + takes]);
      }
    }
  }
  return runs;
}

Deno.test("pushes in a row: the runs never overlap, and one starts after the last push", () => {
  for (const pushes of [[0, 6000, 12000, 18000], [0, 250, 500, 750], [0, 10_000], [0]]) {
    for (const takes of [1000, 15_000, 60_000]) {
      const runs = simulate(pushes, takes);
      for (let i = 1; i < runs.length; i++) {
        if (runs[i][0] < runs[i - 1][1] + CACHE_MS) throw new Error(`${pushes}, ${takes}: runs overlap or are too close: ${JSON.stringify(runs)}`);
      }
      if (runs[runs.length - 1][0] < pushes[pushes.length - 1]) throw new Error(`${pushes}, ${takes}: the last push isn't deployed: ${JSON.stringify(runs)}`);
    }
  }
  eq(simulate([0, 1000, 2000, 3000], 15_000).length, 2, "four pushes during a deploy: that one, then one for the rest");
});
