// Komodo Action "urbex-deploy" - managed by urbex bootstrap. It runs the
// Procedure urbex-gitops, which deploys the Stacks whose files changed in
// the GitOps repo, one run at a time. See deploy_logic.ts, which bootstrap
// puts in front of this file, and urbforge/urbex-cli#213.
//
// It is what runs on every push to the GitOps repo (its webhook), every
// 15 minutes (its schedule), and when urbex or the Action urbex-release
// ask for a deploy. Komodo fails a run of a Procedure that is already
// running ("Resource is busy"), and the push behind it waits for the next
// one; an Action can run many times at once. So each run of this one
// waits for its turn, and leaves it to a later run if there is one: that
// run deploys the repo as it is then, this one's push included.

const PROCEDURE = "urbex-gitops";
const LATEST_VARIABLE = "URBEX_DEPLOY_LATEST"; // created by urbex bootstrap
const LOOK_EVERY_MS = 1000;
// Between saying it is the latest run and its first look at the Procedure.
// A run before it either sees it and leaves, or had already seen itself as
// the latest and starts the Procedure meanwhile: this one then finds it
// running. Without the pause both could start it, and one would fail.
const SETTLE_MS = 2000;
// A deploy can rebuild an image (Keycloak's, over 10 minutes on a slow disk).
const GIVE_UP_MS = 40 * 60 * 1000;

const id = crypto.randomUUID();
const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

/** When the Procedure's last run ended; 0 if it never ran, or still runs. */
async function lastEnd(procedureId: string): Promise<number> {
  const { updates } = await komodo.read("ListUpdates", {
    query: { operation: "RunProcedure", "target.id": procedureId },
  } as any);
  if (updates.length === 0) return 0;
  return (await komodo.read("GetUpdate", { id: updates[0].id })).end_ts ?? 0;
}

async function main(): Promise<void> {
  await komodo.write("UpdateVariableValue", { name: LATEST_VARIABLE, value: id });
  const procedure: any = await komodo.read("GetProcedure", { procedure: PROCEDURE });
  const procedureId = procedure._id.$oid;
  const deadline = Date.now() + GIVE_UP_MS;
  await sleep(SETTLE_MS);
  let waited = false;
  while (Date.now() < deadline) {
    const state: any = await komodo.read("GetProcedureActionState", { procedure: PROCEDURE });
    const ended = await lastEnd(procedureId);
    // Read last, right before the run it allows: see SETTLE_MS.
    const latest = (await komodo.read("GetVariable", { name: LATEST_VARIABLE })).value;
    const what = next({ id, latest, running: Boolean(state?.running), ended, now: Date.now() });
    if (what === "superseded") {
      console.log("A later run deploys the GitOps repo, with what this one was started for: nothing to do.");
      return;
    }
    if (what === "wait") {
      if (!waited) console.log(`Waiting for the last run of ${PROCEDURE}...`);
      waited = true;
      await sleep(LOOK_EVERY_MS);
      continue;
    }
    const update: any = await komodo.execute_and_poll("RunProcedure", { procedure: PROCEDURE });
    if (update.success) {
      console.log(`${PROCEDURE} ran: every Stack whose files changed is deployed.`);
      return;
    }
    // Started by hand in Komodo at the same moment, or a Stack being
    // deployed by someone else: try again.
    if (!refusedAsBusy(update.logs ?? [])) {
      throw new Error(`${PROCEDURE} failed: see its last update in Komodo > Procedures > ${PROCEDURE}`);
    }
    await sleep(LOOK_EVERY_MS);
  }
  throw new Error(`${PROCEDURE} was still running after ${GIVE_UP_MS / 60000} minutes`);
}

await main();
