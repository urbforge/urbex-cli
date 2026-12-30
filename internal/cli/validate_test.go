package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// urbforge/urbex-cli#231: with no credentials, platform or GitOps repo,
// validate lists every error at once and exits with one.
func TestValidate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("URBEX_GITOPS_REPO", "")
	const head = "apiVersion: urbex/v1\nproject: my-app\n"
	const api = "  - {name: api, runtime: go, port: 8080, healthcheck: /healthz}\n"
	for _, tc := range []struct {
		name, yaml string
		want       []string // in the output or the error
		fails      bool
	}{
		{"valid", head + "services:\n" + api, []string{"is valid."}, false},
		{"valid, with a share", head + "services:\n  - {name: api, runtime: go, port: 8080, volumes: [{share: media, path: /media}]}\n", []string{"is valid.", "by 'urbex plan'", "shares it mounts (media)"}, false},
		{"what only plan found, all of it", "apiVersion: urbex/v1\nproject: git\nservices:\n  - {name: api, runtime: go, port: 8080, uses: [worker, gone]}\n  - {name: worker, runtime: go, port: 8081}\n",
			[]string{"(3 error(s))", `project name "git" is taken`, "uses worker, which has neither an interface nor a healthcheck", "uses gone, which urbex.yaml does not declare"}, true},
		{"the schema's and the others together", head + "services:\n  - {name: api, runtime: dotnet, port: 8080, uses: [gone]}\n",
			[]string{"/services/0/runtime", "uses gone"}, true},
		{"a type the decoder refuses", head + "services:\n  - {name: api, runtime: go, port: many}\n", []string{"/services/0/port"}, true},
		{"the same name three times", head + "services:\n" + api + api + api, []string{"(1 error(s))", "services api: the name is used more than once"}, true},
		{"a service named as the web frontend", head + "frontend: {type: web, provider: cloudflare-pages, buildCommand: b, outputDir: d}\nservices:\n  - {name: web, runtime: go, port: 8080}\n", []string{"services web: the web frontend is deployed under this name"}, true},
		{"a service named web with a mobile frontend", head + "frontend: {type: mobile, provider: firebase, buildCommand: b, outputDir: d}\nservices:\n  - {name: web, runtime: go, port: 8080}\n", []string{"is valid."}, false},
		{"no services", head + "frontend: {type: web, provider: cloudflare-pages, buildCommand: b, outputDir: d}\n", []string{"declares no services"}, true},
		{"not YAML", "a: [", []string{"invalid YAML"}, true},
		{"empty", "", []string{"failed validation"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "urbex.yaml")
			os.WriteFile(file, []byte(tc.yaml), 0o644)
			for _, command := range []string{"validate", "init"} {
				var out bytes.Buffer
				root := newRootCmd()
				root.SetOut(&out)
				root.SetArgs([]string{command, "--file", file})
				err := root.Execute()
				if (err != nil) != tc.fails {
					t.Errorf("%s: err = %v, want failure %v\n%s", command, err, tc.fails, out.String())
				}
				for _, want := range tc.want {
					if !strings.Contains(out.String(), want) {
						t.Errorf("%s: no %q in:\n%s", command, want, out.String())
					}
				}
			}
		})
	}
	root := newRootCmd()
	missing := filepath.Join(t.TempDir(), "urbex.yaml")
	root.SetArgs([]string{"validate", "--file", missing})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("a missing file: %v", err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("validate must not create the file, as init does")
	}
}
