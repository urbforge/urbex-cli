package restore

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/urbforge/urbex-cli/internal/runner"
)

// The platform's data from the file layer, ADR-0036 point 7: urbex
// restore platform puts the forge's, Komodo's and Keycloak's data back,
// as one backup run left them, into the running platform. An Ansible
// playbook (platform/ansible/restore-platform.yml) does the work on
// their LXCs: it lists the snapshots, then restores the ones picked
// here.

// PlatformServices are the platform's services with data in the file
// layer, in the order a backup run copies them.
var PlatformServices = []string{"gitea", "komodo", "keycloak"}

// RunGap separates two backup runs: a run copies its machines one after
// another within minutes, and runs are a day apart.
const RunGap = 2 * time.Hour

// Snapshot is a restic snapshot, as `restic snapshots --json` lists it.
type Snapshot struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Paths    []string  `json:"paths"`
	Tags     []string  `json:"tags"`
}

// ParseSnapshots reads `restic snapshots --json`.
func ParseSnapshots(data []byte) ([]Snapshot, error) {
	var snaps []Snapshot
	if err := json.Unmarshal(data, &snaps); err != nil {
		return nil, fmt.Errorf("reading restic's list of snapshots: %w", err)
	}
	return snaps, nil
}

// Run is one backup run: the newest snapshot of each service in it.
type Run struct {
	// Time is the run's last snapshot.
	Time      time.Time
	Snapshots map[string]Snapshot
}

// Runs groups snapshots into backup runs, oldest first: snapshots less
// than RunGap apart are one run. hostname names each service's machine
// (the snapshots' host); other hosts' snapshots are left out.
func Runs(snaps []Snapshot, hostname func(service string) string) []Run {
	service := map[string]string{}
	for _, s := range PlatformServices {
		service[hostname(s)] = s
	}
	return runsBy(snaps, service)
}

// runsBy groups the snapshots of the hosts in service into runs, each
// snapshot under its host's key.
func runsBy(snaps []Snapshot, service map[string]string) []Run {
	var ours []Snapshot
	for _, s := range snaps {
		if _, ok := service[s.Hostname]; ok {
			ours = append(ours, s)
		}
	}
	sort.SliceStable(ours, func(i, j int) bool { return ours[i].Time.Before(ours[j].Time) })
	var runs []Run
	for _, s := range ours {
		if len(runs) == 0 || s.Time.Sub(runs[len(runs)-1].Time) > RunGap {
			runs = append(runs, Run{Snapshots: map[string]Snapshot{}})
		}
		r := &runs[len(runs)-1]
		r.Time = s.Time
		r.Snapshots[service[s.Hostname]] = s
	}
	return runs
}

// PickRun returns the newest run at or before at (zero: the newest) that
// has a snapshot of each of services.
func PickRun(runs []Run, services []string, at time.Time) (Run, error) {
	return pickRun(runs, services, at, "the platform")
}

// pickRun is PickRun for what's in the runs, named what in its errors.
func pickRun(runs []Run, services []string, at time.Time, what string) (Run, error) {
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if !at.IsZero() && r.Time.After(at) {
			continue
		}
		if hasAll(r, services) {
			return r, nil
		}
	}
	if len(runs) == 0 {
		return Run{}, fmt.Errorf("no snapshot of %s in the backups' repository: has the file layer run yet?", what)
	}
	var seen []string
	for _, r := range runs {
		have := slices.Sorted(maps.Keys(r.Snapshots))
		seen = append(seen, fmt.Sprintf("%s (%s)", r.Time.Local().Format("2006-01-02 15:04"), strings.Join(have, ", ")))
	}
	when := ""
	if !at.IsZero() {
		when = " at or before " + at.Format("2006-01-02 15:04 MST")
	}
	return Run{}, fmt.Errorf("no backup run%s has %s; the runs are: %s", when, strings.Join(services, ", "), strings.Join(seen, "; "))
}

func hasAll(r Run, services []string) bool {
	for _, s := range services {
		if _, ok := r.Snapshots[s]; !ok {
			return false
		}
	}
	return true
}

// ParseOnly reads --only: some of PlatformServices, comma-separated;
// empty is all of them. The result is in PlatformServices' order.
func ParseOnly(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return slices.Clone(PlatformServices), nil
	}
	want := map[string]bool{}
	for _, name := range strings.Split(s, ",") {
		name = strings.TrimSpace(name)
		if name == "forgejo" {
			name = "gitea"
		}
		if !slices.Contains(PlatformServices, name) {
			return nil, fmt.Errorf("--only %q: %q isn't one of %s", s, name, strings.Join(PlatformServices, ", "))
		}
		want[name] = true
	}
	var services []string
	for _, name := range PlatformServices {
		if want[name] {
			services = append(services, name)
		}
	}
	return services, nil
}

// PlatformOptions is a restore of the platform's data.
type PlatformOptions struct {
	// Services are restored, some of PlatformServices.
	Services []string
	// At picks the newest run at or before it; zero is the newest.
	At time.Time
	// Yes confirms: without it Platform only says what it would restore.
	Yes bool
	// Hostname names a service's machine, the snapshots' host.
	Hostname func(service string) string
	// AnsibleDir holds the playbook and the inventory.
	AnsibleDir string
	// Env reaches ansible-playbook: URBEX_BACKUP_REPOSITORY,
	// URBEX_BACKUP_PASSWORD, the bucket's key and Komodo's API key.
	Env []string
	// ResticImage is the image restic runs from on the LXCs.
	ResticImage string
	// Share is where a share target is bound into the LXCs, "" for a
	// bucket.
	Share string
	// GitOpsRepoPath is the operator's working copy, named in the next
	// steps.
	GitOpsRepoPath string
	// Require are the services the run must have, Services when empty:
	// urbex bootstrap --restore restores the forge and Komodo first, and
	// Keycloak from the same run once it runs.
	Require []string
	// InBootstrap leaves out the next steps: bootstrap takes them.
	InBootstrap bool
}

// Platform restores the platform's data from the file layer: it lists
// the snapshots, picks the run, and - with o.Yes - restores it. It
// returns the run.
func Platform(ctx context.Context, run runner.CommandRunner, out io.Writer, o PlatformOptions) (Run, error) {
	if len(o.Services) == 0 {
		return Run{}, fmt.Errorf("nothing to restore")
	}
	require := o.Require
	if len(require) == 0 {
		require = o.Services
	}
	list, err := os.CreateTemp("", "urbex-restore-snapshots-*.json")
	if err != nil {
		return Run{}, err
	}
	list.Close()
	defer os.Remove(list.Name())
	listVars, err := json.Marshal(map[string]any{
		"restore_list": list.Name(), "restore_list_host": o.Hostname(o.Services[0]),
		"restic_image": o.ResticImage, "restic_share": o.Share,
	})
	if err != nil {
		return Run{}, err
	}
	fmt.Fprintln(out, "Listing the platform's snapshots in the backups' repository...")
	if err := run.Run(ctx, runner.Command{Dir: o.AnsibleDir, Name: "ansible-playbook", Env: o.Env,
		Args: []string{"-i", "inventory.yml", "restore-platform.yml", "-e", string(listVars)}}); err != nil {
		return Run{}, fmt.Errorf("listing the snapshots: %w", err)
	}
	data, err := os.ReadFile(list.Name())
	if err != nil {
		return Run{}, err
	}
	snaps, err := ParseSnapshots(data)
	if err != nil {
		return Run{}, err
	}
	r, err := PickRun(Runs(snaps, o.Hostname), require, o.At)
	if err != nil {
		return Run{}, err
	}

	fmt.Fprintf(out, "The backup run of %s:\n", r.Time.Local().Format("2006-01-02 15:04 MST"))
	ids := map[string]string{}
	for _, s := range o.Services {
		snap := r.Snapshots[s]
		ids[s] = snap.ID
		fmt.Fprintf(out, "  %-9s snapshot %s of %s\n", s, snap.ShortID, snap.Time.Local().Format("2006-01-02 15:04:05"))
	}
	if !o.Yes {
		fmt.Fprintf(out, "Restoring replaces their data with the backup's: whatever changed since %s is lost - in the forge, the GitOps repo's newer commits too.\nKomodo Core is stopped meanwhile. Run again with --yes to restore.\n", r.Time.Local().Format("2006-01-02 15:04"))
		return r, nil
	}

	vars, err := json.Marshal(map[string]any{
		"restore_snapshots": ids, "restic_image": o.ResticImage, "restic_share": o.Share,
		// bootstrap connects the other machines' Periphery after.
		"restore_wait_stacks": !o.InBootstrap,
	})
	if err != nil {
		return Run{}, err
	}
	fmt.Fprintf(out, "Restoring %s...\n", strings.Join(o.Services, ", "))
	if err := run.Run(ctx, runner.Command{Dir: o.AnsibleDir, Name: "ansible-playbook", Env: o.Env,
		Args: []string{"-i", "inventory.yml", "restore-platform.yml", "-e", string(vars)}}); err != nil {
		return r, fmt.Errorf("restoring the platform: %w (Komodo Core is started again; see the playbook's output for each service)", err)
	}
	fmt.Fprintf(out, "Restored %s to %s.\n", strings.Join(o.Services, ", "), r.Time.Local().Format("2006-01-02 15:04"))
	if !o.InBootstrap && (slices.Contains(o.Services, "gitea") || slices.Contains(o.Services, "komodo")) {
		fmt.Fprintf(out, "Next: run 'urbex bootstrap' - it pushes the GitOps repo's newer commits from %s back to the forge, and sets Komodo's resources from urbex.platform.yaml again.\n", o.GitOpsRepoPath)
	}
	return r, nil
}
