package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/manifest"
)

func TestProjectRestoreApps(t *testing.T) {
	m := &manifest.Manifest{Project: "shop", Services: []manifest.Service{
		{Name: "db", Image: "postgres:17", Provides: manifest.InterfacePostgres, Volumes: []manifest.Volume{{Name: "data", Path: "/var/lib/postgresql/data"}}},
		{Name: "api", Runtime: "go", Uses: []string{"db"}, Volumes: []manifest.Volume{{Name: "uploads", Path: "/uploads"}}},
		{Name: "worker", Runtime: "go", Uses: []string{"db"}},
		{Name: "cache", Image: "redis:7", Volumes: []manifest.Volume{{Name: "data", Path: "/data"}}},
	}}
	stacks := []bootstrap.ProjectBackupStack{{Stack: "urbex-backup-shop-db-prod", Host: "shop-db-prod"}, {Stack: "urbex-backup-shop-api-prod", Host: "shop-api-prod"}}

	apps, err := ProjectRestoreApps(m, "prod", "", stacks)
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 || apps[0].Name != "db" || apps[1].Name != "api" {
		t.Fatalf("the applications with a backup Stack, got %+v", apps)
	}
	db := apps[0]
	if !db.Postgres || db.Stack != "shop-db-prod" || db.BackupStack != "urbex-backup-shop-db-prod" || !slices.Equal(db.Paths, []string{"/data/db/data"}) {
		t.Errorf("db: %+v", db)
	}
	if !slices.Equal(db.Users, []string{"shop-api-prod", "shop-worker-prod"}) {
		t.Errorf("its users: %v", db.Users)
	}

	if apps, err := ProjectRestoreApps(m, "prod", "api", stacks); err != nil || len(apps) != 1 || apps[0].Name != "api" {
		t.Errorf("--app api: %+v %v", apps, err)
	}
	if _, err := ProjectRestoreApps(m, "prod", "cache", stacks); err == nil || !strings.Contains(err.Error(), "no backup Stack") {
		t.Errorf("--app without a backup Stack: %v", err)
	}
	if _, err := ProjectRestoreApps(m, "prod", "worker", stacks); err == nil || !strings.Contains(err.Error(), "one of db, api, cache") {
		t.Errorf("--app without named volumes: %v", err)
	}
	if _, err := ProjectRestoreApps(m, "prod", "", nil); err == nil || !strings.Contains(err.Error(), "no data in the backups") {
		t.Errorf("no backup Stack at all: %v", err)
	}
}
