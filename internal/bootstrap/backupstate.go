package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"
)

// The backup layers, as the Action names them in its state and metrics.
const (
	LayerProxmox = "proxmox"
	LayerFiles   = "files"
)

// BackupStaleAfter is how old a machine's last backup in a layer may be
// before it is a problem: a day and a half, so one late or slow run is
// none. Grafana alerts on the same (urbex-backups.yml).
const BackupStaleAfter = 36 * time.Hour

// BackupState is what the backup Action keeps in BackupStateVariable
// after each run (BackupState in platform/komodo/backup_logic.ts): each
// machine's last backup in each layer that runs, and the last run.
type BackupState struct {
	Run      *BackupRun                             `json:"run,omitempty"`
	Machines map[string]map[string]BackupLayerState `json:"machines"`
}

// BackupRun is the Action's last run: when it ended, whether everything
// succeeded, and what didn't.
type BackupRun struct {
	At       int64    `json:"at"`
	OK       bool     `json:"ok"`
	Failures []string `json:"failures,omitempty"`
}

// BackupLayerState is a machine's backups in one layer: since when the
// layer backs it up, and its last backup (Last zero: none yet) and that
// backup's size.
type BackupLayerState struct {
	Since int64 `json:"since"`
	Last  int64 `json:"last,omitempty"`
	Size  int64 `json:"size,omitempty"`
}

// LastBackup is one machine's last backup in one layer, for status and
// doctor.
type LastBackup struct {
	Machine string `json:"machine"`
	Layer   string `json:"layer"`
	// At is when it was taken, zero if the machine has none yet; Since,
	// since when the layer backs the machine up.
	At    time.Time `json:"at,omitzero"`
	Size  int64     `json:"size,omitempty"`
	Since time.Time `json:"since"`
}

// Stale reports whether the backup is older than BackupStaleAfter - or,
// for a machine without one, whether the layer has backed it up for
// longer than that.
func (b LastBackup) Stale(now time.Time) bool {
	from := b.At
	if from.IsZero() {
		from = b.Since
	}
	return now.Sub(from) > BackupStaleAfter
}

// Last lists each machine's last backup in each layer, by machine then
// layer (proxmox first).
func (s *BackupState) Last() []LastBackup {
	var out []LastBackup
	for _, m := range slices.Sorted(maps.Keys(s.Machines)) {
		for _, layer := range []string{LayerProxmox, LayerFiles} {
			l, ok := s.Machines[m][layer]
			if !ok {
				continue
			}
			b := LastBackup{Machine: m, Layer: layer, Since: time.Unix(l.Since, 0), Size: l.Size}
			if l.Last > 0 {
				b.At = time.Unix(l.Last, 0)
			}
			out = append(out, b)
		}
	}
	return out
}

// VariableReader reads a Komodo variable (komodo.Client).
type VariableReader interface {
	Variable(ctx context.Context, name string) (string, bool, error)
}

// ReadBackupState reads the backup Action's state; nil when it hasn't
// run yet.
func ReadBackupState(ctx context.Context, v VariableReader) (*BackupState, error) {
	text, ok, err := v.Variable(ctx, BackupStateVariable)
	if err != nil || !ok {
		return nil, err
	}
	var s BackupState
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		return nil, fmt.Errorf("reading %s: %w", BackupStateVariable, err)
	}
	return &s, nil
}
