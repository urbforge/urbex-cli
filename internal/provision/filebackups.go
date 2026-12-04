package provision

import (
	"fmt"
	"sort"
	"strings"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/rollout"
)

// The backups' file layer for a project's data (ADR-0036, points 1 and
// 4; urbforge/urbex-cli#123): a backup Stack on each LXC with named
// volumes, which rollout.SetupEnv sets up from what fileBackups says.

// backupSharePath is the node's folder of the backups' share when the
// file layer's target is one (share:<name>), "" otherwise.
func (o *Orchestrator) backupSharePath() string {
	f := o.Config.Backups.Files
	if !f.Enabled() || f.S3() {
		return ""
	}
	name, _ := f.Share()
	return o.Config.Storage.Shares[name].Path
}

// fileBackups is the file layer for env's LXCs, nil when it doesn't run.
// It prints what keeps an LXC's data out of it: the share not bound yet
// (the pct set commands, from mountVolumes), or a VM with a share target.
func (o *Orchestrator) fileBackups(env string) *rollout.FileBackups {
	f := o.Config.Backups.Files
	if !f.Enabled() {
		return nil
	}
	if f.S3() && (o.Credentials.BackupS3AccessKeyID == "" || o.Credentials.BackupS3SecretAccessKey == "") {
		fmt.Fprintln(o.Out, "The backups' file layer doesn't copy this environment's data: "+bootstrap.ErrNoBackupS3Key.Error()+".")
		return nil
	}
	fb := &rollout.FileBackups{Environment: bootstrap.BackupStackEnvironment(f), Waiting: map[string]bool{}}
	if f.S3() {
		return fb
	}
	var commands, vms []string
	for host, command := range o.backupShareWaiting {
		fb.Waiting[host] = true
		commands = append(commands, command)
	}
	for _, svc := range o.deployables() {
		if svc.IsVM() && len(svc.BackedUpVolumes()) > 0 {
			host := MachineHostname(o.Manifest.Project, svc, env)
			fb.Waiting[host] = true
			vms = append(vms, svc.Name)
		}
	}
	sort.Strings(commands)
	if len(commands) > 0 {
		fmt.Fprintf(o.Out, "The backups' share isn't bound into the LXCs with data yet, and binding a folder of the node needs root@pam: on the node, as root, run\n  %s\nthen 'urbex apply %s' again. Until then the file layer doesn't copy their data.\n", strings.Join(commands, "\n  "), env)
	}
	if len(vms) > 0 {
		fmt.Fprintf(o.Out, "%s run in a VM, which can't have the node's folder bound: with a share target the file layer doesn't copy their data (the Proxmox layer does). A bucket target copies them.\n", strings.Join(vms, ", "))
	}
	return fb
}
