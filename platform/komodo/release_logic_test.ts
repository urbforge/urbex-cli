// deno test platform/komodo - how the release Action reports a build (release_logic.ts).
import { BUILD_CGROUP, buildArguments, buildFailure, outOfMemory, refusedAsBusy, supersededBy, type StageLog } from "./release_logic.ts";

function assert(cond: unknown, msg: string): asserts cond {
  if (!cond) throw new Error(msg);
}

const ok: StageLog = { stage: "Clone Repo", success: true, stdout: "busybox: build busy" };
const failed = (stderr: string, stdout = ""): StageLog => ({ stage: "Docker Build", success: false, stdout, stderr });
// What Docker 29 says when a step goes over its cgroup's limit.
const oom = failed(
  'ERROR: failed to build: failed to solve: ResourceExhausted: process "/bin/sh -c mvn package" did not complete successfully: cannot allocate memory',
);

Deno.test("the build arguments keep what was set by hand, and set the cgroup once", () => {
  const ours = `--cgroup-parent=${BUILD_CGROUP}`;
  const eq = (got: string[], want: string[]) => assert(JSON.stringify(got) === JSON.stringify(want), `got ${got}, want ${want}`);
  eq(buildArguments([]), [ours]);
  eq(buildArguments(["--add-host=a:1.2.3.4", "--no-cache"]), ["--add-host=a:1.2.3.4", "--no-cache", ours]);
  eq(buildArguments(buildArguments(["--no-cache"])), ["--no-cache", ours]);
  eq(buildArguments(["--cgroup-parent", "other", "--cgroup-parent other", "--no-cache"]), ["--no-cache", ours]);
});

Deno.test("a commit is superseded once main's head is another one", () => {
  assert(supersededBy("b", "a") === "b", "main moved on");
  assert(supersededBy("a", "a") === undefined, "still the head");
  assert(supersededBy(undefined, "a") === undefined, "an unknown head doesn't skip a build");
});

Deno.test("a refused run is busy, a failed build that mentions busybox isn't", () => {
  assert(refusedAsBusy([failed("Build busy")]), "Build busy");
  assert(refusedAsBusy([failed("ERROR: Resource is busy")]), "Resource is busy");
  assert(!refusedAsBusy([ok, failed("FROM docker.io/library/busybox: not found")]), "busybox");
  assert(!refusedAsBusy([ok]), "a successful stage");
});

Deno.test("out of memory: the limit, a killed process, the JVM and Node giving up", () => {
  assert(outOfMemory([oom]), "ResourceExhausted");
  assert(outOfMemory([failed("did not complete successfully: exit code: 137")]), "137");
  assert(outOfMemory([failed("java.lang.OutOfMemoryError: Java heap space")]), "JVM");
  assert(outOfMemory([failed("FATAL ERROR: JavaScript heap out of memory")]), "Node");
  assert(!outOfMemory([failed("did not complete successfully: exit code: 1")]), "a plain failure");
});

Deno.test("the failure names the build and shows the end of its log", () => {
  const log = Array.from({ length: 200 }, (_, i) => `line ${i}`).join("\n") + "\n<b>main.go:3: undefined: x</b>";
  const got = buildFailure("hello-api", "1234567890", [ok, failed(log)]);
  assert(got.startsWith("build of 1234567 failed for hello-api\n"), got);
  assert(got.includes("\nmain.go:3: undefined: x\n"), "the last line, without HTML: " + got);
  assert(got.includes("line 199") && !got.includes("line 100\n"), "only the end: " + got);
  assert(got.includes("Komodo > Builds > hello-api"), "where the whole log is");
  assert(!got.includes("out of memory"), "no memory hint for a plain failure");
  assert(buildFailure("hello-api", "1234567890", [oom]).includes("raise resources.komodo.memory"), "the memory hint");
});

Deno.test("a very long line is cut, and no log at all still reports", () => {
  assert(buildFailure("a", "1234567890", [failed("x".repeat(50_000))]).length < 2500, "too long");
  assert(buildFailure("a", "1234567890", []).includes("Komodo > Builds > a"), "no logs");
});
