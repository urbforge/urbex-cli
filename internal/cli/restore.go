package cli

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/provision"
	"github.com/urbforge/urbex-cli/internal/proxmoxapi"
	"github.com/urbforge/urbex-cli/internal/restore"
	"github.com/urbforge/urbex-cli/internal/runner"
)

func newRestoreCmd() *cobra.Command {
	var manifestPath, gitopsRepoPath, machine, from, at, storage, only, app string
	var yes bool

	cmd := &cobra.Command{
		Use:   "restore platform | restore <env> [--app <name>] | restore <env|platform> --machine <name> --from proxmox",
		Short: "Restore the platform's or an environment's data, or a whole machine from its Proxmox backup",
		Long: `urbex restore platform puts the forge's, Komodo's and Keycloak's data back
from the file layer of the backups (backups.files in urbex.platform.yaml),
into the running platform: the snapshots of the newest backup run, or the
newest at or before --at, that has each of them - so that they agree with
each other. --only restores some of them. Komodo Core is stopped
meanwhile; each service is stopped, its data replaced, and started again.
Whatever changed since the backup is lost, in the forge the GitOps repo's
newer commits too: run 'urbex bootstrap' afterwards to push them back from
the working copy.

urbex restore <env> puts an environment's data back from the file layer:
each application's named volumes, and each PostgreSQL's databases from
their dumps, as the newest backup run - or the newest at or before --at -
that has all their machines left them. --app restores one application (or
its group) only. The applications are stopped meanwhile, a PostgreSQL's
users with it, and started again; a PostgreSQL stays up, its databases
dropped and recreated from the dumps. Whatever changed since the backup
is lost.

urbex restore <env|platform> --machine <name> --from proxmox restores one
machine of the platform or of an environment of this project
from the Proxmox layer of the backups (backups.proxmox in
urbex.platform.yaml): its newest backup on backups.proxmox.storage, or the
newest at or before --at, restored onto the same VMID. The machine is
stopped, its disks and configuration are replaced by the backup's, and it
is started again if it was running. Whatever changed on it since the
backup is lost; the databases' dumps in it are as they were at the backup.

<name> is a platform service (gitea, komodo, technitium, keycloak,
observability, tunnel) for 'platform', or an application - or its group
(lxc:) - of urbex.yaml for an environment. Only the platform's pool's
machines are restored, with the Proxmox token of ~/.urbex/credentials.yaml.

Without --yes it only says which backup it would restore.

See docs/reference/cli.md in urbforge/urbex.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "platform" && machine == "" && (from == "" || from == "files") {
				if app != "" {
					return fmt.Errorf("--app is for an environment; the platform's services are --only")
				}
				return restorePlatformData(cmd, gitopsRepoPath, at, only, yes)
			}
			if machine == "" && (from == "" || from == "files") {
				if only != "" {
					return fmt.Errorf("--only is for 'urbex restore platform'; an environment's applications are --app")
				}
				return restoreProjectData(cmd, args[0], manifestPath, gitopsRepoPath, app, at, yes)
			}
			if app != "" {
				return fmt.Errorf("--app is for the file layer; a whole machine is --machine")
			}
			if only != "" {
				return fmt.Errorf("--only is for 'urbex restore platform', the file layer")
			}
			if from != "proxmox" {
				if machine == "" {
					return fmt.Errorf("--machine is required with --from %q; 'urbex restore platform' alone restores the platform's data from the file layer", from)
				}
				return fmt.Errorf("--from %q: a whole machine comes back from proxmox only", from)
			}
			if machine == "" {
				return fmt.Errorf("--machine is required: which machine to restore")
			}
			repoPath, err := resolveGitOpsRepoPath(gitopsRepoPath)
			if err != nil {
				return err
			}
			cfg, err := platform.LoadFile(filepath.Join(repoPath, "urbex.platform.yaml"))
			if err != nil {
				return fmt.Errorf("loading platform config: %w", err)
			}
			if storage == "" {
				storage = cfg.Backups.Proxmox.Storage
			}
			if storage == "" {
				return fmt.Errorf("no backups storage: backups.proxmox.storage isn't set in urbex.platform.yaml (or pass --storage)")
			}
			if cfg.Proxmox.Pool == "" {
				return fmt.Errorf("proxmox.pool isn't set in urbex.platform.yaml: urbex restores only the pool's machines")
			}
			hostname, err := restoreHostname(args[0], machine, manifestPath, cfg)
			if err != nil {
				return err
			}
			when, err := restore.ParseAt(at, time.Local)
			if err != nil {
				return err
			}
			creds, err := credentials.Load()
			if err != nil {
				return fmt.Errorf("loading credentials: %w", err)
			}
			pve := proxmoxapi.New(cfg.Proxmox.APIURL, creds.ProxmoxToken, cfg.Proxmox.Insecure)
			return restore.Machine(cmd.Context(), pve, cmd.OutOrStdout(), restore.Options{
				Hostname:    hostname,
				Pool:        cfg.Proxmox.Pool,
				Storage:     storage,
				DiskStorage: cfg.Proxmox.StoragePool,
				At:          when,
				Yes:         yes,
			})
		},
	}

	cmd.Flags().StringVar(&machine, "machine", "", "the machine to restore: a platform service, or an application (or its group) of urbex.yaml")
	cmd.Flags().StringVar(&from, "from", "", "the backups' layer: proxmox (a whole machine), or files (the platform's data, the default for 'restore platform')")
	cmd.Flags().StringVar(&at, "at", "", "restore the newest backup at or before this time (\"2026-11-25 06:00\", local time, or a date); default the newest")
	cmd.Flags().StringVar(&only, "only", "", "restore platform: only these services, comma-separated (gitea, komodo, keycloak)")
	cmd.Flags().StringVar(&app, "app", "", "restore <env>: only this application's data (or its group's)")
	cmd.Flags().StringVar(&storage, "storage", "", "the Proxmox storage holding the backups (default backups.proxmox.storage)")
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm: replace the data or the machine with the backup's")
	cmd.Flags().StringVar(&manifestPath, "file", "urbex.yaml", "path to the app manifest (for an environment)")
	cmd.Flags().StringVar(&gitopsRepoPath, "gitops-repo", "", "local working directory of the GitOps repo (or set URBEX_GITOPS_REPO)")
	return cmd
}

// restoreHostname resolves --machine to the machine's name on Proxmox:
// urbex-<service> for the platform, the project's machine for an
// environment.
func restoreHostname(target, machine, manifestPath string, cfg *platform.Config) (string, error) {
	if target == "platform" {
		var names []string
		for _, s := range bootstrap.BaseServicesFor(cfg) {
			if s.Name == machine || bootstrap.Hostname(s.Name) == machine {
				return bootstrap.Hostname(s.Name), nil
			}
			names = append(names, s.Name)
		}
		return "", fmt.Errorf("the platform has no machine %q: one of %s", machine, strings.Join(names, ", "))
	}
	m, _, err := manifest.LoadTyped(manifestPath)
	if err != nil || m == nil {
		return "", fmt.Errorf("loading %s (an environment's machines are its applications): %v", manifestPath, err)
	}
	if !slices.Contains(m.EnvironmentList(), target) {
		return "", fmt.Errorf("%s has no environment %q: one of %s, or platform", m.Project, target, strings.Join(m.EnvironmentList(), ", "))
	}
	var names []string
	for _, svc := range m.Services {
		host := provision.MachineHostname(m.Project, svc, target)
		if svc.Group() == machine || svc.Name == machine || host == machine {
			return host, nil
		}
		if !slices.Contains(names, svc.Group()) {
			names = append(names, svc.Group())
		}
	}
	return "", fmt.Errorf("%s has no machine %q in %s: one of %s", m.Project, machine, target, strings.Join(names, ", "))
}

// restorePlatformData is urbex restore platform: the platform's data from
// the file layer.
func restorePlatformData(cmd *cobra.Command, gitopsRepoPath, at, only string, yes bool) error {
	services, err := restore.ParseOnly(only)
	if err != nil {
		return err
	}
	when, err := restore.ParseAt(at, time.Local)
	if err != nil {
		return err
	}
	repoPath, err := resolveGitOpsRepoPath(gitopsRepoPath)
	if err != nil {
		return err
	}
	cfg, err := platform.LoadFile(filepath.Join(repoPath, "urbex.platform.yaml"))
	if err != nil {
		return fmt.Errorf("loading platform config: %w", err)
	}
	f := cfg.Backups.Files
	if !f.Enabled() {
		return fmt.Errorf("no file layer: backups.files.target isn't set in urbex.platform.yaml, so there is nothing to restore the platform's data from (a whole machine: --machine <name> --from proxmox)")
	}
	creds, err := credentials.Load()
	if err != nil {
		return fmt.Errorf("loading credentials: %w", err)
	}
	if creds.BackupPassword == "" {
		return fmt.Errorf("the credentials have no backupPassword: without it the backups can't be read - store the one you kept with 'urbex-op set backupPassword'")
	}
	if f.S3() && (creds.BackupS3AccessKeyID == "" || creds.BackupS3SecretAccessKey == "") {
		return bootstrap.ErrNoBackupS3Key
	}
	ansibleDir, err := bootstrap.PrepareAnsible(cfg, repoPath)
	if err != nil {
		return err
	}
	// Komodo's API key: the playbook waits for Core to know the platform
	// Stacks' state after restarting it (urbforge/urbex-cli#188).
	env := append(creds.Env("URBEX_BACKUP_PASSWORD", "URBEX_BACKUP_S3_ACCESS_KEY_ID", "URBEX_BACKUP_S3_SECRET_ACCESS_KEY",
		"URBEX_KOMODO_API_KEY", "URBEX_KOMODO_API_SECRET"),
		"URBEX_BACKUP_REPOSITORY="+bootstrap.BackupRepository(cfg))
	_, err = restore.Platform(cmd.Context(), runner.ExecRunner{Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()}, cmd.OutOrStdout(), restore.PlatformOptions{
		Services:       services,
		At:             when,
		Yes:            yes,
		Hostname:       bootstrap.Hostname,
		AnsibleDir:     ansibleDir,
		Env:            env,
		ResticImage:    bootstrap.ResticImage,
		Share:          bootstrap.BackupShareHostPath(cfg),
		GitOpsRepoPath: repoPath,
	})
	return err
}
