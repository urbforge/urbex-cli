package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/proxmoxapi"
	"github.com/urbforge/urbex-cli/internal/runner"
)

// groupedApps is an LXC group, tools, and an application of its own.
func groupedApps() *manifest.Manifest {
	return &manifest.Manifest{
		APIVersion: "urbex/v1", Project: "my-app", Environments: []string{"prod"},
		Services: []manifest.Service{
			{Name: "web", Image: "docker.io/library/nginx", Version: "1.29", Port: 80, LXC: "tools"},
			{Name: "who", Image: "docker.io/traefik/whoami", Version: "v1.11", Port: 8081, LXC: "tools", Public: true},
			{Name: "solo", Image: "docker.io/library/caddy", Version: "2.10", Port: 80},
		},
	}
}

// without returns m without the named services.
func without(m *manifest.Manifest, names ...string) *manifest.Manifest {
	c := *m
	c.Services = slices.DeleteFunc(slices.Clone(m.Services), func(s manifest.Service) bool { return slices.Contains(names, s.Name) })
	return &c
}

// writeMachines is what Terraform leaves: the machines of the environment.
func writeMachines(t *testing.T, dir string, hosts map[string]int) {
	t.Helper()
	var resources []string
	for host, vmid := range hosts {
		resources = append(resources, `{"module":"module.service[\"`+host+`\"]","mode":"managed","type":"proxmox_virtual_environment_container","name":"this","instances":[{"attributes":{"vm_id":`+strconv.Itoa(vmid)+`}}]}`)
	}
	path := filepath.Join(dir, "terraform", "projects", "my-app", "prod", "terraform.tfstate")
	if err := os.WriteFile(path, []byte(`{"version":4,"resources":[`+strings.Join(resources, ",")+`]}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runnerCalls tells see of each command before next runs it.
type runnerCalls struct {
	next runner.CommandRunner
	see  func(name string, args []string)
}

func (r runnerCalls) Run(ctx context.Context, c runner.Command) error {
	r.see(c.Name, c.Args)
	return r.next.Run(ctx, c)
}

// removalFixture is groupedApps applied to prod.
type removalFixture struct {
	t    *testing.T
	o    *Orchestrator
	ro   *fakeRollout
	out  interface{ String() string }
	vols *fakeVolumes
	opts Options
	vmid map[string]int
}

func newRemovalFixture(t *testing.T) *removalFixture {
	t.Helper()
	dir := t.TempDir()
	o, ro, _, out, _ := imagesOrchestrator(groupedApps())
	f := &removalFixture{t: t, o: o, ro: ro, out: out, vols: newFakeVolumes(), opts: Options{Env: "prod", GitOpsRepoPath: dir}}
	o.Volumes, o.Secrets = f.vols, memStore{}
	f.apply()
	ledger, err := o.loadLedger(f.opts)
	if err != nil {
		t.Fatal(err)
	}
	f.vmid = map[string]int{}
	for _, host := range []string{"my-app-tools-prod", "my-app-solo-prod"} {
		entry, _ := ledger.Lookup(host)
		f.vmid[host] = entry.VMID
	}
	writeMachines(t, dir, f.vmid)
	o.Proxmox = fakeLister{f.vmid["my-app-tools-prod"], f.vmid["my-app-solo-prod"]}
	out.Reset()
	return f
}

func (f *removalFixture) apply() {
	f.t.Helper()
	if err := f.o.Apply(context.Background(), f.opts); err != nil {
		f.t.Fatalf("Apply: %v\n%s", err, f.out)
	}
}

func (f *removalFixture) has(path string) bool {
	_, err := os.Stat(filepath.Join(f.opts.GitOpsRepoPath, filepath.FromSlash(path)))
	return err == nil
}

// An application taken out of an LXC group: plan names it and touches
// nothing, apply takes its Stack down on the machine that stays, and its
// folder goes with it (urbforge/urbex-cli#248).
func TestApply_RemovesAnApplicationThatLeftItsGroup(t *testing.T) {
	f := newRemovalFixture(t)
	f.o.Manifest = without(groupedApps(), "who")
	if err := f.o.Plan(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"who is no longer in urbex.yaml: apply deletes", "Komodo Stack my-app-who-prod", "environments/prod/my-app/who", "who.my-app."} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, f.out)
		}
	}
	if len(f.ro.removals) > 0 || !f.has("environments/prod/my-app/who") {
		t.Fatalf("plan must change nothing, removed %v", f.ro.removals)
	}

	f.apply()
	if got, want := strings.Join(f.ro.removals, "; "), "stack my-app-who-prod; staying my-app-solo-prod; staying my-app-tools-prod; build my-app-who"; got != want {
		t.Errorf("removed %q, want %q", got, want)
	}
	if f.has("environments/prod/my-app/who") || !f.has("environments/prod/my-app/web") || !f.has("environments/prod/my-app/solo") {
		t.Error("only who's folder must go")
	}

	f.ro.removals = nil
	f.apply()
	if len(f.ro.removals) > 0 {
		t.Errorf("a second apply has nothing to remove: %v", f.ro.removals)
	}
}

// An application with an LXC of its own: Terraform deletes the machine,
// apply what Komodo and the GitOps repo keep of it.
func TestApply_RemovesAnApplicationWithItsMachine(t *testing.T) {
	f := newRemovalFixture(t)
	f.o.Manifest = without(groupedApps(), "solo")
	run := f.o.Runner
	f.o.Runner = runnerCalls{run, func(name string, args []string) {
		if name == "terraform" && len(args) > 0 && args[0] == "apply" {
			if got := strings.Join(f.ro.removals, "; "); !strings.HasPrefix(got, "stack my-app-solo-prod") || strings.Contains(got, "staying my-app-solo-prod") {
				t.Errorf("its Stack goes first, not as on a machine that stays: %q", got)
			}
			writeMachines(t, f.opts.GitOpsRepoPath, map[string]int{"my-app-tools-prod": f.vmid["my-app-tools-prod"]})
		}
	}}
	writeAgent(t, f, "my-app-solo-prod", "my-app", "prod")
	writeAgent(t, f, "my-app-tools-prod", "my-app", "prod")
	writeAgent(t, f, "my-app-x-prod", "my", "prod") // project my, service app-x
	f.apply()
	if !slices.Contains(f.ro.removals, "host my-app-solo-prod") {
		t.Errorf("removals: %v", f.ro.removals)
	}
	for _, r := range f.ro.removals {
		if r == "host my-app-tools-prod" || r == "host my-app-x-prod" {
			t.Errorf("%s must stay", r)
		}
	}
}

func writeAgent(t *testing.T, f *removalFixture, host, project, env string) {
	t.Helper()
	dir := filepath.Join(f.opts.GitOpsRepoPath, filepath.FromSlash(bootstrap.TelemetryDir), host)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	compose := "services:\n  alloy:\n    labels:\n      urbex.project: \"" + project + "\"\n      urbex.env: \"" + env + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Its named volumes are on a machine that stays: apply refuses, before it
// changes anything, and with --delete-data empties them. A share stays.
func TestApply_RemovedApplicationWithVolumes(t *testing.T) {
	f := newRemovalFixture(t)
	vmid := f.vmid["my-app-tools-prod"]
	f.vols.mps[vmid] = []proxmoxapi.MountPoint{
		{Key: "mp0", Volume: "local-lvm:vm-1-disk-1", Path: "/srv/volumes/who/data", SizeGB: 4},
		{Key: "mp1", Volume: "local-lvm:vm-1-disk-2", Path: "/srv/volumes/web/data", SizeGB: 4},
		{Key: "mp2", Volume: "/tank/media", Path: "/srv/shares/media"},
		{Key: "mp3", Volume: "/tank/who", Path: "/srv/volumes/who/bound"},
	}
	f.o.Manifest = without(groupedApps(), "who")
	if err := f.o.Plan(context.Background(), f.opts); err != nil || !strings.Contains(f.out.String(), "without --delete-data, which deletes their data: who/data (on my-app-tools-prod).") {
		t.Errorf("plan (%v):\n%s", err, f.out)
	}
	err := f.o.Apply(context.Background(), f.opts)
	if err == nil || !strings.Contains(err.Error(), "who/data (on my-app-tools-prod)") || !strings.Contains(err.Error(), "urbex apply prod --delete-data") {
		t.Fatalf("apply must refuse and name the volumes, got %v", err)
	}
	if len(f.ro.removals) > 0 || !f.has("environments/prod/my-app/who") {
		t.Errorf("a refused apply removed %v", f.ro.removals)
	}

	var extra string
	f.o.Runner = runnerCalls{f.o.Runner, func(name string, args []string) {
		if i := slices.IndexFunc(args, func(a string) bool { return strings.Contains(a, "urbex_removed_volume_paths") }); name == "ansible-playbook" && i > 0 {
			extra = args[i]
		}
	}}
	f.opts.DeleteData = true
	f.apply()
	if want := `{"urbex_removed_volume_paths":{"my-app-tools-prod":["/srv/volumes/who/data"]}}`; extra != want {
		t.Errorf("volumes to empty: %s, want %s", extra, want)
	}
	extra = ""
	f.apply()
	if extra != "" {
		t.Errorf("the next apply empties %s again", extra)
	}
}

// An apply that stops halfway leaves the folder, and the next finishes.
func TestApply_RemovalResumes(t *testing.T) {
	f := newRemovalFixture(t)
	f.o.Manifest = without(groupedApps(), "who")
	f.ro.removeErr = errors.New("komodo is away")
	if err := f.o.Apply(context.Background(), f.opts); err == nil || !f.has("environments/prod/my-app/who") {
		t.Fatalf("the folder must stay until the Stack is gone (%v)", err)
	}
	// An agent that Ansible repairs doesn't stop apply.
	f.ro.removeErrOnce, f.ro.removals = true, nil
	f.apply()
	if !slices.Contains(f.ro.removals, "stack my-app-who-prod") || f.has("environments/prod/my-app/who") {
		t.Errorf("the second apply must finish: %v", f.ro.removals)
	}
}

// Only what urbex created for this project and environment goes: not a
// folder written by hand, nor another environment's or project's.
func TestApply_RemovesOnlyItsOwn(t *testing.T) {
	f := newRemovalFixture(t)
	write := func(path, text string) {
		t.Helper()
		full := filepath.Join(f.opts.GitOpsRepoPath, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const generated = "# Generated by urbex apply from the project's urbex.yaml - do not edit:\nservices: {}\n"
	write("environments/prod/my-app/mine/compose.yaml", "services: {}\n")
	write("environments/prod/my-app/notes/README.md", "hello")
	write("environments/staging/my-app/who/compose.yaml", generated)
	write("environments/prod/other/who/compose.yaml", generated)
	f.o.Manifest = without(groupedApps(), "who")
	f.apply()
	for _, path := range []string{"environments/prod/my-app/mine", "environments/prod/my-app/notes", "environments/staging/my-app/who", "environments/prod/other/who"} {
		if !f.has(path) {
			t.Errorf("%s must stay", path)
		}
	}
	// Staging has it still: its Build stays too.
	if got := strings.Join(f.ro.removals, "; "); got != "stack my-app-who-prod; staying my-app-solo-prod; staying my-app-tools-prod" {
		t.Errorf("removed %q", got)
	}
}

// The removed service's public route and record, and its internal name,
// go; a name that another project's service has too stays.
func TestApply_RemovedServiceLosesItsAddresses(t *testing.T) {
	for name, shared := range map[string]bool{"its own": false, "another project's too": true} {
		t.Run(name, func(t *testing.T) {
			o, fake, tunnel := cloudflareOrchestrator(t)
			dns, records := technitiumOrchestrator(t)
			o.Technitium, o.Images = dns.Technitium, &fakeImages{digests: map[string]string{}}
			m := validManifest()
			m.Services = []manifest.Service{{Name: "api", Runtime: "go", Port: 8080, Public: true}, {Name: "x-who", Runtime: "go", Port: 8081, Public: true}}
			o.Manifest = m
			dir := t.TempDir()
			opts := Options{Env: "prod", GitOpsRepoPath: dir}
			if err := o.Apply(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			const host, internal = "x-who-my-app-urbex.cubotto.net", "x-who.my-app.urbex.cubotto.net"
			if fake.RoutesOf(tunnel)[host] == "" || records.RecordIP("urbex.cubotto.net", internal) == "" {
				t.Fatalf("precondition: routes %v", fake.RoutesOf(tunnel))
			}
			if shared { // project who-my-app's service x
				other := filepath.Join(dir, "environments", "prod", "who-my-app", "x")
				os.MkdirAll(other, 0o755)
				os.WriteFile(filepath.Join(other, "compose.yaml"), []byte("# Generated by urbex apply\n"), 0o644)
			}
			o.Manifest = without(m, "x-who")
			if err := o.Apply(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			if got := fake.RoutesOf(tunnel)[host] != ""; got != shared {
				t.Errorf("route of %s there: %v, want %v", host, got, shared)
			}
			if got := slices.Contains(fake.RecordNames(), host); got != shared {
				t.Errorf("record of %s there: %v, want %v", host, got, shared)
			}
			if ip := records.RecordIP("urbex.cubotto.net", internal); ip != "" {
				t.Errorf("internal record left: %s", ip)
			}
			if fake.RoutesOf(tunnel)["api-my-app-urbex.cubotto.net"] == "" {
				t.Error("api must keep its route")
			}
		})
	}
}

// destroy takes what an earlier urbex left of a removed service too: with
// the environment's folder goes the only trace of it.
func TestDestroy_TakesRemovedServices(t *testing.T) {
	f := newRemovalFixture(t)
	f.o.Manifest = without(groupedApps(), "who")
	f.vols.mps[f.vmid["my-app-tools-prod"]] = []proxmoxapi.MountPoint{{Key: "mp0", Volume: "local-lvm:vm-1-disk-1", Path: "/srv/volumes/who/data", SizeGB: 4}}
	if err := f.o.Destroy(context.Background(), f.opts); err == nil || !strings.Contains(err.Error(), "who/data") {
		t.Fatalf("destroy must name the removed service's volumes, got %v", err)
	}
	f.opts.DeleteData = true
	if err := f.o.Destroy(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.ro.removals, "stack my-app-who-prod") {
		t.Errorf("removals: %v", f.ro.removals)
	}
}
