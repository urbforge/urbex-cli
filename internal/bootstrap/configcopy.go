package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"filippo.io/age"
	"filippo.io/age/armor"

	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/platform"
)

// The copy next to the backups (urbforge/urbex-cli#123, Teg's choice of
// 2026-12-05): with the file layer on, every bootstrap keeps
// urbex.platform.yaml and credentials.yaml - encrypted for the platform's
// age key, without the main Proxmox and Cloudflare tokens - in the
// target, next to the restic repository. After a full loss, with the
// two secrets, they are what urbex bootstrap --restore --config starts
// from: restic's own copy of the credentials can't be read before there
// is a platform to run restic on.

// The copy's files, in the root of the restic repository's folder or
// prefix, which restic leaves alone.
const (
	ConfigCopyName      = "urbex.platform.yaml"
	CredentialsCopyName = "urbex.credentials.age"
	// ConfigCopyPlaybook writes them into the target.
	ConfigCopyPlaybook = "config-copy.yml"
)

// RcloneImage copies the files into a bucket, pinned.
const RcloneImage = "docker.io/rclone/rclone:1.76.0@sha256:7cbeec24a44f206067597c0368be4de90ae19a64d5113c7d1938bd737a81e466"

// EncryptCredentialsCopy is c's BackupCopy encrypted, armored, for the
// age key in c.
func EncryptCredentialsCopy(c *credentials.Credentials) ([]byte, error) {
	identity, err := age.ParseX25519Identity(strings.TrimSpace(c.AgeKey))
	if err != nil {
		return nil, fmt.Errorf("the age key: %w", err)
	}
	plain, err := c.BackupCopy()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	a := armor.NewWriter(&buf)
	w, err := age.Encrypt(a, identity.Recipient())
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plain); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if err := a.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecryptCredentialsCopy reads an EncryptCredentialsCopy with ageKey.
func DecryptCredentialsCopy(data []byte, ageKey string) (*credentials.Credentials, error) {
	identity, err := age.ParseX25519Identity(strings.TrimSpace(ageKey))
	if err != nil {
		return nil, fmt.Errorf("URBEX_AGE_KEY is not a valid age secret key: %w", err)
	}
	r, err := age.Decrypt(armor.NewReader(bytes.NewReader(data)), identity)
	if err != nil {
		return nil, fmt.Errorf("decrypting %s with the age key (is it this platform's?): %w", CredentialsCopyName, err)
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return credentials.ParseCopy(plain)
}

// RcloneRemote is where the copy goes in a bucket target, as an rclone
// on-the-fly remote: the restic repository's bucket and prefix, the key
// from the environment (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY).
func RcloneRemote(target string) (string, error) {
	rest, ok := strings.CutPrefix(target, platform.FilesS3Prefix)
	if !ok {
		return "", fmt.Errorf("%s isn't a bucket", target)
	}
	scheme := "https://"
	for _, s := range []string{"https://", "http://"} {
		if r, ok := strings.CutPrefix(rest, s); ok {
			scheme, rest = s, r
			break
		}
	}
	host, bucketPath, _ := strings.Cut(rest, "/")
	bucketPath = strings.Trim(bucketPath, "/")
	if host == "" || bucketPath == "" {
		return "", fmt.Errorf("backups.files.target %s: expected s3:https://<endpoint>/<bucket>[/<prefix>]", target)
	}
	return fmt.Sprintf(":s3,provider=Other,env_auth=true,endpoint='%s%s':%s", scheme, host, bucketPath), nil
}

// configCopyVars are the playbook's variables for cfg's target: the
// share's folder as bound into the LXC, or the bucket's rclone remote.
func configCopyVars(cfg *platform.Config, dir string) (map[string]any, error) {
	vars := map[string]any{"config_copy_dir": dir, "rclone_image": RcloneImage}
	f := cfg.Backups.Files
	if f.S3() {
		remote, err := RcloneRemote(f.Target)
		if err != nil {
			return nil, err
		}
		vars["config_copy_s3"] = remote
		return vars, nil
	}
	_, folder := f.Share()
	vars["config_copy_share"] = path.Join(BackupShareMount, folder)
	return vars, nil
}

// writeConfigCopy keeps urbex.platform.yaml and the credentials' copy
// next to the backups, when the file layer runs.
func (o *Orchestrator) writeConfigCopy(ctx context.Context, gitopsRepoPath, ansibleDir string) error {
	if !o.filesReady {
		return nil
	}
	config, err := os.ReadFile(filepath.Join(gitopsRepoPath, "urbex.platform.yaml"))
	if err != nil {
		return err
	}
	creds, err := EncryptCredentialsCopy(o.Credentials)
	if err != nil {
		return fmt.Errorf("encrypting the credentials' copy: %w", err)
	}
	dir, err := os.MkdirTemp("", "urbex-config-copy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, ConfigCopyName), config, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, CredentialsCopyName), creds, 0o600); err != nil {
		return err
	}
	vars, err := configCopyVars(o.Config, dir)
	if err != nil {
		return err
	}
	extra, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	env := o.Credentials.Env("URBEX_BACKUP_S3_ACCESS_KEY_ID", "URBEX_BACKUP_S3_SECRET_ACCESS_KEY")
	if err := o.Runner.Run(ctx, Command{Dir: ansibleDir, Name: "ansible-playbook", Env: env,
		Args: []string{"-i", "inventory.yml", ConfigCopyPlaybook, "-e", string(extra)}}); err != nil {
		return fmt.Errorf("keeping urbex.platform.yaml and the credentials next to the backups: %w", err)
	}
	fmt.Fprintf(o.Out, "Kept %s and %s (encrypted for the age key) next to the backups, in %s: with the age key and the backup password they start 'urbex bootstrap --restore'.\n",
		ConfigCopyName, CredentialsCopyName, o.Config.Backups.Files.Target)
	return nil
}
