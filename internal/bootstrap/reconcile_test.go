package bootstrap

import (
	"regexp"
	"strings"
	"testing"

	platformassets "github.com/urbforge/urbex-cli/platform"
)

func TestReconcileScript_IsTheLogicWithoutExportsThenTheDriver(t *testing.T) {
	script, err := ReconcileScript()
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`(?m)^export `).MatchString(script) {
		t.Error("an Action is not a module: no export may be left")
	}
	logic, driver := strings.Index(script, "function decide("), strings.Index(script, "await main();")
	if logic < 0 || driver < 0 || logic > driver {
		t.Errorf("expected the logic, then the driver; decide at %d, main at %d", logic, driver)
	}
	if !strings.Contains(script, `"`+ReconcileStateVariable+`"`) {
		t.Errorf("the driver should keep its state in %s", ReconcileStateVariable)
	}
}

// Every build runs in the slice whose memory the komodo role limits
// (urbforge/urbex-cli#226): the Action, the unit and the script that
// sizes it agree on its name.
func TestReleaseScript_BuildsRunInTheLimitedSlice(t *testing.T) {
	script, err := ReleaseScript()
	if err != nil {
		t.Fatal(err)
	}
	const slice = "urbexbuild.slice"
	if !strings.Contains(script, `const BUILD_CGROUP = "`+slice+`"`) || !strings.Contains(script, "extra_args: buildArguments(") {
		t.Errorf("the release Action doesn't build in %s", slice)
	}
	if regexp.MustCompile(`(?m)^export `).MatchString(script) {
		t.Error("an Action is not a module: no export may be left")
	}
	role := "ansible/roles/komodo/"
	for _, f := range []string{"files/urbex-build-limit", "files/urbex-build-limit.service", "tasks/main.yml"} {
		b, err := platformassets.Ansible.ReadFile(role + f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), slice) {
			t.Errorf("%s doesn't name %s", f, slice)
		}
	}
}

func TestGraphVariable(t *testing.T) {
	if got := GraphVariable("my-shop", "prod"); got != "URBEX_GRAPH_MY_SHOP_PROD" {
		t.Errorf("GraphVariable = %q", got)
	}
}

// Komodo interpolates [[NAME]] into an Action's code before it runs, and
// fails the run on a "[[" it can't match: every "[[" in the scripts closes
// on its own line, as their variables and literals ([[a, b]]) do.
func TestActionScripts_InterpolateCleanly(t *testing.T) {
	for name, build := range map[string]func() (string, error){"reconcile": ReconcileScript, "backup": BackupScript, "deploy": DeployScript, "release": ReleaseScript} {
		script, err := build()
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(script, "\n") {
			open := strings.Index(line, "[[")
			if open >= 0 && !strings.Contains(line[open:], "]]") {
				t.Errorf("%s script, line %d: an unbalanced \"[[\" for Komodo's interpolation: %s", name, i+1, line)
			}
		}
	}
}
