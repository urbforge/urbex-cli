package secrets

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Values as hard as they get (urbforge/urbex-cli#244).
var hard = map[string]string{
	"DOLLAR": "pa$sword ${HOME} $$ #1", "QUOTES": `"a" 'b'`, "SLASH": `C:\new\\x\$y`, "SPACES": " a\t",
	"LINES": "-----BEGIN KEY-----\nab$c \"d\" \\n \\\\ #\n-----END KEY-----", "CR": "a\r\nb", "PREFIX": QuotedPrefix + `"x"`,
}

func TestDotenv_RoundTrip(t *testing.T) {
	data := formatDotenv(hard)
	if n := strings.Count(string(data), "\n"); n != len(hard) {
		t.Errorf("%d lines for %d secrets:\n%s", n, len(hard), data)
	}
	if !strings.Contains(string(data), "DOLLAR=pa$sword ${HOME} $$ #1\n") {
		t.Errorf("a value on one line is stored as it is:\n%s", data)
	}
	if got := parseDotenv(data); !reflect.DeepEqual(got, hard) {
		t.Errorf("got %q", got)
	}
}

func TestStore_HardValuesThroughSops(t *testing.T) {
	if _, err := exec.LookPath("sops"); err != nil {
		t.Skip("sops not installed")
	}
	secret, _ := testKey(t)
	store, err := NewStore(secret)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), FileName)
	if err := store.Write(context.Background(), path, hard); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Read(context.Background(), path); err != nil || !reflect.DeepEqual(got, hard) {
		t.Errorf("got %q, %v", got, err)
	}
}

// The compose wrapper gives Compose the secrets with several lines in a
// file of their own, without the prefix, and the others untouched.
func TestComposeWrapper_SplitsTheSecretsWithSeveralLines(t *testing.T) {
	script, err := os.ReadFile("../../platform/ansible/roles/sops-tools/files/urbex-compose")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// A sops that prints the file, without its metadata.
	sops := filepath.Join(dir, "sops")
	os.WriteFile(sops, []byte("#!/bin/sh\nfor f; do :; done\ngrep -v '^sops_' \"$f\"\n"), 0o755)
	wrapper := filepath.Join(dir, "urbex-compose")
	os.WriteFile(wrapper, []byte(strings.ReplaceAll(string(script), "/opt/urbex/bin/sops", sops)), 0o755)
	show := `for v in URBEX_SECRETS_FILE URBEX_SECRETS_LINES_FILE URBEX_GENERATED_SECRETS_FILE URBEX_GENERATED_SECRETS_LINES_FILE; do
eval "f=\${$v:-}"; echo "[$v]"; [ -z "$f" ] || cat "$f"; done`
	for name, c := range map[string]struct{ secrets, generated, want string }{
		"both": {
			"# A=urbex-quoted:no\nA=pa$x #1\nPEM=urbex-quoted:\"a\\n\\$b\"\nB=x=urbex-quoted:\"y\"\nsops_version=3\n", "URL=u$v\nsops_version=3\n",
			"[URBEX_SECRETS_FILE]\n# A=urbex-quoted:no\nA=pa$x #1\nB=x=urbex-quoted:\"y\"\n[URBEX_SECRETS_LINES_FILE]\nPEM=\"a\\n\\$b\"\n[URBEX_GENERATED_SECRETS_FILE]\nURL=u$v\n[URBEX_GENERATED_SECRETS_LINES_FILE]\n",
		},
		"none": {Placeholder, GeneratedPlaceholder, "[URBEX_SECRETS_FILE]\n[URBEX_SECRETS_LINES_FILE]\n[URBEX_GENERATED_SECRETS_FILE]\n[URBEX_GENERATED_SECRETS_LINES_FILE]\n"},
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			os.WriteFile(filepath.Join(work, FileName), []byte(c.secrets), 0o644)
			os.WriteFile(filepath.Join(work, GeneratedFileName), []byte(c.generated), 0o644)
			cmd := exec.Command(wrapper, "sh", "-c", show)
			cmd.Dir = work
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != c.want {
				t.Errorf("%v, got\n%s\nwant\n%s", err, out, c.want)
			}
		})
	}
}
