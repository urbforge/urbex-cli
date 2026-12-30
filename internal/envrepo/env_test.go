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
	}{{"added", c.Added}, {"changed", c.Changed}, {"removed", c.Removed}, {"unsure", c.Unsure}, {"kept", c.Kept}, {"deleted", c.Deleted}, {"only", c.OnlyHere}, {"secret", c.Secret}} {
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
	for _, v := range []string{"", "x", `"quoted"`, `"a\nb"`, "a\nb", "a\r\nb \\ \" $x \\n", `"`} {
		if got := plainValue(envValue(v)); got != v && envValue(got) != envValue(v) {
			t.Errorf("plainValue(envValue(%q)) = %q", v, got)
		}
	}
}
