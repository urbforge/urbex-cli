package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	bootstrapNotice = "Note: 'urbex bootstrap' is deprecated: 'urbex apply' will replace it in urbex 1.1.\nUntil then, keep using 'urbex bootstrap'.\n"
	teardownNotice  = "Note: 'urbex teardown' is deprecated: 'urbex destroy --platform' will replace it in urbex 1.1.\nUntil then, keep using 'urbex teardown'.\n"
)

func runUrbex(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), errOut.String(), err
}

func TestDeprecated_BootstrapSaysSoOnStderrAndRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	stdout, stderr, err := runUrbex(t, "bootstrap", "--gitops-repo", repo)
	if err != nil {
		t.Fatalf("the notice must not change the result: %v", err)
	}
	if stderr != bootstrapNotice {
		t.Errorf("stderr: %q", stderr)
	}
	if strings.Contains(stdout, "deprecated") || !strings.Contains(stdout, "Created ") {
		t.Errorf("stdout should be as before: %q", stdout)
	}
	if _, err := os.Stat(filepath.Join(repo, "urbex.platform.yaml")); err != nil {
		t.Errorf("bootstrap should have run: %v", err)
	}
}

func TestDeprecated_TeardownSaysSoOnStderrAndKeepsItsError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stdout, stderr, err := runUrbex(t, "teardown", "--gitops-repo", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "loading platform config") {
		t.Errorf("teardown's own error should come back: %v", err)
	}
	if stderr != teardownNotice || stdout != "" {
		t.Errorf("stdout %q, stderr %q", stdout, stderr)
	}
}

// With --events json, standard output is for the events only. The two
// runs stop before their first event.
func TestDeprecated_NotInTheEvents(t *testing.T) {
	for command, notice := range map[string]string{"bootstrap": bootstrapNotice, "teardown": teardownNotice} {
		t.Run(command, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			stdout, stderr, _ := runUrbex(t, command, "--gitops-repo", t.TempDir(), "--events", "json")
			for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
				if line != "" && !json.Valid([]byte(line)) {
					t.Errorf("not an event on stdout: %q", line)
				}
			}
			if stderr != notice {
				t.Errorf("stderr: %q", stderr)
			}
		})
	}
}

func TestDeprecated_Help(t *testing.T) {
	for command, notice := range map[string]string{"bootstrap": bootstrapNotice, "teardown": teardownNotice} {
		stdout, _, err := runUrbex(t, command, "--help")
		if err != nil || !strings.HasPrefix(stdout, strings.TrimPrefix(notice, "Note: ")) {
			t.Errorf("%s --help should start with the notice (%v):\n%s", command, err, stdout)
		}
	}
	// Until 1.1 they are still the commands to use: listed as before.
	stdout, _, err := runUrbex(t, "--help")
	if err != nil || !strings.Contains(stdout, "\n  bootstrap ") || !strings.Contains(stdout, "\n  teardown ") {
		t.Errorf("urbex --help should list both (%v):\n%s", err, stdout)
	}
}
