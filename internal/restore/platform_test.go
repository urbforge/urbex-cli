package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urbforge/urbex-cli/internal/runner"
)

func host(s string) string { return "urbex-" + s }

func snap(id, hostname, at string) Snapshot {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		panic(err)
	}
	return Snapshot{ID: id + "-full", ShortID: id, Time: t, Hostname: hostname, Tags: []string{"platform"}}
}

// Two nights, the second without Keycloak; a project's snapshot and a
// stray host in between.
var nights = []Snapshot{
	snap("g1", "urbex-gitea", "2026-11-27T06:10:00Z"),
	snap("k1", "urbex-komodo", "2026-11-27T06:12:00Z"),
	snap("c1", "urbex-keycloak", "2026-11-27T06:13:00Z"),
	snap("x1", "shop-db-prod", "2026-11-27T06:14:00Z"),
	snap("g2", "urbex-gitea", "2026-11-28T06:10:00Z"),
	snap("k2", "urbex-komodo", "2026-11-28T06:11:00Z"),
	// A second run of the forge by hand, within the same hour: the newest wins.
	snap("g3", "urbex-gitea", "2026-11-28T06:40:00Z"),
}

func TestRuns(t *testing.T) {
	runs := Runs(nights, host)
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2: %+v", len(runs), runs)
	}
	if got := runs[0].Snapshots; got["gitea"].ShortID != "g1" || got["komodo"].ShortID != "k1" || got["keycloak"].ShortID != "c1" {
		t.Errorf("first run = %+v", got)
	}
	if got := runs[1].Snapshots; got["gitea"].ShortID != "g3" || got["komodo"].ShortID != "k2" || len(got) != 2 {
		t.Errorf("second run = %+v", got)
	}
	if !runs[1].Time.Equal(nights[6].Time) {
		t.Errorf("second run's time = %v", runs[1].Time)
	}
}

func TestRuns_SortsTheList(t *testing.T) {
	reversed := []Snapshot{nights[2], nights[1], nights[0]}
	if runs := Runs(reversed, host); len(runs) != 1 || len(runs[0].Snapshots) != 3 {
		t.Errorf("runs = %+v", runs)
	}
}

func TestPickRun(t *testing.T) {
	runs := Runs(nights, host)
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	cases := []struct {
		name     string
		services []string
		at       time.Time
		want     string // the forge's snapshot, or the error
	}{
		{"all: the newest run with all three", PlatformServices, time.Time{}, "g1"},
		{"the forge and Komodo: the newest", []string{"gitea", "komodo"}, time.Time{}, "g3"},
		{"--at before the second night", []string{"gitea"}, at("2026-11-28T00:00:00Z"), "g1"},
		{"--at before everything", []string{"gitea"}, at("2026-11-26T00:00:00Z"), "no backup run at or before"},
	}
	for _, c := range cases {
		r, err := PickRun(runs, c.services, c.at)
		got := ""
		if err != nil {
			got = err.Error()
		} else {
			got = r.Snapshots["gitea"].ShortID
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if _, err := PickRun(nil, PlatformServices, time.Time{}); err == nil || !strings.Contains(err.Error(), "has the file layer run yet") {
		t.Errorf("no runs: %v", err)
	}
}

func TestParseOnly(t *testing.T) {
	cases := map[string]string{
		"":                 "gitea,komodo,keycloak",
		"keycloak, gitea":  "gitea,keycloak",
		"forgejo":          "gitea",
		"komodo,technitum": "error",
	}
	for in, want := range cases {
		got, err := ParseOnly(in)
		s := strings.Join(got, ",")
		if err != nil {
			s = "error"
		}
		if s != want {
			t.Errorf("ParseOnly(%q) = %q (%v), want %q", in, s, err, want)
		}
	}
}

// fakeAnsible answers the listing run by writing the snapshots, and
// records each run's extra variables.
type fakeAnsible struct {
	snapshots []Snapshot
	vars      []map[string]any
	envs      [][]string
}

func (f *fakeAnsible) Run(_ context.Context, c runner.Command) error {
	var vars map[string]any
	if err := json.Unmarshal([]byte(c.Args[len(c.Args)-1]), &vars); err != nil {
		return err
	}
	f.vars = append(f.vars, vars)
	f.envs = append(f.envs, c.Env)
	if list, ok := vars["restore_list"].(string); ok {
		data, _ := json.Marshal(f.snapshots)
		return os.WriteFile(list, data, 0o600)
	}
	return nil
}

func TestPlatform(t *testing.T) {
	opts := PlatformOptions{
		Services: []string{"gitea", "komodo"}, Hostname: host, AnsibleDir: "/ansible",
		Env: []string{"URBEX_BACKUP_PASSWORD=pw"}, ResticImage: "restic@sha256:x", Share: "/mnt/urbex-backup",
		GitOpsRepoPath: "/work/gitops",
	}

	// Without --yes: lists, says what it would restore, restores nothing.
	f := &fakeAnsible{snapshots: nights}
	var out bytes.Buffer
	if _, err := Platform(context.Background(), f, &out, opts); err != nil {
		t.Fatal(err)
	}
	if len(f.vars) != 1 || f.vars[0]["restore_list_host"] != "urbex-gitea" || f.vars[0]["restic_share"] != "/mnt/urbex-backup" {
		t.Fatalf("runs = %+v", f.vars)
	}
	if f.envs[0][0] != "URBEX_BACKUP_PASSWORD=pw" {
		t.Errorf("env = %v", f.envs[0])
	}
	if !strings.Contains(out.String(), "g3") || !strings.Contains(out.String(), "--yes") {
		t.Errorf("output:\n%s", out.String())
	}

	// With --yes: the run's snapshot ids reach the playbook.
	opts.Yes = true
	f = &fakeAnsible{snapshots: nights}
	out.Reset()
	if _, err := Platform(context.Background(), f, &out, opts); err != nil {
		t.Fatal(err)
	}
	if len(f.vars) != 2 {
		t.Fatalf("runs = %+v", f.vars)
	}
	ids, _ := f.vars[1]["restore_snapshots"].(map[string]any)
	if ids["gitea"] != "g3-full" || ids["komodo"] != "k2-full" || len(ids) != 2 {
		t.Errorf("restore_snapshots = %v", ids)
	}
	if !strings.Contains(out.String(), "urbex bootstrap") {
		t.Errorf("the next step is missing:\n%s", out.String())
	}

	// Keycloak alone: no bootstrap needed afterwards.
	opts.Services = []string{"keycloak"}
	f = &fakeAnsible{snapshots: nights}
	out.Reset()
	if _, err := Platform(context.Background(), f, &out, opts); err != nil {
		t.Fatal(err)
	}
	if ids, _ := f.vars[1]["restore_snapshots"].(map[string]any); ids["keycloak"] != "c1-full" {
		t.Errorf("restore_snapshots = %v", ids)
	}
	if strings.Contains(out.String(), "urbex bootstrap") {
		t.Errorf("Keycloak alone needs no bootstrap:\n%s", out.String())
	}
}
