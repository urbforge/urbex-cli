package restore

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A project's data from the file layer, ADR-0036 point 7
// (urbforge/urbex-cli#123): urbex restore <env> puts an environment's
// named volumes and databases back, as one backup run left them, into
// the running environment. It works through Komodo: restic runs in the
// backup Stack next to the data, pg_restore in the PostgreSQL's
// container, and the applications are stopped meanwhile.

// ProjectApp is an application whose data an environment's restore puts
// back.
type ProjectApp struct {
	// Name is the application's, Stack its Komodo Stack.
	Name, Stack string
	// Host is its machine: the snapshots' host, and BackupStack the
	// backup Stack on it.
	Host, BackupStack string
	// Paths are its named volumes where the backup Stack mounts them.
	Paths []string
	// Postgres: its volume holds a PostgreSQL server, restored from its
	// dumps (the dumps folder next to the data directory), never from
	// its live files.
	Postgres bool
	// Users are the Stacks of the applications that use its database,
	// stopped while it is restored.
	Users []string
}

// Shell runs one-line commands in a container of a Stack.
type Shell interface {
	Run(ctx context.Context, command string) (output string, exitCode int, err error)
	Close(ctx context.Context) error
}

// ProjectKomodo is what a project's restore needs of Komodo.
type ProjectKomodo interface {
	// Shell opens a shell in the compose service of a Stack.
	Shell(stack, service string) Shell
	StopStack(ctx context.Context, name string) error
	StartStack(ctx context.Context, name string) error
}

// ProjectOptions is a restore of an environment's data.
type ProjectOptions struct {
	Project, Env string
	// Apps are restored; each has data in the file layer.
	Apps []ProjectApp
	// At picks the newest run at or before it; zero is the newest.
	At  time.Time
	Yes bool
}

// The services of the Stacks the restore runs in: restic in a backup
// Stack, the application in its own.
const (
	resticService = "restic"
	appService    = "app"
	// DumpsDir is the folder of a PostgreSQL's dumps in its volume, next
	// to its data directory (bootstrap.PostgresDumpsDir).
	DumpsDir = "urbex-dumps"
)

// ProjectTags are the restic tags that select an environment's
// snapshots: both of them (restic's comma).
func ProjectTags(project, env string) string {
	return "project:" + project + ",env:" + env
}

// ListCommand lists an environment's snapshots, as JSON on one line.
func ListCommand(project, env string) string {
	return "(set -e; restic snapshots --json --tag " + ProjectTags(project, env) + ")"
}

// terminalCodes are the escape sequences a terminal puts around and in
// front of what restic prints (erase line, bracketed paste).
var terminalCodes = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// ParseTerminalSnapshots finds restic's list in what a terminal printed
// around it: the line that is a JSON list, its escape codes left out.
func ParseTerminalSnapshots(output string) ([]Snapshot, error) {
	for _, line := range strings.Split(terminalCodes.ReplaceAllString(output, ""), "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "[") {
			if snaps, err := ParseSnapshots([]byte(t)); err == nil {
				return snaps, nil
			}
		}
	}
	return nil, fmt.Errorf("restic didn't list the snapshots: %s", lastLines(output, 3))
}

// RestoreVolumeCommand empties a volume where the backup Stack mounts it
// and restores it from a snapshot: what was added since goes too. The
// folder may not be there yet - the dumps' folder of a database on a new
// LXC, before its first dump (urbforge/urbex-cli#123).
func RestoreVolumeCommand(snapshot, path string) string {
	return fmt.Sprintf("(set -e; mkdir -p %[2]s; find %[2]s -mindepth 1 -maxdepth 1 -exec rm -rf {} +; restic restore %[1]s --target / --include %[2]s)", snapshot, path)
}

// RestoreDumpsCommand puts a PostgreSQL's dumps back from a snapshot,
// into the dumps folder of its volume, without touching its data
// directory.
func RestoreDumpsCommand(snapshot, path string) string {
	return RestoreVolumeCommand(snapshot, path+"/"+DumpsDir)
}

// PgRestoreCommand recreates each database of a PostgreSQL server from
// its dump, in its container, as its admin user over the local socket:
// dropped first, closing its connections, then created by pg_restore
// from the dump (from template0); template1 is the maintenance database
// the whole time, so that postgres itself can be restored too.
const PgRestoreCommand = `(set -e; export PGPASSWORD="$POSTGRES_PASSWORD"; D="$(dirname "$PGDATA")/` + DumpsDir + `"; ` +
	`for f in "$D"/*.dump; do [ -e "$f" ] || { echo "no dump in $D" >&2; exit 1; }; db="$(basename "$f" .dump)"; ` +
	`dropdb -U "$POSTGRES_USER" --maintenance-db=template1 --if-exists --force "$db"; ` +
	`pg_restore -U "$POSTGRES_USER" -d template1 --create "$f"; echo "restored $db"; done)`

// Project restores an environment's data from the file layer: it lists
// the environment's snapshots, picks the run that has every machine of
// the applications, and - with o.Yes - restores them.
func Project(ctx context.Context, k ProjectKomodo, out io.Writer, o ProjectOptions) error {
	if len(o.Apps) == 0 {
		return fmt.Errorf("nothing to restore")
	}
	shell := k.Shell(o.Apps[0].BackupStack, resticService)
	output, code, err := shell.Run(ctx, ListCommand(o.Project, o.Env))
	_ = shell.Close(ctx)
	if err != nil {
		return fmt.Errorf("listing the snapshots in %s: %w", o.Apps[0].BackupStack, err)
	}
	if code != 0 {
		return fmt.Errorf("listing the snapshots in %s: exit %d: %s", o.Apps[0].BackupStack, code, lastLines(output, 3))
	}
	snaps, err := ParseTerminalSnapshots(output)
	if err != nil {
		return err
	}
	hosts := map[string]string{}
	var want []string
	for _, a := range o.Apps {
		hosts[a.Host] = a.Host
		if !slices.Contains(want, a.Host) {
			want = append(want, a.Host)
		}
	}
	r, err := pickRun(runsBy(snaps, hosts), want, o.At, o.Project+" "+o.Env)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "The backup run of %s:\n", r.Time.Local().Format("2006-01-02 15:04 MST"))
	for _, a := range o.Apps {
		snap := r.Snapshots[a.Host]
		what := "its volumes"
		if a.Postgres {
			what = "its databases, from their dumps"
		}
		fmt.Fprintf(out, "  %-12s %s, snapshot %s of %s\n", a.Name, what, snap.ShortID, snap.Time.Local().Format("2006-01-02 15:04:05"))
	}
	stop := stopOrder(o.Apps)
	if !o.Yes {
		fmt.Fprintf(out, "Restoring replaces their data with the backup's: whatever changed since %s is lost.\n", r.Time.Local().Format("2006-01-02 15:04"))
		if len(stop) > 0 {
			fmt.Fprintf(out, "Stopped meanwhile: %s.\n", strings.Join(stop, ", "))
		}
		fmt.Fprintln(out, "Run again with --yes to restore.")
		return nil
	}

	// Whatever happens, what was stopped starts again.
	var stopped []string
	defer func() {
		for _, name := range stopped {
			if serr := k.StartStack(ctx, name); serr != nil {
				fmt.Fprintf(out, "%s didn't start again: %v - start it from Komodo.\n", name, serr)
			}
		}
	}()
	for _, name := range stop {
		fmt.Fprintf(out, "Stopping %s...\n", name)
		if err := k.StopStack(ctx, name); err != nil {
			return err
		}
		stopped = append(stopped, name)
	}
	var failed []string
	for _, a := range o.Apps {
		if err := restoreApp(ctx, k, out, a, r.Snapshots[a.Host].ID); err != nil {
			fmt.Fprintf(out, "%s: not restored - %v\n", a.Name, err)
			failed = append(failed, a.Name)
			continue
		}
		fmt.Fprintf(out, "%s: restored.\n", a.Name)
	}
	if len(failed) > 0 {
		return fmt.Errorf("not restored: %s (the applications are started again)", strings.Join(failed, ", "))
	}
	var names []string
	for _, a := range o.Apps {
		names = append(names, a.Name)
	}
	fmt.Fprintf(out, "Restored %s to %s.\n", strings.Join(names, ", "), r.Time.Local().Format("2006-01-02 15:04"))
	return nil
}

// stopOrder are the Stacks stopped while the data is restored: each
// application's but a PostgreSQL's - pg_restore needs it running - and
// those of the applications that use a PostgreSQL restored.
func stopOrder(apps []ProjectApp) []string {
	var stop []string
	add := func(name string) {
		if !slices.Contains(stop, name) {
			stop = append(stop, name)
		}
	}
	for _, a := range apps {
		if a.Postgres {
			for _, u := range a.Users {
				add(u)
			}
			continue
		}
		add(a.Stack)
	}
	return stop
}

func restoreApp(ctx context.Context, k ProjectKomodo, out io.Writer, a ProjectApp, snapshot string) error {
	restic := k.Shell(a.BackupStack, resticService)
	defer restic.Close(ctx)
	for _, p := range a.Paths {
		command := RestoreVolumeCommand(snapshot, p)
		if a.Postgres {
			command = RestoreDumpsCommand(snapshot, p)
		}
		if err := run(ctx, restic, command); err != nil {
			return fmt.Errorf("restic restore of %s: %w", p, err)
		}
	}
	if !a.Postgres {
		return nil
	}
	fmt.Fprintf(out, "%s: recreating its databases from the dumps...\n", a.Name)
	db := k.Shell(a.Stack, appService)
	defer db.Close(ctx)
	if err := run(ctx, db, PgRestoreCommand); err != nil {
		return fmt.Errorf("pg_restore: %w", err)
	}
	return nil
}

func run(ctx context.Context, s Shell, command string) error {
	output, code, err := s.Run(ctx, command)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit %d: %s", code, lastLines(output, 3))
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
