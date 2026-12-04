package cli

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/platform"
)

type backupVariables map[string]string

func (v backupVariables) Variable(_ context.Context, name string) (string, bool, error) {
	s, ok := v[name]
	return s, ok, nil
}

// urbex status: each machine's last backup of each kind, its size, the
// stale ones, and the last run's failures.
func TestLastBackups(t *testing.T) {
	local := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = local })
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	at := func(h int) int64 { return now.Add(-time.Duration(h) * time.Hour).Unix() }
	cfg := &platform.Config{}
	cfg.Backups.Proxmox.Storage = "pbs"
	state := `{"run": {"at": ` + itoa(at(1)) + `, "ok": false, "failures": ["restic urbex-komodo: not backed up (exit 1)"]},
		"machines": {"urbex-gitea": {"proxmox": {"since": 1, "last": ` + itoa(at(9)) + `, "size": 1234567890}},
		             "urbex-komodo": {"proxmox": {"since": 1, "last": ` + itoa(at(40)) + `, "size": 999}, "files": {"since": ` + itoa(at(2)) + `}}}}`
	v := backupVariables{bootstrap.BackupStateVariable: state}

	if got, err := lastBackups(ctx, v, &platform.Config{}, now); got != nil || err != nil {
		t.Errorf("no layer: %+v, %v", got, err)
	}
	if got, err := lastBackups(ctx, backupVariables{}, cfg, now); got != nil || err != nil {
		t.Errorf("never ran: %+v, %v", got, err)
	}
	got, err := lastBackups(ctx, v, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	printLastBackups(&out, got)
	want := `  urbex-gitea              proxmox  2026-12-02 03:00  1.2 GB
  urbex-komodo             proxmox  2026-11-30 20:00  999 B  (older than 36 h)
                           files    none yet (since 2026-12-02 10:00)
  last run 2026-12-02 11:00: failed - restic urbex-komodo: not backed up (exit 1)
`
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
