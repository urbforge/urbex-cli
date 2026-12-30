package provision

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/envrepo"
)

// plan says what apply does to the variables, prod included, by name and
// never by value (urbforge/urbex-cli#230).
func TestPlanAndApply_NameTheVariables(t *testing.T) {
	for _, env := range []string{"staging", "prod"} {
		t.Run(env, func(t *testing.T) {
			dir := t.TempDir()
			m := validManifest()
			m.Services[0].Env = map[string]map[string]string{env: {"A": "val-1", "B": "val-2", "KEPT": "val-3"}}
			o, _, _, out, _ := newOrchestrator(m)
			opts := Options{Env: env, GitOpsRepoPath: dir}
			run := func(f func(context.Context, Options) error) string {
				t.Helper()
				out.Reset()
				if err := f(context.Background(), opts); err != nil {
					t.Fatal(err)
				}
				lines := regexp.MustCompile(`(?m)^  `+m.Services[0].Name+`: .*$`).FindAllString(out.String(), -1)
				return strings.Join(lines, "\n")
			}
			run(o.Apply)
			file := filepath.Join(dir, "environments", env, m.Project, m.Services[0].Name, "config.env")
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(file, []byte(strings.Replace(string(data), "val-3", "val-by-hand", 1)), 0o644)

			m.Services[0].Env[env] = map[string]string{"A": "val-9", "NEW": "val-4", "KEPT": "val-3"}
			planned := run(o.Plan)
			for _, want := range []string{"added NEW; changed A; removed B - apply restarts it", "KEPT: kept as edited by hand"} {
				if !strings.Contains(planned, want) {
					t.Errorf("plan lacks %q:\n%s", want, planned)
				}
			}
			if after, _ := os.ReadFile(file); strings.Contains(string(after), "val-9") {
				t.Error("plan must not write config.env")
			}
			applied := run(o.Apply)
			if strings.ReplaceAll(planned, "apply restarts it", "it restarts") != applied {
				t.Errorf("plan:\n%s\napply:\n%s", planned, applied)
			}
			if strings.Contains(planned+applied, "val-") {
				t.Errorf("a value was printed:\n%s\n%s", planned, applied)
			}
			if again := run(o.Plan); strings.Contains(again, "restarts") {
				t.Errorf("after the apply nothing is left to do:\n%s", again)
			}
		})
	}
}

// A rollback with changes of env pending changes the version alone, the
// variables with references included, and names what it leaves out.
func TestDeploy_LeavesTheVariablesAsApplied(t *testing.T) {
	for name, deploy := range map[string]struct {
		opts   Options
		legacy bool // an environment applied by an urbex without the record
	}{
		"version":                 {opts: Options{Version: "1.0.0"}},
		"version, without record": {opts: Options{Version: "1.0.0"}, legacy: true},
		"follow main":             {opts: Options{FollowMain: true}},
		"update":                  {opts: Options{App: "db", Version: "17.7"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			m := linkedManifest()
			api := &m.Services[0]
			api.Env["staging"] = map[string]string{"A": "old-1", "GONE": "old-2", "DB": "${db.host}", "WAS_REF": "${db.host}", "WAS_PLAIN": "old-3", "DB_PW": "${db.password}"}
			o, ro, _, out, _ := imagesOrchestrator(m)
			store := memStore{}
			o.Secrets, o.Volumes = store, newFakeVolumes()
			ro.mainVersion = "a1b2c3d"
			apply(t, o, dir)
			folder := "environments/staging/my-app/api/"
			if deploy.legacy {
				os.Remove(filepath.Join(dir, folder, envrepo.AppliedFile))
				// As sops leaves the file, which memStore doesn't write: the
				// names in the clear.
				os.WriteFile(filepath.Join(dir, folder, envrepo.GeneratedSecretsFile), []byte("DB_PW=ENC[..]\nPGPASSWORD=ENC[..]\nsops_version=3\n"), 0o644)
			}
			secretsPath := envrepo.Repo{Path: dir}.GeneratedSecretsPath("staging", "my-app", "api")
			vars := func() string {
				return readFile(t, dir, folder+"config.env") + readFile(t, dir, folder+"urbex.env") + store[secretsPath]["DB_PW"] + store[secretsPath]["NEW_PW"]
			}
			before := vars()

			api.Env["staging"] = map[string]string{"A": "new", "DB": "x-${db.host}", "WAS_REF": "new", "WAS_PLAIN": "${db.host}", "DB_PW": "${db.password}", "NEW": "new", "NEW_REF": "${db.user}", "NEW_PW": "${db.password}"}
			if deploy.legacy {
				// Which literal was there and which reference changed is
				// in no record: only new ones can be told.
				api.Env["staging"]["DB"], api.Env["staging"]["WAS_REF"] = "${db.host}", "${db.host}"
			}
			out.Reset()
			opts := deploy.opts
			opts.Env, opts.GitOpsRepoPath = "staging", dir
			if err := o.Deploy(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			if after := vars(); after != before {
				t.Errorf("deploy changed the variables from\n%s\nto\n%s", before, after)
			}
			if opts.Version == "1.0.0" && version(t, dir, "staging", "api").Version != "1.0.0" {
				t.Error("the version must change")
			}
			for _, want := range []string{"NEW_PW", "NEW_REF", "deploy leaves them as they are", "'urbex plan staging', then 'urbex apply staging'"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("deploy should say %q:\n%s", want, out)
				}
			}
			if deploy.legacy {
				return
			}

			// The next apply still sees them all.
			out.Reset()
			apply(t, o, dir)
			if !strings.Contains(out.String(), "api: added NEW, NEW_PW, NEW_REF; changed A, DB, WAS_PLAIN, WAS_REF; removed GONE - it restarts") {
				t.Errorf("apply after the deploy:\n%s", out)
			}
			if got := readFile(t, dir, folder+"urbex.env"); !strings.Contains(got, "DB=x-db.") || strings.Contains(got, "WAS_REF") {
				t.Errorf("apply should bring the references:\n%s", got)
			}
		})
	}
}

// urbforge/urbex-cli#227: plan, apply and deploy name the services whose
// time zone changes.
func TestPlanApplyDeploy_NameTheTimezone(t *testing.T) {
	dir := t.TempDir()
	m := linkedManifest()
	o, ro, _, out, _ := imagesOrchestrator(m)
	o.Secrets, o.Volumes = memStore{}, newFakeVolumes()
	ro.mainVersion = "a1b2c3d"
	apply(t, o, dir)
	opts := Options{Env: "staging", GitOpsRepoPath: dir}
	const mix = "will mix old and new values"

	cfg := *o.Config
	cfg.Timezone = "Europe/Rome"
	o.Config = &cfg
	out.Reset()
	rollback := opts
	rollback.Version = "1.0.0"
	if err := o.Deploy(context.Background(), rollback); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "api: time zone Europe/Rome, was UTC\nTo bring them") {
		t.Errorf("deploy:\n%s", out)
	}
	out.Reset()
	if err := o.Plan(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "api: time zone Europe/Rome, was UTC - apply restarts it") || !strings.Contains(out.String(), mix) || strings.Contains(out.String(), "db: time zone") {
		t.Errorf("plan:\n%s", out)
	}
	out.Reset()
	apply(t, o, dir)
	if !strings.Contains(out.String(), "api: time zone Europe/Rome, was UTC - it restarts") || !strings.Contains(out.String(), mix) {
		t.Errorf("apply:\n%s", out)
	}
	if got := readFile(t, dir, "environments/staging/my-app/api/urbex.defaults.env"); !strings.Contains(got, "TZ=Europe/Rome\n") {
		t.Errorf("defaults:\n%s", got)
	}
	out.Reset()
	apply(t, o, dir)
	if strings.Contains(out.String(), "time zone") {
		t.Errorf("a second apply has nothing to say:\n%s", out)
	}
}

// The first apply after an older urbex says which secrets and variables
// arrive differently, by name; the next one has nothing to say
// (urbforge/urbex-cli#244).
func TestPlanAndApply_NameWhatComposeChanged(t *testing.T) {
	dir := t.TempDir()
	m := validManifest()
	name := m.Services[0].Name
	m.Services[0].Env = map[string]map[string]string{"prod": {"A": "val$1", "B": "val$x"}}
	o, _, _, out, _ := newOrchestrator(m)
	service := filepath.Join(dir, "environments", "prod", m.Project, name)
	secretsFile := filepath.Join(service, "secrets.sops.env")
	store := memStore{}
	o.Secrets = store
	opts := Options{Env: "prod", GitOpsRepoPath: dir}
	run := func(f func(context.Context, Options) error) string {
		t.Helper()
		out.Reset()
		if err := f(context.Background(), opts); err != nil {
			t.Fatal(err)
		}
		return strings.Join(regexp.MustCompile(`(?m)^  `+name+`: .*$`).FindAllString(out.String(), -1), "\n")
	}
	run(o.Apply)
	// As an older urbex left it.
	for _, file := range []string{"config.env", "urbex.applied.env"} {
		data, err := os.ReadFile(filepath.Join(service, file))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(service, file), []byte(strings.Replace(string(data), `"val\$x"`, "val$x", 1)), 0o644)
	}
	compose := filepath.Join(service, "compose.yaml")
	data, _ := os.ReadFile(compose)
	os.WriteFile(compose, []byte(strings.ReplaceAll(string(data), "        format: raw\n", "")), 0o644)
	if err := store.Write(context.Background(), secretsFile, map[string]string{"CUT": "val #1", "QUOTED": `"val"`, "PLAIN": "val"}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(secretsFile, []byte("CUT=ENC[]\nQUOTED=ENC[]\nPLAIN=ENC[]\nsops_version=3\n"), 0o644)

	planned := run(o.Plan)
	for _, want := range []string{
		"changed B; secrets that arrive as they are CUT, QUOTED - apply restarts it",
		"B, CUT, QUOTED: until now Compose changed the value",
	} {
		if !strings.Contains(planned, want) {
			t.Errorf("plan lacks %q:\n%s", want, planned)
		}
	}
	if regexp.MustCompile(`val\b`).MatchString(planned) {
		t.Errorf("a value was printed:\n%s", planned)
	}
	if applied := run(o.Apply); strings.ReplaceAll(planned, "apply restarts it", "it restarts") != applied {
		t.Errorf("plan:\n%s\napply:\n%s", planned, applied)
	}
	if again := run(o.Plan); again != "" {
		t.Errorf("after the apply nothing is left to say:\n%s", again)
	}

	// An edit with sops that Compose would refuse.
	os.WriteFile(secretsFile, []byte("export CUT=ENC[]\nsops_version=3\n"), 0o644)
	if err := o.Plan(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "export CUT") {
		t.Errorf("a name with a space must stop the plan, got %v", err)
	}
}
