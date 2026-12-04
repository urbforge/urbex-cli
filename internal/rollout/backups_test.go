package rollout

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/envrepo"
	"github.com/urbforge/urbex-cli/internal/manifest"
)

// The projects' backup Stacks (urbforge/urbex-cli#123).

func backupTarget(fb *FileBackups) Target {
	no := false
	return Target{Project: "shop", Env: "prod", FileBackups: fb, Services: []manifest.Service{
		{Name: "db", Image: "postgres:17", Provides: manifest.InterfacePostgres, Port: 5432,
			Volumes: []manifest.Volume{{Name: "data", Path: "/var/lib/postgresql/data"}}},
		{Name: "api", Runtime: "go", Port: 8080, Backup: &manifest.Backup{Before: "sync"},
			Volumes: []manifest.Volume{{Name: "uploads", Path: "/uploads"}, {Name: "cache", Path: "/cache", Backup: &no}, {Share: "media", Path: "/media"}}},
		{Name: "worker", Runtime: "go", Port: 9000},
	}}
}

func TestSetupEnv_BackupStacksOnTheLXCsWithData(t *testing.T) {
	k := &fakeKomodo{}
	r := newRollout(&fakeGitea{}, k, &fakeGit{})
	repo := envrepo.Repo{Path: t.TempDir()}
	fb := &FileBackups{Environment: "RESTIC_REPOSITORY=[[URBEX_BACKUP_REPOSITORY]]\n"}
	if err := r.SetupEnv(context.Background(), backupTarget(fb), repo); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"shop-db-prod", "shop-api-prod"} {
		name := "urbex-backup-" + host
		cfg, ok := k.stacks[name]
		if !ok {
			t.Fatalf("no backup Stack %s: %v", name, k.stacks)
		}
		if cfg.ServerID != host || cfg.Environment != fb.Environment || cfg.RunDirectory != "platform/backup/"+host {
			t.Errorf("%s: %+v", name, cfg)
		}
		if got := strings.Join(k.tags["Stack "+name], ","); got != "backup,shop,prod" {
			t.Errorf("%s tags: %s", name, got)
		}
		if _, err := os.Stat(filepath.Join(repo.Path, "platform/backup", host, "compose.yaml")); err != nil {
			t.Errorf("no compose file for %s: %v", host, err)
		}
	}
	if _, ok := k.stacks["urbex-backup-shop-worker-prod"]; ok {
		t.Error("an LXC without named volumes has no backup Stack")
	}
	compose, _ := os.ReadFile(filepath.Join(repo.Path, "platform/backup/shop-api-prod/compose.yaml"))
	if !strings.Contains(string(compose), "/srv/volumes/api/uploads:/data/api/uploads") || strings.Contains(string(compose), "/srv/volumes/api/cache") || strings.Contains(string(compose), "/srv/shares") {
		t.Errorf("the api's backup Stack mounts the uploads only (not backup: false, not a share):\n%s", compose)
	}
	var stacks []bootstrap.ProjectBackupStack
	if err := json.Unmarshal([]byte(k.variables["URBEX_BACKUP_STACKS_SHOP_PROD"]), &stacks); err != nil {
		t.Fatalf("the variable: %v", err)
	}
	if len(stacks) != 2 {
		t.Fatalf("two backup Stacks, got %+v", stacks)
	}
	db, api := stacks[0], stacks[1]
	if db.Host != "shop-db-prod" || !slices.Equal(db.Paths, []string{"/data/db/data"}) || !slices.Equal(db.Excludes, []string{"/data/db/data/pgdata"}) {
		t.Errorf("the PostgreSQL's: its volume without its data directory, got %+v", db)
	}
	if !slices.Equal(db.Tags, []string{"project", "project:shop", "env:prod"}) {
		t.Errorf("tags: %v", db.Tags)
	}
	if len(api.Before) != 1 || api.Before[0] != (bootstrap.BackupBefore{Stack: "shop-api-prod", Service: "app", Command: "sync"}) {
		t.Errorf("the api's backup.before, in its Stack: %+v", api.Before)
	}

	k.deployed = nil
	if err := r.DeployBackups(context.Background(), backupTarget(fb)); err != nil {
		t.Fatal(err)
	}
	if strings.Join(k.deployed, ",") != "urbex-backup-shop-db-prod,urbex-backup-shop-api-prod" {
		t.Errorf("deployed %v", k.deployed)
	}
}

func TestSetupEnv_BackupStacksWaitForTheShareAndGoWithTheFileLayer(t *testing.T) {
	k := &fakeKomodo{}
	r := newRollout(&fakeGitea{}, k, &fakeGit{})
	repo := envrepo.Repo{Path: t.TempDir()}
	fb := &FileBackups{Waiting: map[string]bool{"shop-db-prod": true}}
	if err := r.SetupEnv(context.Background(), backupTarget(fb), repo); err != nil {
		t.Fatal(err)
	}
	if _, ok := k.stacks["urbex-backup-shop-db-prod"]; ok {
		t.Error("an LXC waiting for the share has no backup Stack yet")
	}
	if !slices.Contains(k.destroyed, "urbex-backup-shop-db-prod") {
		t.Errorf("one left by an earlier apply is removed, destroyed %v", k.destroyed)
	}
	k.deployed = nil
	if err := r.DeployBackups(context.Background(), backupTarget(fb)); err != nil {
		t.Fatal(err)
	}
	if strings.Join(k.deployed, ",") != "urbex-backup-shop-api-prod" {
		t.Errorf("deployed %v", k.deployed)
	}

	// The file layer off: every backup Stack, its folder and the
	// variable go.
	k.destroyed, k.deletedVariables = nil, nil
	if err := r.SetupEnv(context.Background(), backupTarget(nil), repo); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"shop-db-prod", "shop-api-prod", "shop-worker-prod"} {
		if !slices.Contains(k.destroyed, "urbex-backup-"+host) {
			t.Errorf("urbex-backup-%s not removed: %v", host, k.destroyed)
		}
	}
	if _, err := os.Stat(filepath.Join(repo.Path, "platform/backup/shop-api-prod")); !os.IsNotExist(err) {
		t.Errorf("the folder should be gone: %v", err)
	}
	if !slices.Contains(k.deletedVariables, "URBEX_BACKUP_STACKS_SHOP_PROD") {
		t.Errorf("the variable should be deleted: %v", k.deletedVariables)
	}
	k.deployed = nil
	if err := r.DeployBackups(context.Background(), backupTarget(nil)); err != nil || len(k.deployed) != 0 {
		t.Errorf("nothing to deploy without the file layer: %v %v", k.deployed, err)
	}
}
