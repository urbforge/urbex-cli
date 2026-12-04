package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/proxmoxapi"
)

type fakeBackup struct {
	perms, userPerms map[string]map[string]bool
	userErr, err     error
	storage          proxmoxapi.Storage
	storageErr       error
}

func (f fakeBackup) Permissions(context.Context) (map[string]map[string]bool, error) {
	return f.perms, f.err
}
func (f fakeBackup) PermissionsOf(context.Context, string) (map[string]map[string]bool, error) {
	return f.userPerms, f.userErr
}
func (f fakeBackup) StorageStatus(context.Context, string, string) (proxmoxapi.Storage, error) {
	return f.storage, f.storageErr
}

func TestBackupChecks(t *testing.T) {
	ctx := context.Background()
	token := "urbex-backup@pve!backup=00000000-1111-2222-3333-444444444444"
	cfg := &platform.Config{Proxmox: platform.ProxmoxConfig{Node: "pve", Pool: "urbex"}}
	cfg.Backups.Proxmox.Storage = "pbs"
	run := func(b BackupReader, tok string, c *platform.Config) []Check {
		r := &Report{}
		BackupChecks(ctx, b, tok, c, r)
		return r.Checks
	}
	full := map[string]map[string]bool{
		"/pool/urbex":  {"Pool.Audit": true, "VM.Audit": true, "VM.Backup": true},
		"/storage/pbs": {"Datastore.AllocateSpace": true, "Datastore.Audit": true},
	}
	goodStorage := proxmoxapi.Storage{Name: "pbs", Type: "pbs", Content: []string{"backup"}, Active: true, AvailGB: 900, TotalGB: 1000}

	off := &platform.Config{}
	if c := run(nil, "", off); len(c) != 1 || c[0].Status != Warn || !strings.Contains(c[0].Detail, "nothing backs the machines up") {
		t.Errorf("off: %+v", c)
	}
	if c := run(nil, "", cfg); len(c) != 1 || c[0].Status != Fail || !strings.Contains(c[0].Fix, "proxmoxBackupToken") {
		t.Errorf("no token: %+v", c)
	}
	if c := run(fakeBackup{}, "00000000-1111", cfg); c[0].Status != Fail || !strings.Contains(c[0].Detail, "token's id") {
		t.Errorf("secret only: %+v", c)
	}
	if c := run(fakeBackup{err: errors.New("401 authentication failure")}, token, cfg); c[0].Status != Fail || !strings.Contains(c[0].Detail, "401") {
		t.Errorf("refused: %+v", c)
	}
	c := run(fakeBackup{perms: full, userPerms: full, storage: goodStorage}, token, cfg)
	if len(c) != 2 || c[0].Status != OK || c[1].Status != OK || !strings.Contains(c[1].Detail, "pbs (pbs), 900 of 1000 GB free") {
		t.Errorf("all good: %+v", c)
	}
	// Granted on / to the user and the token: propagates down.
	root := map[string]map[string]bool{"/": {"Pool.Audit": true, "VM.Audit": true, "VM.Backup": true, "Datastore.AllocateSpace": true, "Datastore.Audit": true}}
	if c := run(fakeBackup{perms: root, userPerms: root, storage: goodStorage}, token, cfg); c[0].Status != OK {
		t.Errorf("granted on /: %+v", c)
	}

	// The lab's twice-seen case: the user has the storage, the
	// privilege-separated token doesn't.
	tokenOnlyPool := map[string]map[string]bool{"/pool/urbex": full["/pool/urbex"]}
	c = run(fakeBackup{perms: tokenOnlyPool, userPerms: full, storage: goodStorage}, token, cfg)
	if len(c) != 1 || c[0].Status != Fail ||
		!strings.Contains(c[0].Detail, "the token lacks Datastore.AllocateSpace, Datastore.Audit on /storage/pbs, which its user urbex-backup@pve has") ||
		!strings.Contains(c[0].Fix, "--tokens 'urbex-backup@pve!backup'") {
		t.Errorf("token lacks what its user has: %+v", c)
	}
	// Both lack VM.Backup.
	noBackup := map[string]map[string]bool{"/pool/urbex": {"Pool.Audit": true, "VM.Audit": true}, "/storage/pbs": full["/storage/pbs"]}
	c = run(fakeBackup{perms: noBackup, userPerms: noBackup, storage: goodStorage}, token, cfg)
	if c[0].Status != Fail || !strings.Contains(c[0].Detail, "the token and its user urbex-backup@pve lack VM.Backup on /pool/urbex") ||
		!strings.Contains(c[0].Fix, "--users urbex-backup@pve") {
		t.Errorf("both lack: %+v", c)
	}
	// The user's privileges unreadable: only the token's are named.
	c = run(fakeBackup{perms: noBackup, userErr: errors.New("403"), storage: goodStorage}, token, cfg)
	if c[0].Status != Fail || !strings.Contains(c[0].Detail, "the token lacks VM.Backup on /pool/urbex") {
		t.Errorf("user unreadable: %+v", c)
	}

	for name, s := range map[string]fakeBackup{
		"not on the node":   {storageErr: errors.New("500 storage 'pbs' does not exist")},
		"no backup content": {storage: proxmoxapi.Storage{Name: "pbs", Content: []string{"images", "rootdir"}, Active: true}},
		"inactive":          {storage: proxmoxapi.Storage{Name: "pbs", Content: []string{"backup"}}},
	} {
		s.perms, s.userPerms = full, full
		if c := run(s, token, cfg); len(c) != 2 || c[1].Status != Fail || c[1].Name != "backup storage" {
			t.Errorf("%s: %+v", name, c)
		}
	}
	if c := run(nil, "", nil); len(c) != 0 {
		t.Error("checked without a config")
	}
}

// The file layer (urbforge/urbex-cli#122): off, with what's missing, or
// running - and the secrets a rebuild needs, until they are stored.
func TestFilesBackupChecks(t *testing.T) {
	check := func(target string, creds FilesCredentials, commands []string, shareErr error) []Check {
		cfg := &platform.Config{Storage: platform.StorageConfig{Shares: map[string]platform.Share{"nas": {Path: "/mnt/pve/nas"}}}}
		cfg.Backups.Files.Target = target
		r := &Report{}
		FilesBackupChecks(cfg, creds, commands, shareErr, r)
		return r.Checks
	}
	full := FilesCredentials{Password: "pw", S3KeyID: "id", S3Secret: "sk", SecretsStored: "yes"}
	for _, tc := range []struct {
		name, target string
		creds        FilesCredentials
		commands     []string
		shareErr     error
		want         []string // status and a piece of the detail or fix, per check
	}{
		{"off", "", full, nil, nil, []string{"warn nothing is backed up"}},
		{"no password", "share:nas", FilesCredentials{}, nil, nil, []string{"fail urbex bootstrap"}},
		{"bucket without key", "s3:https://s3.example.com/b", FilesCredentials{Password: "pw"}, nil, nil, []string{"fail backupS3AccessKeyId"}},
		{"share not bound", "share:nas", full, []string{"pct set 9000 -mp0 /mnt/pve/nas,mp=/mnt/urbex-backup"}, nil, []string{"fail pct set 9000"}},
		{"share unreadable", "share:nas", full, nil, errors.New("401"), []string{"fail 401"}},
		{"running, secrets not stored", "share:nas/urbex", FilesCredentials{Password: "pw"}, nil, nil, []string{"ok share:nas/urbex", "warn backupSecretsStored"}},
		{"running", "s3:https://s3.example.com/b", full, nil, nil, []string{"ok keep 7 daily", "ok stored off the platform"}},
	} {
		got := check(tc.target, tc.creds, tc.commands, tc.shareErr)
		if len(got) != len(tc.want) {
			t.Errorf("%s: %d checks, want %d: %+v", tc.name, len(got), len(tc.want), got)
			continue
		}
		for i, w := range tc.want {
			status, piece, _ := strings.Cut(w, " ")
			c := got[i]
			if c.Status != status || !strings.Contains(c.Detail+" "+c.Fix, piece) {
				t.Errorf("%s: check %d = %+v, want %s with %q", tc.name, i, c, status, piece)
			}
		}
	}
}

func TestLastBackupChecks(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	h := int64(3600)
	cfg := &platform.Config{}
	cfg.Backups.Proxmox.Storage = "pbs"
	cfg.Backups.Files.Target = "s3:https://s3.example.com/urbex"
	run := func(c *platform.Config, available bool, st *bootstrap.BackupState, err error) []Check {
		r := &Report{}
		LastBackupChecks(c, available, st, err, now, r)
		return r.Checks
	}
	good := func() *bootstrap.BackupState {
		return &bootstrap.BackupState{
			Run: &bootstrap.BackupRun{At: now.Unix() - h, OK: true},
			Machines: map[string]map[string]bootstrap.BackupLayerState{
				"urbex-gitea":  {"proxmox": {Since: 1, Last: now.Unix() - 2*h, Size: 5}, "files": {Since: 1, Last: now.Unix() - 3*h}},
				"urbex-komodo": {"files": {Since: 1, Last: now.Unix() - 20*h}},
			},
		}
	}

	if c := run(&platform.Config{}, true, nil, nil); len(c) != 0 {
		t.Errorf("no layer: %+v", c)
	}
	if c := run(cfg, false, nil, nil); len(c) != 0 {
		t.Errorf("no Komodo keys: %+v", c)
	}
	if c := run(cfg, true, nil, errors.New("connection refused")); len(c) != 1 || c[0].Status != Warn || !strings.Contains(c[0].Detail, "connection refused") {
		t.Errorf("unreadable: %+v", c)
	}
	if c := run(cfg, true, nil, nil); len(c) != 1 || c[0].Status != Warn || !strings.Contains(c[0].Detail, "hasn't run yet") || !strings.Contains(c[0].Fix, "Komodo > Actions > urbex-backup") {
		t.Errorf("never ran: %+v", c)
	}
	if c := run(cfg, true, good(), nil); len(c) != 1 || c[0].Status != OK || !strings.Contains(c[0].Detail, "3 backups of proxmox and files, the oldest 20 h old") {
		t.Errorf("good: %+v", c)
	}

	st := good()
	st.Run = &bootstrap.BackupRun{At: now.Unix() - h, Failures: []string{"restic urbex-komodo: snapshots not listed (exit 1: Fatal: unable to open repository)"}}
	st.Machines["urbex-komodo"]["files"] = bootstrap.BackupLayerState{Since: 1, Last: now.Unix() - 40*h}
	st.Machines["hello-api-prod"] = map[string]bootstrap.BackupLayerState{"proxmox": {Since: now.Unix() - 50*h}}
	st.Machines["hello-db-prod"] = map[string]bootstrap.BackupLayerState{"proxmox": {Since: now.Unix() - 2*h}}
	c := run(cfg, true, st, nil)
	if len(c) != 1 || c[0].Status != Fail {
		t.Fatalf("problems: %+v", c)
	}
	for _, want := range []string{"failed: restic urbex-komodo: snapshots not listed", "urbex-komodo's last files backup is 40 h old", "hello-api-prod has no proxmox backup in 50 h"} {
		if !strings.Contains(c[0].Detail, want) {
			t.Errorf("detail lacks %q: %s", want, c[0].Detail)
		}
	}
	if strings.Contains(c[0].Detail, "hello-db-prod") {
		t.Errorf("a machine backed up for less than 36 h is no problem yet: %s", c[0].Detail)
	}

	st = good()
	delete(st.Machines["urbex-gitea"], "proxmox")
	if c := run(cfg, true, st, nil); c[0].Status != Fail || !strings.Contains(c[0].Detail, "the proxmox layer has no machine") {
		t.Errorf("a layer without machines: %+v", c)
	}
}
