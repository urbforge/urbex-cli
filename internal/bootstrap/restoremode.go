package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/urbforge/urbex-cli/internal/gitsync"
	"github.com/urbforge/urbex-cli/internal/materialize"
	"github.com/urbforge/urbex-cli/internal/restore"
)

// urbex bootstrap --restore: the full-loss drill's first step (ADR-0036
// point 7 in urbforge/urbex, urbforge/urbex-cli#123). On a new node, with
// the credentials of the lost platform already back in the workspace
// (from the copy next to the backups, before anything runs: the services
// are created with the same passwords and keys their restored data
// knows), bootstrap creates the platform as usual and, along the way:
//
//  1. once Forgejo and Komodo run, restores their data from the newest
//     backup run that has the forge's, Komodo's and Keycloak's - Komodo
//     Core stopped meanwhile;
//  2. makes the working copy the restored forge's GitOps repo, keeping
//     what describes the new platform (its Terraform state, inventory,
//     host keys);
//  3. sets up Komodo and deploys the platform's Stacks from that repo;
//  4. once Keycloak answers, restores its data from the same run.
//
// The environments come back after it: urbex apply, then urbex restore,
// for each.

// RestoreOptions is a bootstrap --restore.
type RestoreOptions struct {
	// At picks the newest backup run at or before it; zero is the newest.
	At time.Time
}

// restoreMarker, in the GitOps repo, says a bootstrap --restore began on
// a node with no platform: one that stopped half-way may run again over
// the LXCs it created, and nothing else may.
const restoreMarker = "state/restore-in-progress"

// errShareNotBound stops a bootstrap --restore until the share is bound.
var errShareNotBound = errors.New("the file layer can't reach the backups yet: once the share is bound as above, run 'urbex bootstrap --restore' again")

// ErrPlatformExists refuses bootstrap --restore over a platform.
var ErrPlatformExists = errors.New("a platform runs on this node already")

// restoreKeep are the GitOps repo's files that describe the new
// platform, kept over the restored repo's.
var restoreKeep = []string{
	"terraform/base/terraform.tfstate",
	"terraform/base/terraform.auto.tfvars.json",
	"ansible/inventory.yml",
	"state/known_hosts",
}

// checkRestore lets a bootstrap --restore start only on a node with no
// base service, or again after one that stopped half-way; it marks the
// restore as begun.
func (o *Orchestrator) checkRestore(gitopsRepoPath string, alreadyPresent []string) error {
	marker := filepath.Join(gitopsRepoPath, restoreMarker)
	if len(alreadyPresent) > 0 {
		if _, err := os.Stat(marker); err == nil {
			fmt.Fprintln(o.Out, "Resuming the bootstrap --restore begun on this node.")
			return nil
		}
		return fmt.Errorf("%w (%v): 'urbex bootstrap --restore' rebuilds a lost platform on a new node; to put the backups' data back into this one, run 'urbex restore platform'", ErrPlatformExists, alreadyPresent)
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte("urbex bootstrap --restore began "+time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
}

// restorePlatform restores services from the file layer: the newest run
// with every platform service, at or before the --restore's At, or the
// run picked before.
func (o *Orchestrator) restorePlatform(ctx context.Context, ansibleDir string, services []string) error {
	at := o.restoreRun.Time
	if at.IsZero() {
		at = o.restore.At
	}
	env := append(o.Credentials.Env("URBEX_BACKUP_PASSWORD", "URBEX_BACKUP_S3_ACCESS_KEY_ID", "URBEX_BACKUP_S3_SECRET_ACCESS_KEY",
		"URBEX_KOMODO_API_KEY", "URBEX_KOMODO_API_SECRET"),
		"URBEX_BACKUP_REPOSITORY="+BackupRepository(o.Config))
	r, err := restore.Platform(ctx, o.Runner, o.Out, restore.PlatformOptions{
		Services:    services,
		Require:     restore.PlatformServices,
		At:          at,
		Yes:         true,
		Hostname:    Hostname,
		AnsibleDir:  ansibleDir,
		Env:         env,
		ResticImage: ResticImage,
		Share:       BackupShareHostPath(o.Config),
		InBootstrap: true,
	})
	if err != nil {
		return err
	}
	o.restoreRun = r
	return nil
}

// adoptRestoredRepo makes the working copy the restored forge's GitOps
// repo, keeping the new platform's own files, and writes urbex's assets
// into it again.
func (o *Orchestrator) adoptRestoredRepo(ctx context.Context, clients Clients, gitopsRepoPath string) error {
	ep, err := EndpointsFor(o.Config)
	if err != nil {
		return err
	}
	keep := append([]string{restoreMarker}, restoreKeep...)
	adopt := clients.AdoptRepo
	if adopt == nil {
		adopt = gitsync.Adopt
	}
	if err := adopt(ctx, gitopsRepoPath, ep.RepoURL(o.Config.Git.Org, GitOpsRepoName), o.Credentials.ForgeToken, TrunkBranch, keep); err != nil {
		return fmt.Errorf("taking the restored forge's GitOps repo: %w", err)
	}
	if err := materialize.Assets(gitopsRepoPath); err != nil {
		return fmt.Errorf("materializing base-service assets: %w", err)
	}
	fmt.Fprintf(o.Out, "The working copy %s is the restored GitOps repo now, with the new platform's Terraform state.\n", gitopsRepoPath)
	return nil
}

// finishRestore removes the marker and says what comes next.
func (o *Orchestrator) finishRestore(gitopsRepoPath string) error {
	if err := os.Remove(filepath.Join(gitopsRepoPath, restoreMarker)); err != nil && !os.IsNotExist(err) {
		return err
	}
	fmt.Fprintf(o.Out, "Restored the platform from the backup run of %s.\n", o.restoreRun.Time.Local().Format("2006-01-02 15:04 MST"))
	envs := restoredEnvironments(gitopsRepoPath)
	if len(envs) == 0 {
		fmt.Fprintln(o.Out, "The restored GitOps repo has no environment.")
		return nil
	}
	fmt.Fprintln(o.Out, "Next, for each environment - in a clone of its project's repo, on the restored forge:")
	for _, e := range envs {
		fmt.Fprintf(o.Out, "  %-24s urbex apply %s, then urbex restore %s --yes\n", e[1]+" ("+e[0]+")", e[0], e[0])
	}
	return nil
}

// restoredEnvironments are the GitOps repo's environments, as
// [environment, project] pairs: environments/<env>/<project>.
func restoredEnvironments(gitopsRepoPath string) [][2]string {
	var envs [][2]string
	dirs, _ := os.ReadDir(filepath.Join(gitopsRepoPath, "environments"))
	for _, env := range dirs {
		if !env.IsDir() {
			continue
		}
		projects, _ := os.ReadDir(filepath.Join(gitopsRepoPath, "environments", env.Name()))
		for _, p := range projects {
			if p.IsDir() {
				envs = append(envs, [2]string{env.Name(), p.Name()})
			}
		}
	}
	sort.Slice(envs, func(i, j int) bool {
		if envs[i][1] != envs[j][1] {
			return envs[i][1] < envs[j][1]
		}
		return envs[i][0] < envs[j][0]
	})
	return envs
}
