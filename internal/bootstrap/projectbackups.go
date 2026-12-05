package bootstrap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/urbforge/urbex-cli/internal/komodo"
	"github.com/urbforge/urbex-cli/internal/manifest"
)

// The file layer for the projects' data (ADR-0036, points 1 and 4;
// urbforge/urbex-cli#123): a backup Stack on each LXC of a project that
// keeps named volumes - restic next to them, as on the platform's - and
// a Komodo variable per environment that tells the backup Action which
// Stacks to run, what they copy and the commands to run before.
const (
	// ProjectBackupDir is the GitOps repo's folder of the projects'
	// backup Stacks, one subfolder per LXC.
	ProjectBackupDir = PlatformStacksDir + "/backup"
	// ProjectBackupProject is their compose project, as the platform's.
	ProjectBackupProject = FileBackupProject
	// ProjectBackupVariablePrefix starts the variables the backup Action
	// reads the projects' backup Stacks from.
	ProjectBackupVariablePrefix = "URBEX_BACKUP_STACKS_"
	// ProjectBackupTag tags the projects' backup Stacks, besides the
	// project and the environment: the backup Action finds the
	// environments' variables by them.
	ProjectBackupTag = "backup"
	// ProjectSnapshotTag tags every snapshot of a project's data;
	// ProjectTagPrefix and EnvTagPrefix name its project and environment.
	ProjectSnapshotTag = "project"
	ProjectTagPrefix   = "project:"
	EnvTagPrefix       = "env:"
	// ProjectBackupData is where the backup Stack mounts the volumes:
	// <data>/<application>/<volume>.
	ProjectBackupData = "/data"
	// PostgresDataDir is a project PostgreSQL's data directory in its
	// volume (links.go sets PGDATA to it), left out of the copies: its
	// dumps, in PostgresDumpsDir next to it, are what is restored.
	PostgresDataDir  = "pgdata"
	PostgresDumpsDir = "urbex-dumps"
)

// ProjectBackupStackName is the backup Stack of a project's LXC.
func ProjectBackupStackName(host string) string { return FileBackupStackPrefix + host }

// ProjectBackupVariable is the variable that lists an environment's
// backup Stacks for the backup Action.
func ProjectBackupVariable(project, env string) string {
	return ProjectBackupVariablePrefix + variableWord(project) + "_" + variableWord(env)
}

var nonWord = regexp.MustCompile(`[^A-Z0-9]+`)

func variableWord(s string) string { return nonWord.ReplaceAllString(strings.ToUpper(s), "_") }

// BackupMount is one named volume a backup Stack copies: its folder on
// the LXC, where the Stack mounts it, and what restic leaves out of it.
type BackupMount struct {
	Service, Volume string
	Source          string // the folder on the LXC
	Target          string // inside the backup Stack
	Excludes        []string
	Postgres        bool
}

// ProjectBackupMounts are the named volumes the file layer copies of
// the applications on one LXC: all but those with backup: false, and a
// PostgreSQL's as its dumps (its data directory left out).
func ProjectBackupMounts(services []manifest.Service) []BackupMount {
	var mounts []BackupMount
	for _, svc := range services {
		for _, v := range svc.BackedUpVolumes() {
			m := BackupMount{
				Service: svc.Name, Volume: v.Name,
				Source: svc.LXCPath(v),
				Target: ProjectBackupData + "/" + svc.Name + "/" + v.Name,
			}
			if svc.Provides == manifest.InterfacePostgres {
				m.Postgres = true
				m.Excludes = []string{m.Target + "/" + PostgresDataDir}
			}
			mounts = append(mounts, m)
		}
	}
	return mounts
}

// ProjectBackupStack is what the backup Action runs on one LXC: the
// Stack, the host its snapshots are named after, what restic copies and
// leaves out, the snapshots' tags and the commands to run first (each in
// an application's Stack, service app). FileStack in backup_logic.ts.
type ProjectBackupStack struct {
	Stack    string         `json:"stack"`
	Host     string         `json:"host"`
	Paths    []string       `json:"paths"`
	Excludes []string       `json:"excludes,omitempty"`
	Tags     []string       `json:"tags"`
	Before   []BackupBefore `json:"before,omitempty"`
}

// BackupBefore is an application's backup.before, run in its Stack.
type BackupBefore struct {
	Stack   string `json:"stack"`
	Service string `json:"service"`
	Command string `json:"command"`
}

// ProjectBackupTags are the tags of a project environment's snapshots.
func ProjectBackupTags(project, env string) []string {
	return []string{ProjectSnapshotTag, ProjectTagPrefix + project, EnvTagPrefix + env}
}

// NewProjectBackupStack is the backup Action's entry for one LXC, given
// its mounts and its applications' backup.before commands.
func NewProjectBackupStack(project, env, host string, mounts []BackupMount, before []BackupBefore) ProjectBackupStack {
	s := ProjectBackupStack{
		Stack: ProjectBackupStackName(host), Host: host,
		Tags: ProjectBackupTags(project, env), Before: before,
	}
	for _, m := range mounts {
		s.Paths = append(s.Paths, m.Target)
		s.Excludes = append(s.Excludes, m.Excludes...)
	}
	return s
}

// ProjectBackupValue is the variable's value: the environment's Stacks,
// as JSON.
func ProjectBackupValue(stacks []ProjectBackupStack) (string, error) {
	data, err := json.Marshal(stacks)
	return string(data), err
}

// WriteProjectBackup writes the backup Stack folder of a project's LXC
// into the GitOps repo: restic waiting, the volumes mounted read-write -
// urbex restore writes them back through it.
func WriteProjectBackup(repoPath, host, project, env string, mounts []BackupMount) error {
	dir := filepath.Join(repoPath, filepath.FromSlash(ProjectBackupDir), host)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(projectBackupCompose(host, project, env, mounts)), 0o644)
}

// RemoveProjectBackup deletes the backup Stack folder of a project's LXC.
func RemoveProjectBackup(repoPath, host string) error {
	return os.RemoveAll(filepath.Join(repoPath, filepath.FromSlash(ProjectBackupDir), host))
}

func projectBackupCompose(host, project, env string, mounts []BackupMount) string {
	var b strings.Builder
	fmt.Fprintf(&b, `# Generated by urbex apply - do not edit: changes are overwritten.
# Deployed by Komodo as the Stack %s, on the LXC %s: the file layer
# of the backups for the project %s (%s) - ADR-0036 in urbforge/urbex.
#
# restic waits here; the backup Action (Komodo, every day) runs it in this
# container, through a Komodo terminal, after the dumps; urbex restore
# writes the volumes back through it. The repository, its password and
# the bucket's key come from Komodo's variables, through the Stack's
# environment (.env).
services:
  restic:
    image: %s
    labels:
      urbex.kind: "app"
      urbex.service: "backup"
      urbex.project: %q
      urbex.env: %q
    restart: unless-stopped
    environment:
      RESTIC_REPOSITORY: ${RESTIC_REPOSITORY:?}
      RESTIC_PASSWORD: ${RESTIC_PASSWORD:?}
      AWS_ACCESS_KEY_ID: ${AWS_ACCESS_KEY_ID:-}
      AWS_SECRET_ACCESS_KEY: ${AWS_SECRET_ACCESS_KEY:-}
      RESTIC_CACHE_DIR: /cache
    volumes:
`, ProjectBackupStackName(host), host, project, env, ResticImage, project, env)
	for _, m := range mounts {
		fmt.Fprintf(&b, "      - %s:%s\n", m.Source, m.Target)
	}
	b.WriteString(`      - ${URBEX_BACKUP_REPO:-restic-unused}:/repo
      - restic-cache:/cache
    entrypoint: ["/bin/sh", "-c", "trap 'exit 0' TERM; sleep infinity & wait"]

volumes:
  restic-cache:
  restic-unused:
`)
	return b.String()
}

// ProjectBackupStackConfig is the Komodo Stack of a project LXC's backup:
// its folder of the GitOps repo, on host, in the backup compose project,
// with the repository's variables in its environment (env, from
// BackupStackEnvironment).
func ProjectBackupStackConfig(host, environment string, internal Endpoints, org string) komodo.StackConfig {
	return komodo.StackConfig{
		ServerID:     host,
		GitProvider:  internal.Registry,
		GitAccount:   GiteaAdminUser,
		Repo:         org + "/" + GitOpsRepoName,
		Branch:       TrunkBranch,
		RunDirectory: ProjectBackupDir + "/" + host,
		ProjectName:  ProjectBackupProject,
		Environment:  environment,
	}
}
