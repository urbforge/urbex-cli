package provision

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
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
