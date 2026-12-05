package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/platform"
)

func newAgeKey(t *testing.T) string {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
}

func TestCredentialsCopy_RoundTripWithoutTheMainTokens(t *testing.T) {
	key := newAgeKey(t)
	c := &credentials.Credentials{ProxmoxToken: "pve", CloudflareToken: "cf", AgeKey: key,
		BackupPassword: "pw", ForgeAdminPassword: "forge-pw", KomodoAPIKey: "k"}
	data, err := EncryptCredentialsCopy(c)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("forge-pw")) || !bytes.HasPrefix(data, []byte("-----BEGIN AGE ENCRYPTED FILE-----")) {
		t.Fatalf("the copy should be armored and encrypted:\n%s", data)
	}
	back, err := DecryptCredentialsCopy(data, key)
	if err != nil {
		t.Fatal(err)
	}
	if back.ForgeAdminPassword != "forge-pw" || back.KomodoAPIKey != "k" || back.BackupPassword != "pw" {
		t.Errorf("credentials lost in the copy: %+v", back)
	}
	if back.ProxmoxToken != "" || back.CloudflareToken != "" {
		t.Errorf("the main tokens never go into the copy: %+v", back)
	}
	if _, err := DecryptCredentialsCopy(data, newAgeKey(t)); err == nil || !strings.Contains(err.Error(), "is it this platform's") {
		t.Errorf("another key should not decrypt it: %v", err)
	}
}

func TestRcloneRemote(t *testing.T) {
	for target, want := range map[string]string{
		"s3:https://s3.eu-central-003.backblazeb2.com/my-bucket/urbex": ":s3,provider=Other,env_auth=true,endpoint='https://s3.eu-central-003.backblazeb2.com':my-bucket/urbex",
		"s3:http://minio.lan:9000/bucket/":                             ":s3,provider=Other,env_auth=true,endpoint='http://minio.lan:9000':bucket",
		"s3:s3.amazonaws.com/bucket/a/b":                               ":s3,provider=Other,env_auth=true,endpoint='https://s3.amazonaws.com':bucket/a/b",
	} {
		got, err := RcloneRemote(target)
		if err != nil || got != want {
			t.Errorf("RcloneRemote(%q) = %q, %v; want %q", target, got, err, want)
		}
	}
	for _, bad := range []string{"share:nas/urbex", "s3:https://host", "s3:"} {
		if _, err := RcloneRemote(bad); err == nil {
			t.Errorf("RcloneRemote(%q) should fail", bad)
		}
	}
}

func TestWriteConfigCopy(t *testing.T) {
	for _, tc := range []struct {
		target string
		check  func(t *testing.T, vars map[string]any)
	}{
		{"share:nas/urbex", func(t *testing.T, vars map[string]any) {
			if vars["config_copy_share"] != "/mnt/urbex-backup/urbex" || vars["config_copy_s3"] != nil {
				t.Errorf("share target: %v", vars)
			}
		}},
		{"s3:https://s3.example.com/bucket/urbex", func(t *testing.T, vars map[string]any) {
			if vars["config_copy_s3"] != ":s3,provider=Other,env_auth=true,endpoint='https://s3.example.com':bucket/urbex" || vars["config_copy_share"] != nil {
				t.Errorf("bucket target: %v", vars)
			}
		}},
	} {
		t.Run(tc.target, func(t *testing.T) {
			repo := t.TempDir()
			os.WriteFile(filepath.Join(repo, "urbex.platform.yaml"), []byte("domain: example.com\n"), 0o644)
			key := newAgeKey(t)
			var seen map[string]any
			var files map[string][]byte
			run := funcRunner(func(c Command) error {
				if c.Args[1] == "inventory.yml" && c.Args[2] == ConfigCopyPlaybook {
					json.Unmarshal([]byte(c.Args[4]), &seen)
					files = map[string][]byte{}
					for _, f := range []string{ConfigCopyName, CredentialsCopyName} {
						files[f], _ = os.ReadFile(filepath.Join(seen["config_copy_dir"].(string), f))
					}
				}
				return nil
			})
			var out bytes.Buffer
			o := &Orchestrator{Config: &platform.Config{Backups: platform.BackupsConfig{Files: platform.FilesBackups{Target: tc.target}}},
				Credentials: &credentials.Credentials{AgeKey: key, ForgeAdminPassword: "forge-pw"},
				Runner:      run, Out: &out, filesReady: true}
			if err := o.writeConfigCopy(context.Background(), repo, "ansible"); err != nil {
				t.Fatal(err)
			}
			tc.check(t, seen)
			if string(files[ConfigCopyName]) != "domain: example.com\n" {
				t.Errorf("urbex.platform.yaml copy: %q", files[ConfigCopyName])
			}
			if c, err := DecryptCredentialsCopy(files[CredentialsCopyName], key); err != nil || c.ForgeAdminPassword != "forge-pw" {
				t.Errorf("credentials copy: %+v, %v", c, err)
			}
			if _, err := os.Stat(seen["config_copy_dir"].(string)); !os.IsNotExist(err) {
				t.Error("the staging folder should be gone")
			}
		})
	}
	// Without the file layer running, nothing.
	o := &Orchestrator{Runner: funcRunner(func(Command) error { t.Error("should run nothing"); return nil })}
	if err := o.writeConfigCopy(context.Background(), t.TempDir(), "ansible"); err != nil {
		t.Fatal(err)
	}
}

// funcRunner runs each command with itself.
type funcRunner func(Command) error

func (f funcRunner) Run(_ context.Context, c Command) error { return f(c) }
