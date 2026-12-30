package bootstrap

import (
	"fmt"
	"path"
	"path/filepath"

	"github.com/urbforge/urbex-cli/internal/materialize"
	"github.com/urbforge/urbex-cli/internal/platform"
)

// What urbex restore platform needs of the platform (ADR-0036 point 7,
// urbforge/urbex-cli#122): the Ansible assets and inventory, and how
// restic reaches the file layer's repository.

// ResticImage is restic's image, pinned: the backup Stacks'
// (platform/stacks/backup-*) and the restore's.
const ResticImage = "docker.io/restic/restic:0.19.1@sha256:136600b6ff6843d61d355f7f71f460a166429f35de6fd11b568fece3c9a4d510"

// RestorePlaybook restores the platform's data from the file layer.
const RestorePlaybook = "restore-platform.yml"

// BackupRepository is RESTIC_REPOSITORY for cfg's file layer: the bucket
// as configured, or the share's folder under /repo, where the backup
// Stacks and the restore mount the share.
func BackupRepository(cfg *platform.Config) string {
	f := cfg.Backups.Files
	if f.S3() {
		return f.Target
	}
	_, folder := f.Share()
	return path.Join("/repo", folder)
}

// BackupShareHostPath is where a share target is bound into the
// platform's LXCs, "" for a bucket.
func BackupShareHostPath(cfg *platform.Config) string {
	if cfg.Backups.Files.S3() {
		return ""
	}
	return BackupShareMount
}

// PrepareAnsible writes the platform's Ansible assets and inventory into
// the GitOps repo's ansible folder, as bootstrap does, and returns that
// folder: for playbooks run on the base services' LXCs outside bootstrap.
func PrepareAnsible(cfg *platform.Config, gitopsRepoPath string) (string, error) {
	ips, _, err := allocateIPs(cfg)
	if err != nil {
		return "", fmt.Errorf("allocating static IPs: %w", err)
	}
	internal, err := InternalEndpointsFor(cfg)
	if err != nil {
		return "", err
	}
	if err := materialize.Assets(gitopsRepoPath); err != nil {
		return "", fmt.Errorf("materializing base-service assets: %w", err)
	}
	ansibleDir := filepath.Join(gitopsRepoPath, "ansible")
	technitium := ips[Hostname("technitium")]
	if err := writeInventory(ansibleDir, cfg.Domain, cfg.Timezone, internal, PublicEndpointsFor(cfg), ips, cfg.LXCNameservers(technitium), cfg.TechnitiumNameservers(technitium)); err != nil {
		return "", fmt.Errorf("writing ansible inventory: %w", err)
	}
	return ansibleDir, nil
}
