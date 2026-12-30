package envrepo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/manifest"
)

// envFixture is an environment of one service, my-app's api in staging.
type envFixture struct {
	t    *testing.T
	repo Repo
}

func (f envFixture) path(name string) string {
	return f.repo.file("staging", "my-app", "api", name)
}

func (f envFixture) service(vars map[string]string) manifest.Service {
	return manifest.Service{Name: "api", Runtime: "go", Port: 8080, Env: map[string]map[string]string{"staging": vars}}
}

// apply writes the folder for vars, and returns what EnvChange had said.
func (f envFixture) apply(vars map[string]string) EnvChange {
	f.t.Helper()
	c, err := f.repo.EnvChange("staging", "my-app", f.service(vars))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.repo.WriteService("staging", "my-app", f.service(vars), "img", false, nil); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f envFixture) edit(old, new string) {
	f.t.Helper()
	data := read(f.t, f.path(ConfigFile))
	if !strings.Contains(data, old) {
		f.t.Fatalf("no %q in:\n%s", old, data)
	}
	if err := os.WriteFile(f.path(ConfigFile), []byte(strings.Replace(data, old, new, 1)), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f envFixture) git(args ...string) {
	f.t.Helper()
	args = append([]string{"-C", f.repo.Path, "-c", "user.name=t", "-c", "user.email=t@localhost", "-c", "commit.gpgsign=false"}, args...)
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (f envFixture) commit(message string) {
	f.t.Helper()
	f.git("add", "-A")
	f.git("commit", "-q", "-m", message)
}

// vars are config.env's variables, as "A=1 B=2".
func (f envFixture) vars() string {
	f.t.Helper()
	var out []string
	for _, line := range strings.Split(read(f.t, f.path(ConfigFile)), "\n") {
		if _, _, ok := envLine(line); ok {
			out = append(out, line)
		}
	}
	return strings.Join(out, " ")
}

// summary is a change as text, without its empty parts.
func summary(c EnvChange) string {
	var out []string
	if c.New {
		out = append(out, "new")
	}
	for _, p := range []struct {
		name  string
		names []string
	}{{"added", c.Added}, {"changed", c.Changed}, {"removed", c.Removed}, {"unsure", c.Unsure}, {"kept", c.Kept}, {"deleted", c.Deleted}, {"only", c.OnlyHere}, {"secret", c.Secret}, {"literal", c.Literal}, {"expanded", c.Expanded}} {
		if len(p.names) > 0 {
			out = append(out, fmt.Sprintf("%s:%s", p.name, strings.Join(p.names, ",")))
		}
	}
	return strings.Join(out, " ")
}

func (f envFixture) expect(c EnvChange, want, vars string) {
	f.t.Helper()
	if got := summary(c); got != want {
		f.t.Errorf("change = %q, want %q", got, want)
	}
	if got := f.vars(); got != vars {
		f.t.Errorf("config.env = %q, want %q", got, vars)
	}
}

type m = map[string]string

func TestEnvChange_FollowsUrbexYAML(t *testing.T) {
	f := envFixture{t, Repo{Path: t.TempDir()}}
	f.expect(f.apply(m{"A": "1", "B": "2"}), "new added:A,B", "A=1 B=2")
	f.expect(f.apply(m{"A": "1", "B": "2"}), "", "A=1 B=2")
	c := f.apply(m{"A": "9", "C": "3"})
	f.expect(c, "added:C changed:A removed:B", "A=9 C=3")
	if !c.Restarts() {
		t.Error("changed variables restart the service")
	}

	// The same again changes no file.
	before := read(t, f.path(ConfigFile)) + read(t, f.path(AppliedFile))
	c = f.apply(m{"A": "9", "C": "3"})
	f.expect(c, "", "A=9 C=3")
	if c.Restarts() || read(t, f.path(ConfigFile))+read(t, f.path(AppliedFile)) != before {
		t.Error("a second apply must change nothing")
	}
}

func TestEnvChange_KeepsHandEdits(t *testing.T) {
	f := envFixture{t, Repo{Path: t.TempDir()}}
	f.apply(m{"A": "1", "B": "2", "C": "3", "D": "4"})
	f.edit("A=1\n", "# why A is 10\nA=10\n")
	f.edit("B=2\n", "")
	f.edit("C=3\n", "C=3\nMINE=x\n")

	// Kept and named at every apply, and the record holds urbex.yaml's
	// value: the next apply still sees the difference.
	for range 2 {
		f.expect(f.apply(m{"A": "1", "B": "2", "C": "3", "D": "4"}), "kept:A deleted:B", "A=10 C=3 MINE=x D=4")
		if rec := read(t, f.path(AppliedFile)); !strings.Contains(rec, "\nA=1\n") || !strings.Contains(rec, "\nB=2\n") {
			t.Errorf("the record must hold urbex.yaml's values:\n%s", rec)
		}
	}
	f.expect(f.apply(m{"A": "5", "B": "6", "C": "7", "D": "4"}), "changed:C kept:A deleted:B", "A=10 C=7 MINE=x D=4")
	if !strings.Contains(read(t, f.path(ConfigFile)), "# why A is 10\nA=10\n") {
		t.Error("the comments must stay")
	}

	// Back to urbex.yaml's value: it follows again.
	f.edit("A=10\n", "A=5\n")
	f.expect(f.apply(m{"A": "5", "B": "6", "C": "7", "D": "4"}), "deleted:B", "A=5 C=7 MINE=x D=4")
	f.expect(f.apply(m{"A": "8", "B": "6", "C": "7", "D": "4"}), "changed:A deleted:B", "A=8 C=7 MINE=x D=4")

	// Edited by hand, then gone from urbex.yaml: kept, named once.
	f.edit("C=7\n", "C=70\n")
	f.expect(f.apply(m{"A": "8", "D": "4"}), "only:C", "A=8 C=70 MINE=x D=4")
	f.expect(f.apply(m{"A": "8", "D": "4"}), "", "A=8 C=70 MINE=x D=4")
}

// The first apply of an urbex with the record: config.env as urbex
// created it, in the history, stands for it.
func TestEnvChange_FirstRecordFromTheHistory(t *testing.T) {
	old := func(t *testing.T, subject string) envFixture {
		f := envFixture{t, Repo{Path: t.TempDir()}}
		f.git("init", "-q")
		f.apply(m{"A": "1", "B": "2", "C": "3", "GONE": "x"})
		os.Remove(f.path(AppliedFile))
		f.commit(subject)
		return f
	}
	yaml := m{"A": "9", "B": "2", "C": "3", "NEW": "n"}

	t.Run("never edited", func(t *testing.T) {
		f := old(t, "urbex apply my-app staging")
		f.expect(f.apply(yaml), "added:NEW changed:A removed:GONE", "A=9 B=2 C=3 NEW=n")
		f.expect(f.apply(yaml), "", "A=9 B=2 C=3 NEW=n")
	})
	t.Run("same as urbex.yaml", func(t *testing.T) {
		f := old(t, "urbex apply my-app staging")
		before := read(t, f.path(ConfigFile))
		c := f.apply(m{"A": "1", "B": "2", "C": "3", "GONE": "x"})
		f.expect(c, "", "A=1 B=2 C=3 GONE=x")
		if c.Restarts() || read(t, f.path(ConfigFile)) != before {
			t.Error("writing the record alone must leave config.env as it is")
		}
		if _, err := os.Stat(f.path(AppliedFile)); err != nil {
			t.Error(err)
		}
	})
	t.Run("edited, deleted and added by hand", func(t *testing.T) {
		f := old(t, "urbex apply my-app staging")
		f.edit("A=1\n", "A=10\n")
		f.edit("C=3\n", "MINE=x\n")
		f.commit("by hand")
		f.expect(f.apply(yaml), "added:NEW removed:GONE kept:A deleted:C", "A=10 B=2 MINE=x NEW=n")
		f.expect(f.apply(yaml), "kept:A deleted:C", "A=10 B=2 MINE=x NEW=n")
	})
	t.Run("applied again after a destroy", func(t *testing.T) {
		f := old(t, "urbex apply my-app staging")
		os.RemoveAll(filepath.Dir(f.path(ConfigFile)))
		f.commit("urbex destroy my-app staging")
		f.apply(m{"A": "5"})
		os.Remove(f.path(AppliedFile))
		f.commit("urbex apply my-app staging")
		f.expect(f.apply(m{"A": "9"}), "changed:A", "A=9")
	})
	for name, f := range map[string]envFixture{
		"no history":              {t, Repo{Path: t.TempDir()}},
		"history of another kind": old(t, "import the repo"),
	} {
		t.Run(name, func(t *testing.T) {
			f.t = t
			if name == "no history" {
				f.apply(m{"A": "1", "B": "2", "C": "3", "GONE": "x"})
				os.Remove(f.path(AppliedFile))
			}
			f.expect(f.apply(yaml), "added:NEW unsure:NEW kept:A only:GONE", "A=1 B=2 C=3 GONE=x NEW=n")
			f.expect(f.apply(yaml), "kept:A", "A=1 B=2 C=3 GONE=x NEW=n")
		})
	}
	t.Run("shallow clone", func(t *testing.T) {
		f := old(t, "urbex apply my-app staging")
		f.edit("A=1\n", "A=10\n")
		f.commit("urbex apply my-app staging") // what a shallow clone would see as the creation
		dir := filepath.Join(t.TempDir(), "clone")
		if out, err := exec.Command("git", "clone", "-q", "--depth=1", "file://"+f.repo.Path, dir).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		s := envFixture{t, Repo{Path: dir}}
		s.expect(s.apply(yaml), "added:NEW unsure:NEW kept:A only:GONE", "A=10 B=2 C=3 GONE=x NEW=n")
	})
}

func TestEnvChange_SecretsReferencesAndOddLines(t *testing.T) {
	f := envFixture{t, Repo{Path: t.TempDir()}}
	f.apply(m{"A": "1", "TOKEN": "t"})
	os.WriteFile(f.path(SecretsFile), []byte("TOKEN=ENC[..]\nsops_version=3\n"), 0o644)
	f.expect(f.apply(m{"A": "1", "TOKEN": "t"}), "secret:TOKEN", "A=1 TOKEN=t")
	os.Remove(f.path(SecretsFile))

	// To a reference, whose value is generated, and back.
	const ref = "postgres://${db.host}/x"
	if len(manifest.References(ref)) == 0 {
		t.Fatalf("%q is no reference", ref)
	}
	f.expect(f.apply(m{"A": ref, "TOKEN": "t"}), "changed:A", "TOKEN=t")
	f.expect(f.apply(m{"A": ref, "TOKEN": "t"}), "", "TOKEN=t")
	f.expect(f.apply(m{"A": "2", "TOKEN": "t"}), "changed:A", "TOKEN=t A=2")

	// A key written twice was edited by hand.
	f.edit("A=2\n", "A=3\nA=2\n")
	f.expect(f.apply(m{"A": "4", "TOKEN": "t"}), "kept:A", "TOKEN=t A=3 A=2")

	// Several lines are one variable, applied once.
	g := envFixture{t, Repo{Path: t.TempDir()}}
	g.apply(m{"A": "one\ntwo $x"})
	g.expect(g.apply(m{"A": "one\ntwo $x"}), "", `A="one\ntwo \$x"`)
	for _, v := range []string{"${db.host}", "a\n${db.host}", "a\r\n${db.host} \\ \" $x \\n", `"${db.host}"`} {
		if got := plainValue(recordValue(v)); got != v {
			t.Errorf("plainValue(recordValue(%q)) = %q", v, got)
		}
	}
}

// urbforge/urbex-cli#227: the platform's zone is TZ, under the service's
// own, and not for databases.
func TestDefaults_Timezone(t *testing.T) {
	for _, tc := range []struct {
		name string
		svc  manifest.Service
		want string
	}{
		{"built", manifest.Service{Runtime: "go"}, "Europe/Rome"},
		{"image", manifest.Service{Image: "ghcr.io/x/app", Version: "1"}, "Europe/Rome"},
		{"postgres provider", manifest.Service{Image: "ghcr.io/x/mydb", Version: "1", Provides: manifest.InterfacePostgres}, ""},
		{"mariadb", manifest.Service{Image: "docker.io/library/mariadb", Version: "11"}, ""},
		{"web", manifest.Service{Runtime: manifest.WebRuntime}, ""},
	} {
		if got := Defaults(tc.svc, "Europe/Rome")[TimezoneVar]; got != tc.want {
			t.Errorf("%s: TZ = %q, want %q", tc.name, got, tc.want)
		}
	}
	java := Defaults(manifest.Service{Runtime: "java"}, "Europe/Rome")
	if len(java) != 2 {
		t.Errorf("java keeps its memory too: %v", java)
	}
}

func TestEnvChange_Timezone(t *testing.T) {
	f := envFixture{t, Repo{Path: t.TempDir()}}
	f.apply(m{"A": "1"})
	check := func(vars map[string]string, from, to string, restarts bool) {
		t.Helper()
		c := f.apply(vars)
		if c.OldTimezone != from || c.Timezone != to || c.Restarts() != restarts {
			t.Errorf("zone %q -> %q, restarts %v; want %q -> %q, %v", c.OldTimezone, c.Timezone, c.Restarts(), from, to, restarts)
		}
		data, _ := os.ReadFile(f.path(DefaultsFile))
		listed := strings.Contains(read(t, f.path(ComposeFile)), "- "+DefaultsFile)
		if (len(data) > 0) != listed {
			t.Errorf("%s exists: %v, loaded: %v", DefaultsFile, len(data) > 0, listed)
		}
	}
	check(m{"A": "1"}, "", "", false)

	// A deploy doesn't bring it.
	f.repo.Timezone, f.repo.KeepVariables = "Europe/Rome", true
	f.repo.WriteService("staging", "my-app", f.service(m{"A": "1"}), "img", false, nil)
	if _, err := os.Stat(f.path(DefaultsFile)); err == nil {
		t.Error("deploy must not set the time zone")
	}
	f.repo.KeepVariables = false

	check(m{"A": "1"}, "", "Europe/Rome", true)
	check(m{"A": "1"}, "Europe/Rome", "Europe/Rome", false)

	// Nor takes it away, or changes it.
	f.repo.Timezone, f.repo.KeepVariables = "Asia/Tokyo", true
	f.repo.WriteService("staging", "my-app", f.service(m{"A": "1"}), "img", false, nil)
	if got := read(t, f.path(DefaultsFile)); !strings.Contains(got, "TZ=Europe/Rome\n") {
		t.Errorf("deploy changed the time zone:\n%s", got)
	}
	f.repo.KeepVariables = false

	check(m{"A": "1", "TZ": "Etc/UTC"}, "", "", true) // its own wins; it restarts for the new variable
	f.repo.Timezone = "Europe/Paris"
	check(m{"A": "1", "TZ": "Etc/UTC"}, "", "", false)
	f.repo.Timezone = ""
	check(m{"A": "1", "TZ": "Etc/UTC"}, "", "", false)
	f.repo.Timezone = "Europe/Rome"
	f.apply(m{"A": "1"})
	f.repo.Timezone = ""
	check(m{"A": "1"}, "Europe/Rome", "", true)
}

// Values that Compose would expand, cut or trim are quoted, and nothing
// else is (urbforge/urbex-cli#244). What Compose makes of each was read
// with `docker compose config` 5.6.1, the one in Periphery.
func TestEnvValue_QuotesWhatComposeChanges(t *testing.T) {
	for v, want := range map[string]string{
		"": "", "plain": "plain", "a#b": "a#b", "#b": "#b", `it's "x"`: `it's "x"`, `back\slash\n`: `back\slash\n`,
		"5$%": "5$%", "a$": "a$", "$1x": "$1x", "a\t#b": "a\t#b", "{\"k\": 1}": "{\"k\": 1}",
		"pa$sword": `"pa\$sword"`, "a${HOME}b": `"a\${HOME}b"`, "$$x": `"\$\$x"`, `a\$b`: `"a\\\$b"`, "$_x": `"\$_x"`,
		"a #b": `"a #b"`, " x": `" x"`, "x ": `"x "`, "x\t": "\"x\t\"",
		`"quoted"`: `"\"quoted\""`, "'single'": `"'single'"`, `"`: `"\""`,
		"one\ntwo": `"one\ntwo"`, `C:\dir $x`: `"C:\\dir \$x"`,
	} {
		if got := envValue(v); got != want {
			t.Errorf("envValue(%q) = %s, want %s", v, got, want)
		}
	}
}

// An environment applied by an older urbex: the values Compose changed are
// written again, quoted, and named apart from the edits of urbex.yaml.
func TestEnvChange_LiteralValues(t *testing.T) {
	yaml := m{"A": "pa$sword", "B": "a #b", "C": "1"}
	for name, record := range map[string]bool{"with the record": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			f := envFixture{t, Repo{Path: t.TempDir()}}
			f.apply(yaml)
			f.expect(f.apply(yaml), "", `A="pa\$sword" B="a #b" C=1`)
			for _, file := range []string{ConfigFile, AppliedFile} {
				old := strings.NewReplacer(`"pa\$sword"`, "pa$sword", `"a #b"`, "a #b").Replace(read(t, f.path(file)))
				os.WriteFile(f.path(file), []byte(old), 0o644)
			}
			if !record {
				os.Remove(f.path(AppliedFile))
			}
			c := f.apply(m{"A": "pa$sword", "B": "b #c", "C": "1"})
			if record {
				f.expect(c, "changed:A,B literal:A", `A="pa\$sword" B="b #c" C=1`)
			} else {
				f.expect(c, "changed:A kept:B literal:A expanded:B", `A="pa\$sword" B=a #b C=1`)
			}
			if !c.Restarts() {
				t.Error("the service restarts with the whole value")
			}
		})
	}
}

func TestEnvChange_ExpandedByHand(t *testing.T) {
	f := envFixture{t, Repo{Path: t.TempDir()}}
	f.apply(m{"A": "1"})
	f.edit("A=1\n", strings.Join([]string{"A=1", "CUT=a #b", "VAR=x$y", `DOUBLE="x$y"`, `TWICE="a$$b"`,
		"S1='x$y #z'", `S2="x\$y #z"`, `S3="x"  # $comment`, "S4=5$ a#b", "S5= x ", ""}, "\n"))
	f.expect(f.apply(m{"A": "1"}), "expanded:CUT,DOUBLE,TWICE,VAR", f.vars())
}

// A deploy leaves the secrets read as the last apply left them.
func TestWriteService_SecretsAsTheyAre(t *testing.T) {
	repo := Repo{Path: t.TempDir()}
	svc := manifest.Service{Name: "api", Port: 80}
	links := &Links{Env: map[string]string{"URL": "http://db/?a=$b"}}
	write := func(keep bool) (compose, generated string) {
		t.Helper()
		r := repo
		r.KeepVariables = keep
		if err := r.WriteService("prod", "shop", svc, "img", false, links); err != nil {
			t.Fatal(err)
		}
		return read(t, repo.file("prod", "shop", "api", ComposeFile)), read(t, repo.file("prod", "shop", "api", GeneratedFile))
	}
	fresh, _ := write(false)
	want := `    env_file:
      - config.env
      - path: ${URBEX_SECRETS_FILE:-secrets.env}
        required: false
        format: raw
      - path: ${URBEX_SECRETS_LINES_FILE:-secrets.lines.env}
        required: false
      - urbex.env
      - path: ${URBEX_GENERATED_SECRETS_FILE:-urbex.secrets.env}
        required: false
        format: raw
      - path: ${URBEX_GENERATED_SECRETS_LINES_FILE:-urbex.secrets.lines.env}
        required: false
`
	if !strings.Contains(fresh, want) {
		t.Errorf("compose.yaml lacks\n%s\ngot\n%s", want, fresh)
	}
	if deployed, generated := write(true); deployed != fresh || !strings.Contains(generated, `URL="http://db/?a=\$b"`) {
		t.Errorf("a deploy changed the format:\n%s\n%s", deployed, generated)
	}

	os.WriteFile(repo.file("prod", "shop", "api", ComposeFile), []byte("services: {}\n"), 0o644) // an older urbex's
	if deployed, generated := write(true); strings.Contains(deployed, "raw") || strings.Contains(deployed, "LINES") || !strings.Contains(generated, "URL=http://db/?a=$b\n") {
		t.Errorf("a deploy must leave the values as they were:\n%s\n%s", deployed, generated)
	}
	if applied, _ := write(false); applied != fresh {
		t.Errorf("an apply brings the format:\n%s", applied)
	}
}
