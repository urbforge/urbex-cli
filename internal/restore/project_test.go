package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakeShell struct {
	k          *fakeProjectKomodo
	stack, svc string
}

func (s *fakeShell) Run(ctx context.Context, command string) (string, int, error) {
	s.k.log = append(s.k.log, fmt.Sprintf("run %s/%s: %s", s.stack, s.svc, command))
	if strings.Contains(command, "restic snapshots") {
		return "\x1b[?2004h$ " + command + "\n\x1b[2K" + s.k.snapshots + "\n", 0, nil
	}
	if s.k.fail != "" && strings.Contains(command, s.k.fail) {
		return "boom", 1, nil
	}
	return "ok", 0, nil
}
func (s *fakeShell) Close(ctx context.Context) error { return nil }

type fakeProjectKomodo struct {
	log       []string
	snapshots string
	fail      string
}

func (k *fakeProjectKomodo) Shell(stack, service string) Shell {
	return &fakeShell{k: k, stack: stack, svc: service}
}
func (k *fakeProjectKomodo) StopStack(ctx context.Context, name string) error {
	k.log = append(k.log, "stop "+name)
	return nil
}
func (k *fakeProjectKomodo) StartStack(ctx context.Context, name string) error {
	k.log = append(k.log, "start "+name)
	return nil
}

func snapshotsJSON(t *testing.T, snaps ...Snapshot) string {
	data, err := json.Marshal(snaps)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func shopApps() []ProjectApp {
	return []ProjectApp{
		{Name: "db", Stack: "shop-db-prod", Host: "shop-db-prod", BackupStack: "urbex-backup-shop-db-prod",
			Paths: []string{"/data/db/data"}, Postgres: true, Users: []string{"shop-api-prod"}},
		{Name: "api", Stack: "shop-api-prod", Host: "shop-api-prod", BackupStack: "urbex-backup-shop-api-prod",
			Paths: []string{"/data/api/uploads"}},
	}
}

func TestProject_RestoresOneRunStoppingWhatUsesTheData(t *testing.T) {
	day := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	k := &fakeProjectKomodo{snapshots: snapshotsJSON(t,
		Snapshot{ID: "old-db", ShortID: "olddb", Time: day.Add(-24 * time.Hour), Hostname: "shop-db-prod"},
		Snapshot{ID: "old-api", ShortID: "oldapi", Time: day.Add(-24*time.Hour + time.Minute), Hostname: "shop-api-prod"},
		Snapshot{ID: "new-db", ShortID: "newdb", Time: day, Hostname: "shop-db-prod"},
		Snapshot{ID: "new-api", ShortID: "newapi", Time: day.Add(2 * time.Minute), Hostname: "shop-api-prod"},
		Snapshot{ID: "other", ShortID: "other", Time: day, Hostname: "elsewhere"},
	)}
	var out bytes.Buffer
	opts := ProjectOptions{Project: "shop", Env: "prod", Apps: shopApps()}

	if err := Project(context.Background(), k, &out, opts); err != nil {
		t.Fatal(err)
	}
	if len(k.log) != 1 || !strings.Contains(k.log[0], "restic snapshots --json --tag project:shop,env:prod") {
		t.Errorf("without --yes it only lists: %v", k.log)
	}
	if !strings.Contains(out.String(), "newdb") || !strings.Contains(out.String(), "Stopped meanwhile: shop-api-prod.") || !strings.Contains(out.String(), "--yes") {
		t.Errorf("output:\n%s", out.String())
	}

	k.log = nil
	opts.Yes = true
	if err := Project(context.Background(), k, &out, opts); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"run urbex-backup-shop-db-prod/restic: " + ListCommand("shop", "prod"),
		"stop shop-api-prod",
		"run urbex-backup-shop-db-prod/restic: " + RestoreDumpsCommand("new-db", "/data/db/data"),
		"run shop-db-prod/app: " + PgRestoreCommand,
		"run urbex-backup-shop-api-prod/restic: " + RestoreVolumeCommand("new-api", "/data/api/uploads"),
		"start shop-api-prod",
	}
	if strings.Join(k.log, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(k.log, "\n"), strings.Join(want, "\n"))
	}

	// --at: the run before.
	k.log = nil
	opts.At = day.Add(-time.Hour)
	if err := Project(context.Background(), k, &out, opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(k.log, "\n"), "restic restore old-api") {
		t.Errorf("--at should pick the older run: %v", k.log)
	}
}

func TestProject_AFailureStillStartsTheApplicationsAgain(t *testing.T) {
	now := time.Now()
	k := &fakeProjectKomodo{fail: "pg_restore", snapshots: snapshotsJSON(t,
		Snapshot{ID: "a", ShortID: "a", Time: now, Hostname: "shop-db-prod"},
		Snapshot{ID: "b", ShortID: "b", Time: now, Hostname: "shop-api-prod"},
	)}
	var out bytes.Buffer
	err := Project(context.Background(), k, &out, ProjectOptions{Project: "shop", Env: "prod", Apps: shopApps(), Yes: true})
	if err == nil || !strings.Contains(err.Error(), "not restored: db") {
		t.Fatalf("expected db to fail, got %v", err)
	}
	if k.log[len(k.log)-1] != "start shop-api-prod" {
		t.Errorf("the api starts again: %v", k.log)
	}
	if !strings.Contains(strings.Join(k.log, "\n"), "restic restore b") {
		t.Errorf("the other applications are still restored: %v", k.log)
	}
}

func TestProject_NeedsARunWithEveryMachine(t *testing.T) {
	k := &fakeProjectKomodo{snapshots: snapshotsJSON(t, Snapshot{ID: "a", ShortID: "a", Time: time.Now(), Hostname: "shop-db-prod"})}
	err := Project(context.Background(), k, &bytes.Buffer{}, ProjectOptions{Project: "shop", Env: "prod", Apps: shopApps()})
	if err == nil || !strings.Contains(err.Error(), "shop-api-prod") {
		t.Errorf("expected no run with both machines, got %v", err)
	}
	k.snapshots = "[]"
	err = Project(context.Background(), k, &bytes.Buffer{}, ProjectOptions{Project: "shop", Env: "prod", Apps: shopApps()})
	if err == nil || !strings.Contains(err.Error(), "no snapshot of shop prod") {
		t.Errorf("expected no snapshot, got %v", err)
	}
}

func TestProjectCommands_FitATerminalLine(t *testing.T) {
	for _, c := range []string{ListCommand("my-shop", "staging"), RestoreVolumeCommand("0123456789abcdef", "/data/api/uploads"), RestoreDumpsCommand("0123456789abcdef", "/data/db/data"), PgRestoreCommand} {
		if len(c) >= 1024 || strings.ContainsAny(c, "\r\n") {
			t.Errorf("not one terminal line: %s", c)
		}
	}
}

// On a new LXC the dumps' folder isn't there before the first dump: the
// restore makes it before emptying it.
func TestRestoreDumpsCommand_MakesTheFolderFirst(t *testing.T) {
	c := RestoreDumpsCommand("abc", "/data/db/data")
	if !strings.Contains(c, "mkdir -p /data/db/data/urbex-dumps; find /data/db/data/urbex-dumps") {
		t.Errorf("the folder should be made before find: %s", c)
	}
}
