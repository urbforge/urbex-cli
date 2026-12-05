package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/credentials"
)

// restoreWorkspace is a new node's workspace: the new main tokens and the
// two kept secrets, and a copy folder made by the lost platform.
func restoreWorkspace(t *testing.T, config string) (configPath, copyDir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"URBEX_PROXMOX_TOKEN", "URBEX_AGE_KEY", "URBEX_FORGE_ADMIN_PASSWORD", "URBEX_KOMODO_API_KEY"} {
		t.Setenv(k, "")
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	ws := &credentials.Credentials{}
	if err := ws.Update(func(c *credentials.Credentials) {
		c.ProxmoxToken, c.AgeKey, c.BackupPassword = "pve-new", id.String(), "pw"
	}); err != nil {
		t.Fatal(err)
	}
	lost := &credentials.Credentials{ProxmoxToken: "pve-old", AgeKey: id.String(), BackupPassword: "pw",
		ForgeAdminPassword: "forge-old", KomodoAPIKey: "key-old"}
	data, err := bootstrap.EncryptCredentialsCopy(lost)
	if err != nil {
		t.Fatal(err)
	}
	copyDir = t.TempDir()
	os.WriteFile(filepath.Join(copyDir, bootstrap.CredentialsCopyName), data, 0o600)
	if config != "" {
		os.WriteFile(filepath.Join(copyDir, bootstrap.ConfigCopyName), []byte(config), 0o600)
	}
	return filepath.Join(t.TempDir(), "urbex.platform.yaml"), copyDir
}

func TestPrepareRestore_CredentialsAndConfigFromTheCopy(t *testing.T) {
	configPath, copyDir := restoreWorkspace(t, "domain: example.com\n")
	var out bytes.Buffer
	if err := prepareRestore(&out, configPath, copyDir); err != nil {
		t.Fatal(err)
	}
	c, err := credentials.Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ForgeAdminPassword != "forge-old" || c.KomodoAPIKey != "key-old" || c.ProxmoxToken != "pve-new" {
		t.Errorf("the lost platform's generated credentials, the new token: %+v", c)
	}
	if data, _ := os.ReadFile(configPath); string(data) != "domain: example.com\n" {
		t.Errorf("urbex.platform.yaml should come from the copy: %q", data)
	}
}

func TestPrepareRestore_KeepsTheOperatorsConfig(t *testing.T) {
	configPath, copyDir := restoreWorkspace(t, "domain: example.com\n")
	os.WriteFile(configPath, []byte("domain: example.org\n"), 0o644)
	var out bytes.Buffer
	if err := prepareRestore(&out, configPath, copyDir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(configPath); string(data) != "domain: example.org\n" {
		t.Errorf("the operator's urbex.platform.yaml should stay: %q", data)
	}
	if !strings.Contains(out.String(), "differs from the copy") {
		t.Errorf("it should say the copy differs:\n%s", out.String())
	}
}

func TestPrepareRestore_Refuses(t *testing.T) {
	// No copy of the config, none written: nothing to start from.
	configPath, copyDir := restoreWorkspace(t, "")
	if err := prepareRestore(&bytes.Buffer{}, configPath, copyDir); err == nil || !strings.Contains(err.Error(), "write one for the new node") {
		t.Errorf("without urbex.platform.yaml: %v", err)
	}
	// Without --config, the credentials must be the lost platform's.
	configPath, _ = restoreWorkspace(t, "")
	os.WriteFile(configPath, []byte("domain: example.com\n"), 0o644)
	if err := prepareRestore(&bytes.Buffer{}, configPath, ""); err == nil || !strings.Contains(err.Error(), "--config") {
		t.Errorf("without --config nor the lost credentials: %v", err)
	}
	// Another platform's age key can't read the copy.
	configPath, copyDir = restoreWorkspace(t, "domain: example.com\n")
	other, _ := age.GenerateX25519Identity()
	c, _ := credentials.Load()
	c.Update(func(c *credentials.Credentials) { c.AgeKey = other.String() })
	if err := prepareRestore(&bytes.Buffer{}, configPath, copyDir); err == nil || !strings.Contains(err.Error(), "is it this platform's") {
		t.Errorf("with another age key: %v", err)
	}
}

func TestPrepareRestore_TheWorkspacesSSHKey(t *testing.T) {
	configPath, copyDir := restoreWorkspace(t, "proxmox:\n  node: pve\n  sshPublicKey: \"ssh-ed25519 OLD lost\"\n")
	home, _ := os.UserHomeDir()
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(home, ".ssh", "urbex.pub"), []byte("ssh-ed25519 NEW urbex\n"), 0o644)
	var out bytes.Buffer
	if err := prepareRestore(&out, configPath, copyDir); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(configPath)
	if string(data) != "proxmox:\n  node: pve\n  sshPublicKey: \"ssh-ed25519 NEW urbex\"\n" {
		t.Errorf("the workspace's key should replace the lost one:\n%s", data)
	}
}

// bootstrap --config alone, over machines restored whole: the credentials
// from the copy, the working copy's config kept, with the workspace's
// SSH key.
func TestPrepareFromCopy_CredentialsAndTheWorkspacesSSHKey(t *testing.T) {
	configPath, copyDir := restoreWorkspace(t, "domain: example.com\nproxmox:\n  sshPublicKey: \"ssh-ed25519 OLD\"\n")
	repo := filepath.Dir(configPath)
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.WriteFile(configPath, []byte("domain: example.com\nproxmox:\n  sshPublicKey: \"ssh-ed25519 OLD\"\n"), 0o644)
	home, _ := os.UserHomeDir()
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(home, ".ssh", "urbex.pub"), []byte("ssh-ed25519 NEW urbex\n"), 0o644)
	var out bytes.Buffer
	if err := prepareFromCopy(context.Background(), &out, repo, configPath, copyDir); err != nil {
		t.Fatal(err)
	}
	c, err := credentials.Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ForgeAdminPassword != "forge-old" || c.ProxmoxToken != "pve-new" {
		t.Errorf("the platform's generated credentials, the new token: %+v", c)
	}
	data, _ := os.ReadFile(configPath)
	if !strings.Contains(string(data), "ssh-ed25519 NEW urbex") || !strings.Contains(out.String(), "pct exec <vmid>") {
		t.Errorf("the workspace's key, and how the machines get it:\n%s\n%s", data, out.String())
	}
}
