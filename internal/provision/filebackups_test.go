package provision

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/platform"
)

// The backups' share is bound into each LXC with data, as the platform's
// (urbforge/urbex-cli#123): until then that LXC's backup Stack waits, not
// its application.
func TestApply_BackupStacksWaitForTheBackupsShare(t *testing.T) {
	dir := t.TempDir()
	o, vols, ro, out := volumesOrchestrator(t)
	o.Manifest.Services = o.Manifest.Services[:1] // vault only
	o.Config.Storage.Shares["nas"] = platform.Share{Path: "/mnt/pve/nas"}
	o.Config.Backups.Files.Target = "share:nas/urbex"
	ctx := context.Background()

	if err := o.Apply(ctx, Options{Env: "prod", GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Apply: %v\n%s", err, out)
	}
	vmid := vmidOf(t, o, dir, "vault")
	host := Hostname(o.Manifest.Project, "vault", "prod")
	// Its named volume is mp0: the share takes the next free key.
	command := fmt.Sprintf("pct set %d -mp1 /mnt/pve/nas,mp=/mnt/urbex-backup", vmid)
	if !strings.Contains(out.String(), command) || !strings.Contains(out.String(), "root@pam") {
		t.Errorf("expected the operator's command %q:\n%s", command, out)
	}
	if !slices.Equal(ro.deployed, []string{"vault"}) {
		t.Errorf("vault is deployed all the same, got %v", ro.deployed)
	}
	if ro.fileBackups == nil || !ro.fileBackups.Waiting[host] || !strings.Contains(ro.fileBackups.Environment, "URBEX_BACKUP_REPO=/mnt/urbex-backup") {
		t.Errorf("its backup Stack waits: %+v", ro.fileBackups)
	}

	// The operator runs the command: the LXC restarts to mount it, and
	// its backup Stack is set up.
	vols.share(vmid, "mp1", "/mnt/pve/nas", "/mnt/urbex-backup", false)
	vols.pending[vmid] = []string{"mp1"}
	vols.reboots = nil
	out.Reset()
	if err := o.Apply(ctx, Options{Env: "prod", GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Apply after the share: %v\n%s", err, out)
	}
	if ro.fileBackups == nil || ro.fileBackups.Waiting[host] || strings.Contains(out.String(), "pct set") {
		t.Errorf("nothing waits now: %+v\n%s", ro.fileBackups, out)
	}
	if !slices.Equal(vols.reboots, []int{vmid}) {
		t.Errorf("the share pending on a running LXC needs a restart, got %v", vols.reboots)
	}
	if ro.backupDeploys == 0 {
		t.Error("apply deploys the backup Stacks")
	}
}

func TestApply_BackupStacksWithABucket(t *testing.T) {
	dir := t.TempDir()
	o, _, ro, out := volumesOrchestrator(t)
	o.Manifest.Services = o.Manifest.Services[:1]
	o.Config.Backups.Files.Target = "s3:https://s3.example.com/urbex"
	ctx := context.Background()

	if err := o.Apply(ctx, Options{Env: "prod", GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Apply: %v\n%s", err, out)
	}
	if ro.fileBackups != nil || !strings.Contains(out.String(), "backupS3AccessKeyId") {
		t.Errorf("without the bucket's key the file layer doesn't run: %+v\n%s", ro.fileBackups, out)
	}
	o.Credentials.BackupS3AccessKeyID, o.Credentials.BackupS3SecretAccessKey = "id", "secret"
	if err := o.Apply(ctx, Options{Env: "prod", GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Apply: %v\n%s", err, out)
	}
	if ro.fileBackups == nil || len(ro.fileBackups.Waiting) != 0 || !strings.Contains(ro.fileBackups.Environment, "AWS_ACCESS_KEY_ID") {
		t.Errorf("a bucket needs nothing bound: %+v", ro.fileBackups)
	}
}
