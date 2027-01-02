package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/gitsync"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/progress"
	"github.com/urbforge/urbex-cli/internal/proxmoxapi"
	"github.com/urbforge/urbex-cli/internal/restore"
)

func newBootstrapCmd() *cobra.Command {
	var gitopsRepoPath string
	var dryRun bool
	var events eventsFlag
	var restoreFlags bootstrapRestoreFlags

	cmd := &cobra.Command{
		Use:   "bootstrap",
		Short: "Provision the base platform services on a fresh Proxmox server",
		Long: bootstrapDeprecation.help(`Provisions the base-service LXCs (Gitea, Komodo, Technitium, Keycloak,
observability) on Proxmox via Terraform + Ansible, into the given GitOps
repo working directory.

If urbex.platform.yaml does not exist yet in that directory, bootstrap
scaffolds a starter one to be edited before running again.

Then it sets up the platform: generates admin passwords (stored in
~/.urbex/credentials.yaml, never in the GitOps repo); mints a Technitium
API token, creates the internal DNS zone (<name>.<domain>, every LXC's
resolver, forwarding other names) with a name per platform service, and
moves a zone left by an older urbex named after the whole domain;
creates a Gitea API token, the org and its "gitops" repo;
a Komodo API key, the onboarding key project LXCs join Komodo with,
Komodo's Gitea git and registry accounts and the variables its scripts
use; the Komodo Action that builds main and releases, and the Procedure
that deploys the GitOps repo on every push and every 15 minutes;
.sops.yaml; and pushes the GitOps repo to Gitea. Safe to re-run:
existing secrets and tokens are kept.

With --restore it rebuilds a lost platform from the file layer of its
backups, on a new node (the full-loss drill, ADR-0036): the lost
platform's credentials first - from urbex.credentials.age in the --config
folder, the copy bootstrap keeps next to the backups, decrypted with the
age key; the main Proxmox and Cloudflare tokens stay the new ones - and
its urbex.platform.yaml when the GitOps repo has none yet. Then the
platform is created as usual, with the forge's and Komodo's data restored
once they run, the GitOps repo taken from the restored forge, and
Keycloak's data restored once it answers - all from the newest backup run
(at or before --at). Then urbex apply and urbex restore each environment.

With --config alone, the platform's machines are back whole - restored
from a PBS onto their VMIDs - and only the workspace is new: the
credentials come back from the copy, the GitOps repo from the restored
forge, and bootstrap runs as usual over the machines.

See docs/reference/cli.md in urbforge/urbex.`),
		RunE: func(cmd *cobra.Command, args []string) error {
			bootstrapDeprecation.warn(cmd)
			repoPath, err := resolveGitOpsRepoPath(gitopsRepoPath)
			if err != nil {
				return err
			}
			ev, err := events.begin(cmd, "bootstrap")
			if err != nil {
				return err
			}
			err = runBootstrap(cmd, repoPath, dryRun, restoreFlags, ev)
			ev.close(err)
			return err
		},
	}
	events.Register(cmd)

	cmd.Flags().StringVar(&gitopsRepoPath, "gitops-repo", "", "local working directory of the GitOps repo (or set URBEX_GITOPS_REPO)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "materialize assets and report the plan without running terraform/ansible-playbook")
	cmd.Flags().BoolVar(&restoreFlags.restore, "restore", false, "rebuild a lost platform from its backups, on a new node")
	cmd.Flags().StringVar(&restoreFlags.config, "config", "", "with --restore: the folder with the copy kept next to the backups (urbex.credentials.age, urbex.platform.yaml)")
	cmd.Flags().StringVar(&restoreFlags.at, "at", "", `with --restore: the newest backup run at or before this time ("2026-11-25 06:00", local time, or a date); default the newest`)

	return cmd
}

// bootstrapRestoreFlags are bootstrap --restore's.
type bootstrapRestoreFlags struct {
	restore    bool
	config, at string
}

func runBootstrap(cmd *cobra.Command, gitopsRepoPath string, dryRun bool, rf bootstrapRestoreFlags, ev *eventsMode) error {
	out := cmd.OutOrStdout()

	if err := os.MkdirAll(gitopsRepoPath, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", gitopsRepoPath, err)
	}

	configPath := gitopsRepoPath + "/urbex.platform.yaml"

	var restoreOpts *bootstrap.RestoreOptions
	if rf.restore {
		at, err := restore.ParseAt(rf.at, time.Local)
		if err != nil {
			return err
		}
		restoreOpts = &bootstrap.RestoreOptions{At: at}
		if err := prepareRestore(out, configPath, rf.config); err != nil {
			return err
		}
	} else if rf.at != "" {
		return fmt.Errorf("--at goes with --restore")
	} else if rf.config != "" {
		if err := prepareFromCopy(cmd.Context(), out, gitopsRepoPath, configPath, rf.config); err != nil {
			return err
		}
	}

	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		if err := platform.WriteTemplate(configPath); err != nil {
			return fmt.Errorf("scaffolding %s: %w", configPath, err)
		}
		fmt.Fprintf(out, "Created %s.\n", configPath)
		fmt.Fprintln(out, "Edit it with your Proxmox/domain details, then run 'urbex bootstrap' again.")
		return nil
	} else if err != nil {
		return fmt.Errorf("checking %s: %w", configPath, err)
	}

	cfg, err := platform.LoadFile(configPath)
	if err != nil {
		return fmt.Errorf("loading %s: %w", configPath, err)
	}
	if errs := cfg.Validate(); len(errs) > 0 {
		fmt.Fprintf(out, "%s is invalid (%d error(s)):\n", configPath, len(errs))
		for _, e := range errs {
			fmt.Fprintf(out, "  - %s\n", e)
		}
		return fmt.Errorf("%s failed validation", configPath)
	}

	creds, err := credentials.Load()
	if err != nil {
		return fmt.Errorf("loading credentials: %w", err)
	}
	if missing := creds.MissingForProvisioning(); len(missing) > 0 {
		fmt.Fprintln(out, "Missing required credentials:")
		for _, m := range missing {
			fmt.Fprintf(out, "  - %s\n", m)
		}
		return fmt.Errorf("missing required credentials")
	}
	if cfg.Backups.Proxmox.Enabled() && creds.ProxmoxBackupToken == "" {
		return bootstrap.ErrNoBackupToken
	}

	proxmoxClient := proxmoxapi.New(cfg.Proxmox.APIURL, creds.ProxmoxToken, cfg.Proxmox.Insecure)

	var tracker *progress.Tracker
	if !dryRun {
		tracker = startProgress(cmd, "bootstrap", "urbex bootstrap", bootstrap.Phases(cfg), ev)
	}
	orchestrator := &bootstrap.Orchestrator{
		Config:      cfg,
		Credentials: creds,
		Proxmox:     proxmoxClient,
		// Ansible's play headers move the progress on.
		Runner:   bootstrap.ExecRunner{Stdout: tracker.Watch(out), Stderr: cmd.ErrOrStderr()},
		Out:      out,
		Progress: tracker,
	}

	err = orchestrator.Run(cmd.Context(), bootstrap.Options{
		GitOpsRepoPath: gitopsRepoPath,
		DryRun:         dryRun,
		Restore:        restoreOpts,
	})
	tracker.Finish(err)
	return err
}

// prepareRestore puts the lost platform's credentials back into the
// workspace, from the copy in configDir, and its urbex.platform.yaml
// when the GitOps repo has none - before anything runs, so that the new
// platform's services get the passwords their restored data knows.
// Without configDir, the credentials must be back already.
func prepareRestore(out io.Writer, configPath, configDir string) error {
	creds, err := credentials.Load()
	if err != nil {
		return fmt.Errorf("loading credentials: %w", err)
	}
	if configDir == "" {
		if creds.ForgeAdminPassword == "" || creds.KomodoAPIKey == "" {
			return fmt.Errorf("the credentials aren't the lost platform's (no forgeAdminPassword, komodoApiKey): give --config the folder with %s, the copy kept next to the backups", bootstrap.CredentialsCopyName)
		}
		if _, err := os.Stat(configPath); err != nil {
			return fmt.Errorf("no %s: write one for the new node, as the lost platform had it (its backups.files.target first), or give --config the folder with the copy kept next to the backups", configPath)
		}
		return nil
	}
	if err := restoreCredentialsCopy(out, creds, configDir); err != nil {
		return err
	}
	return takeConfigCopy(out, configPath, configDir)
}

// restoreCredentialsCopy puts the lost platform's credentials back into
// the workspace, from the copy in configDir, decrypted with the age key.
func restoreCredentialsCopy(out io.Writer, creds *credentials.Credentials, configDir string) error {
	if creds.AgeKey == "" {
		return fmt.Errorf("no age key: store the one you kept (URBEX_AGE_KEY, or 'urbex-op set ageKey') - it decrypts %s", bootstrap.CredentialsCopyName)
	}
	data, err := os.ReadFile(filepath.Join(configDir, bootstrap.CredentialsCopyName))
	if err != nil {
		return fmt.Errorf("reading the credentials' copy: %w", err)
	}
	copy, err := bootstrap.DecryptCredentialsCopy(data, creds.AgeKey)
	if err != nil {
		return err
	}
	if err := creds.RestoreFrom(copy); err != nil {
		return fmt.Errorf("writing the restored credentials: %w", err)
	}
	path, _ := credentials.DefaultPath()
	fmt.Fprintf(out, "Restored the lost platform's credentials into %s (the Proxmox and Cloudflare tokens are yours).\n", credentials.HostPath(path))
	return nil
}

// takeConfigCopy writes the copy's urbex.platform.yaml into the GitOps
// repo when it has none, with the workspace's SSH key.
func takeConfigCopy(out io.Writer, configPath, configDir string) error {
	config, err := os.ReadFile(filepath.Join(configDir, bootstrap.ConfigCopyName))
	if os.IsNotExist(err) {
		if _, err := os.Stat(configPath); err != nil {
			return fmt.Errorf("no %s in %s nor in the GitOps repo: write one for the new node, as the lost platform had it", bootstrap.ConfigCopyName, configDir)
		}
		return nil
	}
	if err != nil {
		return err
	}
	current, err := os.ReadFile(configPath)
	switch {
	case os.IsNotExist(err):
		config, replaced := withWorkspaceSSHKey(config)
		if err := os.WriteFile(configPath, config, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "Took urbex.platform.yaml from %s: check its proxmox section if the new node isn't the lost one.\n", configDir)
		if replaced {
			fmt.Fprintln(out, "Its proxmox.sshPublicKey is this workspace's now (home/.ssh/urbex.pub): the lost one went with the old workspace.")
		}
	case err != nil:
		return err
	case !bytes.Equal(current, config):
		fmt.Fprintf(out, "Kept the GitOps repo's urbex.platform.yaml, which differs from the copy in %s.\n", configDir)
	}
	return nil
}

// prepareFromCopy is bootstrap --config without --restore: the
// platform's machines are back whole (restored from a PBS, onto their
// VMIDs) but the workspace is new. It puts the platform's credentials
// back from the copy in configDir, takes the GitOps repo from the
// restored forge when the working copy has none, and sets the
// workspace's SSH key in its urbex.platform.yaml; bootstrap then runs as
// usual over the machines.
func prepareFromCopy(ctx context.Context, out io.Writer, gitopsRepoPath, configPath, configDir string) error {
	creds, err := credentials.Load()
	if err != nil {
		return fmt.Errorf("loading credentials: %w", err)
	}
	if err := restoreCredentialsCopy(out, creds, configDir); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(gitopsRepoPath, ".git")); os.IsNotExist(err) {
		cfg, err := platform.LoadFile(filepath.Join(configDir, bootstrap.ConfigCopyName))
		if err != nil {
			return fmt.Errorf("the copy's %s: %w", bootstrap.ConfigCopyName, err)
		}
		ep, err := bootstrap.EndpointsFor(cfg)
		if err != nil {
			return err
		}
		url := ep.RepoURL(cfg.Git.Org, bootstrap.GitOpsRepoName)
		if err := gitsync.Clone(ctx, gitopsRepoPath, url, creds.ForgeToken, bootstrap.TrunkBranch); err != nil {
			return fmt.Errorf("taking the GitOps repo from the forge, %s - are the platform's machines restored and running? (to rebuild them from the file layer instead: 'urbex bootstrap --restore --config %s'): %w", url, configDir, err)
		}
		fmt.Fprintf(out, "Took the GitOps repo from the restored forge, %s.\n", url)
	}
	if err := takeConfigCopy(out, configPath, configDir); err != nil {
		return err
	}
	current, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	if config, replaced := withWorkspaceSSHKey(current); replaced {
		if err := os.WriteFile(configPath, config, 0o644); err != nil {
			return err
		}
		fmt.Fprintln(out, "Set proxmox.sshPublicKey to this workspace's key (home/.ssh/urbex.pub): the restored machines must accept it - pct restore keeps their old authorized_keys, so add it to each, as root on the node: pct exec <vmid> -- sh -c 'cat >> /root/.ssh/authorized_keys' < urbex.pub (see the cookbook).")
	}
	return nil
}

var sshPublicKeyLine = regexp.MustCompile(`(?m)^(\s*sshPublicKey:\s*).*$`)

// withWorkspaceSSHKey sets proxmox.sshPublicKey in a restored
// urbex.platform.yaml to the workspace's key (~/.ssh/urbex.pub), the one
// Ansible reaches the new LXCs with, when there is one and it differs.
func withWorkspaceSSHKey(config []byte) ([]byte, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return config, false
	}
	pub, err := os.ReadFile(filepath.Join(home, ".ssh", "urbex.pub"))
	key := strings.TrimSpace(string(pub))
	if err != nil || key == "" || bytes.Contains(config, []byte(key)) || !sshPublicKeyLine.Match(config) {
		return config, false
	}
	return sshPublicKeyLine.ReplaceAll(config, []byte("${1}"+strconv.Quote(key))), true
}
