package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/komodo"
	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/restore"
	"github.com/urbforge/urbex-cli/internal/rollout"
)

// restoreShellTimeout bounds one command of a project's restore: a
// volume's restic restore, a database's pg_restore.
const restoreShellTimeout = 6 * time.Hour

// restoreProjectData is urbex restore <env>: an environment's data from
// the file layer (urbforge/urbex-cli#123).
func restoreProjectData(cmd *cobra.Command, env, manifestPath, gitopsRepoPath, app, at string, yes bool) error {
	when, err := restore.ParseAt(at, time.Local)
	if err != nil {
		return err
	}
	m, _, err := manifest.LoadTyped(manifestPath)
	if err != nil || m == nil {
		return fmt.Errorf("loading %s (an environment's data is its applications'): %v", manifestPath, err)
	}
	if !slices.Contains(m.EnvironmentList(), env) {
		return fmt.Errorf("%s has no environment %q: one of %s, or platform", m.Project, env, strings.Join(m.EnvironmentList(), ", "))
	}
	repoPath, err := resolveGitOpsRepoPath(gitopsRepoPath)
	if err != nil {
		return err
	}
	cfg, err := platform.LoadFile(filepath.Join(repoPath, "urbex.platform.yaml"))
	if err != nil {
		return fmt.Errorf("loading platform config: %w", err)
	}
	if !cfg.Backups.Files.Enabled() {
		return fmt.Errorf("no file layer: backups.files.target isn't set in urbex.platform.yaml, so there is nothing to restore %s's data from (a whole machine: --machine <name> --from proxmox)", env)
	}
	creds, err := credentials.Load()
	if err != nil {
		return fmt.Errorf("loading credentials: %w", err)
	}
	ep, err := bootstrap.EndpointsFor(cfg)
	if err != nil {
		return err
	}
	k := komodo.New(ep.KomodoURL, creds.KomodoAPIKey, creds.KomodoAPISecret)
	value, ok, err := k.Variable(cmd.Context(), bootstrap.ProjectBackupVariable(m.Project, env))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s has no backup Stacks: 'urbex apply %s' sets them up once the file layer is on (and its share bound)", env, env)
	}
	var stacks []bootstrap.ProjectBackupStack
	if err := json.Unmarshal([]byte(value), &stacks); err != nil {
		return fmt.Errorf("reading %s: %w - run 'urbex apply %s'", bootstrap.ProjectBackupVariable(m.Project, env), err, env)
	}
	apps, err := ProjectRestoreApps(m, env, app, stacks)
	if err != nil {
		return err
	}
	return restore.Project(cmd.Context(), komodoRestore{k}, cmd.OutOrStdout(), restore.ProjectOptions{
		Project: m.Project, Env: env, Apps: apps, At: when, Yes: yes,
	})
}

// ProjectRestoreApps are the applications of env whose data a restore
// puts back - all those with a backup Stack on their machine, or app
// alone (an application, or its group) - with what each needs.
func ProjectRestoreApps(m *manifest.Manifest, env, app string, stacks []bootstrap.ProjectBackupStack) ([]restore.ProjectApp, error) {
	backedUp := map[string]string{}
	for _, s := range stacks {
		backedUp[s.Host] = s.Stack
	}
	var apps []restore.ProjectApp
	var names []string
	found := false
	for _, svc := range m.Services {
		mounts := bootstrap.ProjectBackupMounts([]manifest.Service{svc})
		if svc.IsWeb() || len(mounts) == 0 {
			continue
		}
		names = append(names, svc.Name)
		if app != "" && svc.Name != app && svc.Group() != app {
			continue
		}
		found = true
		host := rollout.MachineName(m.Project, svc, env)
		stack, ok := backedUp[host]
		if !ok {
			if app != "" {
				return nil, fmt.Errorf("%s has no backup Stack on %s yet: run 'urbex apply %s' (with a share target, once the share is bound into it)", svc.Name, host, env)
			}
			continue
		}
		a := restore.ProjectApp{
			Name: svc.Name, Stack: rollout.ResourceName(m.Project, svc.Name, env),
			Host: host, BackupStack: stack, Postgres: svc.Provides == manifest.InterfacePostgres,
		}
		for _, mt := range mounts {
			a.Paths = append(a.Paths, mt.Target)
		}
		if a.Postgres {
			for _, other := range m.Services {
				if slices.Contains(other.Uses, svc.Name) {
					a.Users = append(a.Users, rollout.ResourceName(m.Project, other.Name, env))
				}
			}
		}
		apps = append(apps, a)
	}
	if app != "" && !found {
		return nil, fmt.Errorf("%s has no application %q with named volumes the backups copy: one of %s", m.Project, app, strings.Join(names, ", "))
	}
	if len(apps) == 0 {
		return nil, fmt.Errorf("%s has no data in the backups: no application with named volumes has a backup Stack - run 'urbex apply %s'", env, env)
	}
	return apps, nil
}

// komodoRestore is Komodo as a project's restore uses it.
type komodoRestore struct{ c *komodo.Client }

func (k komodoRestore) Shell(stack, service string) restore.Shell {
	return k.c.Shell(stack, service, "urbex-restore").WithTimeout(restoreShellTimeout)
}
func (k komodoRestore) StopStack(ctx context.Context, name string) error {
	return k.c.StopStack(ctx, name)
}
func (k komodoRestore) StartStack(ctx context.Context, name string) error {
	return k.c.StartStack(ctx, name)
}
