package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/komodo"
	"github.com/urbforge/urbex-cli/internal/platform"
)

// lastBackupsView is each machine's last backup of each kind and the
// backup Action's last run, as the Action keeps them in Komodo
// (urbforge/urbex-cli#124).
type lastBackupsView struct {
	Machines []lastBackupView `json:"machines"`
	LastRun  *backupRunView   `json:"lastRun,omitempty"`
}

type lastBackupView struct {
	bootstrap.LastBackup
	// Stale: older than bootstrap.BackupStaleAfter, or none for longer.
	Stale bool `json:"stale"`
}

type backupRunView struct {
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"`
	Failures []string  `json:"failures,omitempty"`
}

// backupKomodo is the Komodo the backup state is read from; nil before
// urbex bootstrap has given this machine its keys.
func backupKomodo(cfg *platform.Config, creds *credentials.Credentials) bootstrap.VariableReader {
	if creds.KomodoAPIKey == "" || creds.KomodoAPISecret == "" {
		return nil
	}
	ep, err := bootstrap.EndpointsFor(cfg)
	if err != nil {
		return nil
	}
	return komodo.New(ep.KomodoURL, creds.KomodoAPIKey, creds.KomodoAPISecret)
}

// lastBackups reads the backups' state, when a layer runs; nil without
// one, or before the Action's first run.
func lastBackups(ctx context.Context, v bootstrap.VariableReader, cfg *platform.Config, now time.Time) (*lastBackupsView, error) {
	b := cfg.Backups.WithDefaults()
	if v == nil || (!b.Proxmox.Enabled() && !b.Files.Enabled()) {
		return nil, nil
	}
	st, err := bootstrap.ReadBackupState(ctx, v)
	if err != nil || st == nil {
		return nil, err
	}
	view := &lastBackupsView{Machines: []lastBackupView{}}
	for _, l := range st.Last() {
		view.Machines = append(view.Machines, lastBackupView{LastBackup: l, Stale: l.Stale(now)})
	}
	if st.Run != nil {
		view.LastRun = &backupRunView{At: time.Unix(st.Run.At, 0), OK: st.Run.OK, Failures: st.Run.Failures}
	}
	return view, nil
}

// printLastBackups prints each machine's last backups under the summary.
func printLastBackups(out io.Writer, v *lastBackupsView) {
	if v == nil {
		return
	}
	const when = "2006-01-02 15:04"
	prev := ""
	for _, m := range v.Machines {
		name := m.Machine
		if name == prev {
			name = ""
		}
		prev = m.Machine
		line := fmt.Sprintf("  %-24s %-8s ", name, m.Layer)
		if m.At.IsZero() {
			line += "none yet (since " + m.Since.Local().Format(when) + ")"
		} else {
			line += fmt.Sprintf("%s  %s", m.At.Local().Format(when), humanSize(m.Size))
		}
		if m.Stale {
			line += fmt.Sprintf("  (older than %.0f h)", bootstrap.BackupStaleAfter.Hours())
		}
		fmt.Fprintln(out, line)
	}
	if r := v.LastRun; r != nil {
		if r.OK {
			fmt.Fprintf(out, "  last run %s: ok\n", r.At.Local().Format(when))
		} else {
			fmt.Fprintf(out, "  last run %s: failed - %s\n", r.At.Local().Format(when), strings.Join(r.Failures, "; "))
		}
	}
}

// humanSize is a size in bytes, in B, KB, MB, GB or TB (powers of 1000).
func humanSize(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}
