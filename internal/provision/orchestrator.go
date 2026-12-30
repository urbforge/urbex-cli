// Package provision implements urbex plan/apply/deploy/promote/destroy
// for one project: given a validated urbex.yaml and an environment, it
// allocates a VMID/IP for each declared service's LXC (one per service
// per environment, see docs/decisions/0009-one-lxc-per-service-per-env.md
// in urbforge/urbex), runs Terraform and Ansible (Docker + Komodo
// Periphery), and maintains the project's Builds and the environment's
// folder and Stacks (internal/rollout, internal/envrepo).
//
// What an environment runs is decided by the GitOps repo alone: deploy
// and promote only change version files there and push; Komodo does the
// rest. See docs/decisions/0020-trunk-releases-gitops-environments.md.
package provision

import (
	"context"
	"fmt"
	"github.com/urbforge/urbex-cli/internal/knownhosts"
	"github.com/urbforge/urbex-cli/internal/links"
	"github.com/urbforge/urbex-cli/internal/progress"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/urbforge/urbex-cli/internal/allocation"
	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/envrepo"
	"github.com/urbforge/urbex-cli/internal/forge"
	"github.com/urbforge/urbex-cli/internal/imageref"
	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/materialize"
	"github.com/urbforge/urbex-cli/internal/netalloc"
	"github.com/urbforge/urbex-cli/internal/pgadmin"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/rollout"
	"github.com/urbforge/urbex-cli/internal/runner"
	"github.com/urbforge/urbex-cli/internal/semver"
)

// ValidEnvs are the only environments urbex provisions in v1 - see
// docs/decisions/0009-one-lxc-per-service-per-env.md in urbforge/urbex.
var ValidEnvs = map[string]bool{"staging": true, "prod": true}

// Rollouter maintains a project's Builds and an environment's Stacks on
// Komodo, and reports what they run - see internal/rollout.
type Rollouter interface {
	SetupProject(ctx context.Context, project string, services []manifest.Service) error
	SetupEnv(ctx context.Context, t rollout.Target, repo envrepo.Repo) error
	WriteEnv(t rollout.Target, repo envrepo.Repo) error
	Deploy(ctx context.Context, t rollout.Target) error
	DeployTelemetry(ctx context.Context, t rollout.Target) error
	DeployBackups(ctx context.Context, t rollout.Target) error
	Reconcile(ctx context.Context) error
	PauseGitOps(ctx context.Context) (resume func(), err error)
	BuildMain(ctx context.Context, project string) error
	Releases(ctx context.Context, project string) ([]forge.Tag, error)
	MissingImages(ctx context.Context, project string, services []manifest.Service, version string) ([]string, error)
	WaitDeployed(ctx context.Context, t rollout.Target, repo envrepo.Repo) ([]rollout.Deployed, error)
	RemoveEnv(ctx context.Context, t rollout.Target) error
	RemoveServices(ctx context.Context, project, env string, services []string, staying map[string]bool) error
	Machines(ctx context.Context, project, env string, services []string) (map[string]string, error)
	TakeDownMoved(ctx context.Context, project, env, service string) error
	RemoveHosts(ctx context.Context, hosts []string, repo envrepo.Repo) error
	RemoveBuilds(ctx context.Context, project string, services []string) error
	RemoveServers(ctx context.Context, t rollout.Target) error
	RemoveProject(ctx context.Context, project string, services []manifest.Service) error
	Shell(project, env, service string) pgadmin.Shell
}

// ImageResolver resolves a published image's tag to the digest it points
// to now - see internal/imageref.
type ImageResolver interface {
	Resolve(ctx context.Context, image, tag string) (string, error)
}

// Orchestrator runs the plan/apply provisioning flow for one project+env.
type Orchestrator struct {
	Manifest    *manifest.Manifest
	Config      *platform.Config
	Credentials *credentials.Credentials
	Runner      runner.CommandRunner
	// Proxmox, if set, lets plan/apply/destroy drop LXCs deleted outside
	// Terraform from its state (see forgetVanished).
	Proxmox ContainerLister
	// Volumes gives the applications' LXCs their volumes and checks their
	// shares; required when the manifest declares any.
	Volumes VolumeAPI
	// Keycloak keeps the project's realm and its frontends' clients; nil
	// skips it. KeycloakURL is Keycloak's LAN address.
	Keycloak    KeycloakAPI
	KeycloakURL string
	// KeycloakInternalURL is Keycloak by internal DNS name: where the
	// services fetch its signing keys (ADR-0027).
	KeycloakInternalURL string
	// Secrets encrypts the staging test users' passwords; nil means sops
	// with the platform's age key.
	Secrets SecretStore
	// Cloudflare publishes public services (manifest public: true) when
	// the platform has Cloudflare configured; nil disables publishing.
	Cloudflare CloudflareAPI
	// QuickTunnel looks up a public service's Cloudflare Quick Tunnel
	// hostname (cloudflare.quickTunnel, ADR-0025); nil disables it, same
	// as Cloudflare disables the named tunnel.
	QuickTunnel QuickTunnelLookup
	// Technitium gives the environment's services internal DNS records
	// (ADR-0027), unconditionally - unlike Cloudflare, nil just means it
	// wasn't wired up (no credentials yet), not that it is disabled.
	Technitium TechnitiumAPI
	Out        io.Writer
	// Rollout drives Komodo; Plan only asks it where the services run.
	Rollout Rollouter
	// Images pins the applications from published images to a digest;
	// required by apply and deploy when the manifest has any.
	Images ImageResolver
	// SyncGitOps commits and pushes the GitOps repo to Gitea after a
	// change - which is also what makes Komodo deploy; nil skips it.
	SyncGitOps func(ctx context.Context, gitopsRepoPath, message string) error
	// RefreshGitOps brings the local GitOps repo up to date with Gitea,
	// where Komodo also commits (an environment following main); nil
	// skips it.
	RefreshGitOps func(ctx context.Context, gitopsRepoPath string) error

	// cloneVMID is the template the environment's new LXCs are cloned
	// from, or 0 (see templateVMID); vmCloneVMID the one its VMs are, or
	// 0 when no application runs in a VM (see vmTemplateVMID).
	cloneVMID   int
	vmCloneVMID int
	// kept are the machines whose disk stays larger than urbex.yaml asks
	// (see keptDisks).
	kept []keptDisk
	// buildVMTemplate lets prepare build the VM template when an
	// application needs it and it is missing or outdated: apply does,
	// plan doesn't.
	buildVMTemplate bool
	// skipped are the applications apply leaves out of Komodo because
	// what they keep isn't mounted yet, or they use one that is left out.
	skipped map[string]bool
	// backupShareWaiting are, by LXC, the operator's pct set commands
	// that bind the backups' share into the LXCs with data that don't
	// have it yet (mountVolumes): no backup Stack on them until then.
	backupShareWaiting map[string]string
	// linkPlan is what linkedTarget worked out: the applications'
	// generated variables, their passwords among them.
	linkPlan links.Plan
	// databasesDone says the applications' roles and schemas are made
	// already in this command.
	databasesDone bool
	// Progress records apply's phases for 'urbex status --progress'; nil
	// records nothing.
	Progress *progress.Tracker
}

// Options controls a single run.
type Options struct {
	Env string
	// Version is what Deploy sets the environment to: a release
	// ("1.4.2") or a commit of main ("a1b2c3d").
	Version string
	// FollowMain makes Deploy set the environment to follow main instead.
	FollowMain bool
	// App, Update and AllowMajor are for the applications from published
	// images: Deploy acts on App (all of them if "") - Update resolves
	// the manifest's tag again, Version sets another tag - and refuses a
	// new major version of an application with volumes without
	// AllowMajor.
	App        string
	Update     bool
	AllowMajor bool
	// DeleteData lets Destroy delete the environment's named volumes,
	// with their machines, and Apply delete those of an application removed
	// from urbex.yaml, with its machine.
	DeleteData bool
	// GitOpsRepoPath is the local working directory of the GitOps repo,
	// already bootstrapped (see internal/bootstrap).
	GitOpsRepoPath string
}

// Plan materializes assets and runs `terraform plan`, without applying
// anything or running Ansible.
func (o *Orchestrator) Plan(ctx context.Context, opts Options) error {
	// The ledger is shared: allocate from what Gitea has, not from a stale
	// copy.
	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	tfDir, err := o.prepare(ctx, opts)
	if err != nil {
		return err
	}

	env := tfEnv(o.Credentials)
	if err := o.Runner.Run(ctx, runner.Command{Dir: tfDir, Name: "terraform", Args: []string{"init"}, Env: env}); err != nil {
		return fmt.Errorf("terraform init: %w", err)
	}
	if err := o.forgetVanished(ctx, tfDir, env); err != nil {
		return err
	}
	if err := o.Runner.Run(ctx, runner.Command{Dir: tfDir, Name: "terraform", Args: []string{"plan"}, Env: env}); err != nil {
		return fmt.Errorf("terraform plan: %w", err)
	}
	o.printKeptDisks()
	changes, err := o.envChanges(ctx, opts.Env, envrepo.Repo{Path: opts.GitOpsRepoPath})
	if err != nil {
		return err
	}
	o.printEnvChanges(opts.Env, changes, true)
	ledger, err := o.loadLedger(opts)
	if err != nil {
		return err
	}
	existing, err := o.existingContainers(ctx)
	if err != nil {
		return err
	}
	allocations, _ := o.lookupAllocations(ledger, opts.Env)
	removed, err := o.removedServices(ctx, opts.Env, envrepo.Repo{Path: opts.GitOpsRepoPath}, allocations, existing)
	if err != nil {
		return err
	}
	o.printRemoved(opts.Env, removed, true, false)
	o.printMoves(ctx, opts.Env)
	return nil
}

// Apply materializes assets, runs `terraform apply`, installs Docker and
// Komodo Periphery on the resulting LXCs, makes the project releasable
// (repo, Builds, release webhook) and the environment deployable (its
// folder in the GitOps repo, its Stacks). If the environment already has
// a version set, it waits for Komodo to run it; a new environment stays
// empty until `urbex deploy` gives it one.
func (o *Orchestrator) Apply(ctx context.Context, opts Options) (err error) {
	o.Progress.Begin(PhasePrepare)
	o.buildVMTemplate = true
	tfDir, err := o.prepare(ctx, opts)
	if err != nil {
		return err
	}
	if err := o.checkPlatform(); err != nil {
		return err
	}

	env := tfEnv(o.Credentials)
	o.Progress.Begin(PhaseLXCs)
	if err := o.Runner.Run(ctx, runner.Command{Dir: tfDir, Name: "terraform", Args: []string{"init"}, Env: env}); err != nil {
		return fmt.Errorf("terraform init: %w", err)
	}
	// What the state holds now, vanished machines included: those that
	// leave it and urbex.yaml no longer declares free their addresses.
	before, err := stateHostnames(tfDir)
	if err != nil {
		return fmt.Errorf("reading terraform state: %w", err)
	}
	if err := o.forgetVanished(ctx, tfDir, env); err != nil {
		return err
	}
	existed, err := o.existingContainers(ctx)
	if err != nil {
		return err
	}
	ledger, err := o.loadLedger(opts)
	if err != nil {
		return err
	}
	allocations, _ := o.lookupAllocations(ledger, opts.Env)
	volumes, err := o.namedVolumes(ctx, opts.Env, o.Manifest.Services, allocations, existed)
	if err != nil {
		return err
	}
	machines, err := o.machines(ctx, opts.Env)
	if err != nil {
		return err
	}
	if err := o.refuseMovedVolumes(ctx, opts.Env, machines, allocations, existed, opts.DeleteData); err != nil {
		return err
	}
	repo := envrepo.Repo{Path: opts.GitOpsRepoPath}
	removed, err := o.removedServices(ctx, opts.Env, repo, allocations, existed)
	if err != nil {
		return err
	}
	if err := refuseRemovedVolumes(opts.Env, removed, opts.DeleteData); err != nil {
		return err
	}
	if err := o.refuseReplacingVolumes(ctx, tfDir, env, opts.Env, volumes, opts.DeleteData); err != nil {
		return err
	}
	// Before Terraform: a group's machine shrinks once the application is
	// down, and one that goes can still stop its containers.
	o.printRemoved(opts.Env, removed, false, opts.DeleteData)
	staying := map[string]bool{}
	for hostname, entry := range allocations {
		staying[hostname] = before[hostname] && (existed == nil || existed[entry.VMID])
	}
	removeStacks := func() error {
		return o.Rollout.RemoveServices(ctx, o.Manifest.Project, opts.Env, removedNames(removed), staying)
	}
	removedVolumes, err := removedVolumesVar(removed)
	if err != nil {
		return err
	}
	// An agent that doesn't answer - its machine made again by an apply
	// that stopped there - is what Ansible repairs: try again after it.
	// Volumes are emptied by then, so with those the containers come first.
	stacksLeft := removeStacks()
	if stacksLeft != nil {
		if removedVolumes != "" {
			return stacksLeft
		}
		fmt.Fprintf(o.Out, "%v - trying again once the machines are configured.\n", stacksLeft)
	}
	movedLeft := o.takeDownMoved(ctx, opts.Env, o.movedServices(opts.Env, machines), staying)
	defer func() {
		if err != nil {
			o.printStillRunning(opts.Env, movedLeft)
		}
	}()
	if err := runner.TerraformChange(ctx, o.Runner, o.Out, tfDir, "apply", env); err != nil {
		return err
	}
	o.printKeptDisks()
	after, err := stateHostnames(tfDir)
	if err != nil {
		return fmt.Errorf("reading terraform state: %w", err)
	}
	declared := map[string]bool{}
	for _, svc := range o.Manifest.Services {
		declared[MachineHostname(o.Manifest.Project, svc, opts.Env)] = true
	}
	if err := o.freeGone(opts, before, after, declared); err != nil {
		return err
	}
	if o.cloneVMID > 0 {
		if err := runner.TerraformGrowClones(ctx, o.Runner, o.Out, tfDir, env); err != nil {
			return err
		}
	}

	notReady, err := o.mountVolumes(ctx, opts.Env, allocations)
	if err != nil {
		return err
	}
	notReady = withDependents(o.Manifest.Deployables(), notReady)
	// A later step that fails must not hide the operator's commands.
	defer func() {
		if err != nil && len(notReady) > 0 {
			o.printNotReady(opts.Env, notReady)
		}
	}()
	o.skipped = map[string]bool{}
	for _, m := range notReady {
		o.skipped[m.service] = true
	}
	if existed != nil {
		// LXCs terraform just created have new host keys, possibly at an
		// address another LXC had before.
		var created []string
		for _, entry := range allocations {
			if !existed[entry.VMID] {
				created = append(created, entry.IP)
			}
		}
		if err := knownhosts.Forget(opts.GitOpsRepoPath, created...); err != nil {
			return fmt.Errorf("updating known hosts: %w", err)
		}
	}
	// The LXCs are configured to reach the platform by name (ADR-0027).
	ep, err := bootstrap.InternalEndpointsFor(o.Config)
	if err != nil {
		return err
	}
	ansibleDir := filepath.Join(opts.GitOpsRepoPath, "ansible", "projects", o.Manifest.Project, opts.Env)
	quickTunnel := o.Config.Cloudflare.QuickTunnel && !o.Config.Cloudflare.Enabled()
	nameservers, err := o.nameservers()
	if err != nil {
		return err
	}
	if err := writeInventory(opts.GitOpsRepoPath, ansibleDir, o.Manifest.Project, opts.Env, o.Manifest.Services, allocations, ep, nameservers, o.Manifest.ShipsLogs(), quickTunnel); err != nil {
		return fmt.Errorf("writing ansible inventory: %w", err)
	}
	o.Progress.Begin(PhaseConfigure)
	elsewhere, err := o.elsewhereVar(opts.Env, removed)
	if err != nil {
		return err
	}
	if err := o.runAnsible(ctx, opts, removedVolumes, elsewhere); err != nil {
		return err
	}
	movedLeft = nil // the playbook took them down

	o.Progress.Begin(PhaseKomodo)
	if err := o.Rollout.SetupProject(ctx, o.Manifest.Project, o.Manifest.Deployables()); err != nil {
		return err
	}
	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	target, err := o.linkedTarget(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	target.FileBackups = o.fileBackups(opts.Env)
	changes, err := o.envChanges(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	if err := o.Rollout.SetupEnv(ctx, target, repo); err != nil {
		return err
	}
	o.printEnvChanges(opts.Env, changes, false)
	if err := o.pinImages(ctx, repo, opts.Env); err != nil {
		return err
	}
	// Read before the push: from then on Komodo may build main - the
	// push SetupProject just made may still reach the webhook it created
	// - and set the environment to it, which would hide that it is new.
	versions, err := o.versions(repo, opts.Env)
	if err != nil {
		return err
	}
	// Apply deploys the Stacks it pushes itself, in order: the GitOps
	// Procedure would deploy them too - on the push, or on its schedule -
	// at once and in no order (urbforge/urbex-cli#201). It doesn't run on
	// its own until apply is done.
	resume, err := o.Rollout.PauseGitOps(ctx)
	if err != nil {
		return err
	}
	defer resume()
	if stacksLeft != nil {
		if err := removeStacks(); err != nil {
			return err
		}
	}
	if err := o.finishRemoval(ctx, opts.Env, repo, removed); err != nil {
		return err
	}
	if err := o.sync(ctx, opts, "apply"); err != nil {
		return err
	}
	// The LXCs' telemetry agents, from the folders just pushed (ADR-0027).
	o.Progress.Begin(PhaseAgents)
	if err := o.Rollout.DeployTelemetry(ctx, target); err != nil {
		return err
	}
	if err := o.Rollout.DeployBackups(ctx, target); err != nil {
		return err
	}
	o.Progress.Begin(PhasePublish)
	if err := o.publish(ctx, opts.Env); err != nil {
		return fmt.Errorf("publishing on cloudflare: %w", err)
	}
	if o.Technitium == nil {
		fmt.Fprintln(o.Out, "No Technitium API token (URBEX_TECHNITIUM_TOKEN): services get no internal DNS record. Run 'urbex bootstrap' again once Technitium's admin password is known (see docs/reference/credentials.md in urbforge/urbex).")
	} else if err := o.registerDNS(ctx, opts.Env, allocations); err != nil {
		return fmt.Errorf("registering internal dns: %w", err)
	}
	o.Progress.Begin(PhaseIdentity)
	usersChanged, err := o.setupIdentity(ctx, opts)
	if err != nil {
		return fmt.Errorf("setting up keycloak: %w", err)
	}
	if usersChanged {
		if err := o.sync(ctx, opts, "keycloak test users of"); err != nil {
			return err
		}
	}

	// The PostgreSQL servers first, then their applications' roles and
	// schemas, which the applications' waits log in with.
	if err := o.deployDatabases(ctx, opts.Env, opts.DeleteData); err != nil {
		return err
	}

	// The applications from images are pinned by now: whether there is
	// something to run depends on the ones built from source.
	built := manifest.Built(o.deployables())
	set, tracking := 0, 0
	for _, svc := range built {
		if versions[svc.Name].Version != "" {
			set++
		}
		if versions[svc.Name].Track {
			tracking++
		}
	}
	if set < len(built) && tracking == len(built) {
		// A new environment that follows main: build main now, as a
		// push would, rather than wait for the next one.
		o.Progress.Begin(PhaseBuild)
		if err := o.Rollout.BuildMain(ctx, o.Manifest.Project); err != nil {
			return err
		}
		if err := o.refresh(ctx, opts); err != nil {
			return err
		}
		o.Progress.Begin(PhaseDeploy)
		if err := o.waitAndReport(ctx, opts, allocations); err != nil {
			return err
		}
		fmt.Fprintf(o.Out, "%s follows main: every push to main is deployed here.\n", opts.Env)
	} else if set < len(built) {
		o.Progress.Skip(PhaseBuild, "doesn't follow main")
		if images := manifest.FromImages(o.deployables()); len(images) > 0 {
			// What comes from images runs already; the rest waits.
			o.Progress.Begin(PhaseDeploy)
			if err := o.Rollout.Deploy(ctx, o.withoutDatabases(o.targetOf(opts.Env, images))); err != nil {
				return err
			}
			if err := o.waitAndReportServices(ctx, opts, allocations, images); err != nil {
				return err
			}
		} else {
			o.Progress.Skip(PhaseDeploy, "no version to run yet")
		}
		fmt.Fprintf(o.Out, "%s (%s) is ready, with no version to run yet:\n", o.Manifest.Project, opts.Env)
		for _, svc := range built {
			fmt.Fprintf(o.Out, "  %-16s %s\n", svc.Name, o.address(opts.Env, svc, allocations))
		}
		if opts.Env == "prod" && !o.Manifest.SingleEnvironment() {
			fmt.Fprintln(o.Out, "Give it staging's release with 'urbex release' (if staging runs an unreleased commit), then 'urbex promote'.")
		} else {
			fmt.Fprintf(o.Out, "Set one with 'urbex deploy %s --version <release>' or '--follow-main'.\n", opts.Env)
		}
	} else {
		// Nothing may have changed in the repo - e.g. re-applying onto a
		// recreated LXC - so tell Komodo to deploy rather than wait for it
		// to notice.
		o.Progress.Skip(PhaseBuild, "its version is built")
		o.Progress.Begin(PhaseDeploy)
		if err := o.Rollout.Deploy(ctx, o.withoutDatabases(target)); err != nil {
			return err
		}
		if err := o.waitAndReport(ctx, opts, allocations); err != nil {
			return err
		}
	}
	if !o.Config.Cloudflare.Enabled() && !o.Config.Cloudflare.QuickTunnel {
		fmt.Fprintln(o.Out, "No Cloudflare in urbex.platform.yaml: the services are reachable on their LAN addresses only.")
	}
	if len(notReady) > 0 {
		pending := notReady
		notReady = nil // reported here, not again by the deferred print
		return o.reportNotReady(opts.Env, pending)
	}
	return nil
}

// Deploy sets what the environment runs: opts.Version - a release, or a
// commit of main - which also stops it following main; or, with
// opts.FollowMain, main's latest build, from now on. It writes each
// service's version file in the GitOps repo (re-generating the compose
// files from urbex.yaml on the way) and pushes. That push is what
// deploys - Komodo notices the changed folders - so Deploy then only
// waits for the environment to run it.
func (o *Orchestrator) Deploy(ctx context.Context, opts Options) error {
	allocations, repo, err := o.applied(opts)
	if err != nil {
		return err
	}
	// Apply brings the changes of urbex.yaml's env, deploy doesn't: a
	// rollback must change the version alone.
	repo.KeepVariables = true
	if opts.App != "" || opts.Update {
		return o.deployImages(ctx, opts, repo, allocations)
	}
	built := manifest.Built(o.Manifest.Deployables())
	if len(built) == 0 {
		return fmt.Errorf("%s has no service built from source: update its applications with 'urbex deploy %s --update' (or --app <name> --version <tag>)", o.Manifest.Project, opts.Env)
	}
	if opts.FollowMain {
		return o.followMain(ctx, opts, repo, allocations)
	}
	if !ValidVersion(opts.Version) {
		return fmt.Errorf("invalid version %q: expected a release (X.Y.Z) or a commit of main (its short hash)", opts.Version)
	}
	missing, err := o.Rollout.MissingImages(ctx, o.Manifest.Project, built, opts.Version)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s has no image for %v - a release must be released ('urbex release'), a commit built by a push to main", opts.Version, missing)
	}

	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	target, err := o.deployTarget(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	changes, err := o.envChanges(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	if err := o.Rollout.WriteEnv(target, repo); err != nil {
		return err
	}
	o.printEnvPending(opts.Env, changes)
	before, err := o.versions(repo, opts.Env)
	if err != nil {
		return err
	}
	wasTracking := false
	for _, svc := range built {
		wasTracking = wasTracking || before[svc.Name].Track
		if err := repo.SetVersion(opts.Env, o.Manifest.Project, svc.Name, envrepo.VersionFileState{Version: opts.Version}); err != nil {
			return err
		}
	}
	if err := o.sync(ctx, opts, "deploy "+opts.Version+" to"); err != nil {
		return err
	}
	if err := o.waitAndReport(ctx, opts, allocations); err != nil {
		return err
	}
	if wasTracking {
		fmt.Fprintf(o.Out, "%s stays on %s and no longer follows main - 'urbex deploy %s --follow-main' resumes.\n", opts.Env, opts.Version, opts.Env)
	}
	return nil
}

// followMain sets the environment to follow main, and runs main's
// current head.
func (o *Orchestrator) followMain(ctx context.Context, opts Options, repo envrepo.Repo, allocations map[string]allocation.Entry) error {
	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	target, err := o.deployTarget(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	changes, err := o.envChanges(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	if err := o.Rollout.WriteEnv(target, repo); err != nil {
		return err
	}
	o.printEnvPending(opts.Env, changes)
	current, err := o.versions(repo, opts.Env)
	if err != nil {
		return err
	}
	for _, svc := range manifest.Built(o.Manifest.Deployables()) {
		st := envrepo.VersionFileState{Version: current[svc.Name].Version, Track: true}
		if err := repo.SetVersion(opts.Env, o.Manifest.Project, svc.Name, st); err != nil {
			return err
		}
	}
	if err := o.sync(ctx, opts, "follow main in"); err != nil {
		return err
	}
	// Bring it to main's head now rather than at the next push.
	if err := o.Rollout.BuildMain(ctx, o.Manifest.Project); err != nil {
		return err
	}
	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	if err := o.waitAndReport(ctx, opts, allocations); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "%s follows main: every push to main is deployed here.\n", opts.Env)
	return nil
}

// pinImages pins every application from a published image that has no
// version yet in env - new in the environment, or the environment new.
// A new prod of a stack with staging takes the digest staging runs, as
// promote would, so that prod never starts on one staging hasn't run;
// otherwise the tag is resolved now. One already pinned stays as it is,
// even if the manifest now asks for another tag: deploy --update or
// --version moves it.
func (o *Orchestrator) pinImages(ctx context.Context, repo envrepo.Repo, env string) error {
	for _, svc := range manifest.FromImages(o.deployables()) {
		st, err := repo.Version(env, o.Manifest.Project, svc.Name)
		if err != nil {
			return err
		}
		if st.Version != "" {
			if p, ok := imageref.ParsePinned(st.Version); ok && p.Tag != svc.Version {
				fmt.Fprintf(o.Out, "%s runs %s:%s in %s; urbex.yaml asks for %s - 'urbex deploy %s --app %s --update' moves it.\n",
					svc.Name, svc.Image, p.Tag, env, svc.Version, env, svc.Name)
			}
			continue
		}
		if env == "prod" && o.Manifest.HasEnvironment("staging") {
			staging, err := repo.Version("staging", o.Manifest.Project, svc.Name)
			if err != nil {
				return err
			}
			if p, ok := imageref.ParsePinned(staging.Version); ok {
				if err := repo.SetVersion(env, o.Manifest.Project, svc.Name, envrepo.VersionFileState{Version: p.String()}); err != nil {
					return err
				}
				fmt.Fprintf(o.Out, "%s: %s:%s pinned to %s, the digest staging runs.\n", svc.Name, svc.Image, p.Tag, p.Digest)
				continue
			}
		}
		pinned, err := o.resolve(ctx, svc, svc.Version)
		if err != nil {
			return err
		}
		if err := repo.SetVersion(env, o.Manifest.Project, svc.Name, envrepo.VersionFileState{Version: pinned.String()}); err != nil {
			return err
		}
		fmt.Fprintf(o.Out, "%s: %s:%s pinned to %s.\n", svc.Name, svc.Image, pinned.Tag, pinned.Digest)
	}
	return nil
}

func (o *Orchestrator) resolve(ctx context.Context, svc manifest.Service, tag string) (imageref.Pinned, error) {
	if o.Images == nil {
		return imageref.Pinned{}, fmt.Errorf("no image resolver configured")
	}
	digest, err := o.Images.Resolve(ctx, svc.Image, tag)
	if err != nil {
		return imageref.Pinned{}, fmt.Errorf("resolving %s's image: %w", svc.Name, err)
	}
	return imageref.Pinned{Tag: tag, Digest: digest}, nil
}

// deployImages moves applications from published images - opts.App, or
// all of them - to a new digest: their manifest tag resolved again
// (opts.Update), or another tag (opts.Version). Like Deploy, it writes
// version files and pushes; Komodo deploys.
func (o *Orchestrator) deployImages(ctx context.Context, opts Options, repo envrepo.Repo, allocations map[string]allocation.Entry) error {
	if opts.FollowMain {
		return fmt.Errorf("--follow-main is for services built from source, not --app or --update")
	}
	if opts.Update == (opts.Version != "") {
		return fmt.Errorf("say what to run: --update (the tag in urbex.yaml, resolved again) or --version <tag>")
	}
	var apps []manifest.Service
	if opts.App == "" {
		apps = manifest.FromImages(o.Manifest.Deployables())
		if len(apps) == 0 {
			return fmt.Errorf("%s has no application from an image to update", o.Manifest.Project)
		}
		if opts.Version != "" {
			return fmt.Errorf("--version with applications from images needs --app: each has its own tags")
		}
	} else {
		svc, ok := o.Manifest.Service(opts.App)
		if !ok {
			return fmt.Errorf("urbex.yaml has no application %q", opts.App)
		}
		if !svc.FromImage() {
			return fmt.Errorf("%s is built from source: its version is a release or a commit, deployed with the project's other such services ('urbex deploy %s --version <release>')", svc.Name, opts.Env)
		}
		apps = []manifest.Service{svc}
	}

	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	target, err := o.deployTarget(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	var changed []manifest.Service
	for _, svc := range apps {
		tag := svc.Version
		if opts.Version != "" {
			tag = opts.Version
		}
		st, err := repo.Version(opts.Env, o.Manifest.Project, svc.Name)
		if err != nil {
			return err
		}
		current, _ := imageref.ParsePinned(st.Version)
		if err := o.checkMajor(ctx, opts.Env, svc, current.Tag, tag, opts.AllowMajor); err != nil {
			return err
		}
		pinned, err := o.resolve(ctx, svc, tag)
		if err != nil {
			return err
		}
		if pinned == current {
			fmt.Fprintf(o.Out, "%s: already runs %s:%s (%s).\n", svc.Name, svc.Image, pinned.Tag, pinned.Digest)
			continue
		}
		if err := repo.SetVersion(opts.Env, o.Manifest.Project, svc.Name, envrepo.VersionFileState{Version: pinned.String()}); err != nil {
			return err
		}
		fmt.Fprintf(o.Out, "%s: %s -> %s\n", svc.Name, orNone(st.Version), pinned)
		changed = append(changed, svc)
	}
	if len(changed) == 0 {
		return nil
	}
	// Only now: with nothing to update, nothing is pushed either.
	changes, err := o.envChanges(ctx, opts.Env, repo)
	if err != nil {
		return err
	}
	if err := o.Rollout.WriteEnv(target, repo); err != nil {
		return err
	}
	o.printEnvPending(opts.Env, changes)
	verb := "update"
	if opts.Version != "" {
		verb = "deploy " + opts.Version + " of " + opts.App + " to"
	}
	if err := o.sync(ctx, opts, verb); err != nil {
		return err
	}
	return o.waitAndReportServices(ctx, opts, allocations, changed)
}

// checkMajor refuses a new major version of an application with volumes
// without allowMajor: its data usually needs a dump and restore that
// urbex doesn't do (ADR-0028). A PostgreSQL's is refused even with it
// unless its data directory is empty, or already the new major's
// (ADR-0030).
func (o *Orchestrator) checkMajor(ctx context.Context, env string, svc manifest.Service, from, to string, allowMajor bool) error {
	if from == "" || len(svc.Volumes) == 0 || imageref.SameMajor(from, to) {
		return nil
	}
	if allowMajor {
		return o.checkDataVersion(ctx, env, svc, to)
	}
	return fmt.Errorf("%s would go from %s to %s, a new major version, and has volumes: its data may need a dump and restore first - pass --allow-major once that is done", svc.Name, from, to)
}

// ValidVersion reports whether v can be deployed: a release (X.Y.Z) or
// the short hash of a commit (7 to 12 hex characters, as images of main
// are tagged).
func ValidVersion(v string) bool {
	if _, ok := semver.Parse(v); ok && !strings.HasPrefix(v, "v") {
		return true
	}
	return isCommit(v)
}

func isCommit(v string) bool {
	if len(v) < 7 || len(v) > 12 {
		return false
	}
	for _, r := range v {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Publish pushes a change made to the environment's folder outside of a
// version - a secret, say - and makes sure Komodo acts on it, so the
// services concerned are redeployed.
func (o *Orchestrator) Publish(ctx context.Context, opts Options, verb string) error {
	if _, _, err := o.applied(opts); err != nil {
		return err
	}
	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	if err := o.sync(ctx, opts, verb); err != nil {
		return err
	}
	// Unlike a version, there is nothing to watch for afterwards: ask
	// Komodo explicitly rather than rely on the webhook alone. The change
	// is pushed either way, so a failure here is not a failure to publish.
	if err := o.Rollout.Reconcile(ctx); err != nil {
		fmt.Fprintf(o.Out, "Warning: pushed, but could not ask Komodo to reconcile (%v); it does so on its own within 15 minutes.\n", err)
	}
	return nil
}

// Promote sets prod to what staging runs, the same way Deploy does: the
// release staging runs for the services built from source, the same
// image digests for the applications from images. Staging usually runs
// a commit of main; prod only runs releases, so that commit must have
// been released ('urbex release' releases it). It reports false, and
// changes nothing, if prod already runs it all. allowMajor is as for
// Deploy.
func (o *Orchestrator) Promote(ctx context.Context, gitopsRepoPath string, allowMajor bool) (bool, error) {
	if o.Manifest.SingleEnvironment() {
		return false, fmt.Errorf("%s has only prod: promote doesn't apply - change its versions with 'urbex deploy prod'", o.Manifest.Project)
	}
	from := Options{Env: "staging", GitOpsRepoPath: gitopsRepoPath}
	to := Options{Env: "prod", GitOpsRepoPath: gitopsRepoPath}
	if _, _, err := o.applied(from); err != nil {
		return false, err
	}
	allocations, repo, err := o.applied(to)
	if err != nil {
		return false, err
	}
	if err := o.refresh(ctx, to); err != nil {
		return false, err
	}
	staging, err := o.versions(repo, from.Env)
	if err != nil {
		return false, err
	}
	prod, err := o.versions(repo, to.Env)
	if err != nil {
		return false, err
	}
	var releases []forge.Tag
	if len(manifest.Built(o.Manifest.Deployables())) > 0 {
		if releases, err = o.Rollout.Releases(ctx, o.Manifest.Project); err != nil {
			return false, err
		}
	}

	changed := false
	for _, svc := range o.Manifest.Deployables() {
		version := staging[svc.Name].Version
		if version == "" {
			return false, fmt.Errorf("staging has no version set for %s - nothing to promote", svc.Name)
		}
		want := version
		if svc.FromImage() {
			from, _ := imageref.ParsePinned(prod[svc.Name].Version)
			to, _ := imageref.ParsePinned(version)
			if err := o.checkMajor(ctx, "prod", svc, from.Tag, to.Tag, allowMajor); err != nil {
				return false, err
			}
		} else if want, err = releaseOf(version, releases); err != nil {
			return false, err
		}
		if prod[svc.Name].Version == want && !prod[svc.Name].Track {
			continue
		}
		if err := repo.SetVersion(to.Env, o.Manifest.Project, svc.Name, envrepo.VersionFileState{Version: want}); err != nil {
			return false, err
		}
		fmt.Fprintf(o.Out, "%s: %s -> %s\n", svc.Name, orNone(prod[svc.Name].Version), want)
		changed = true
	}
	if !changed {
		return false, nil
	}
	if err := o.sync(ctx, to, "promote staging to"); err != nil {
		return false, err
	}
	return true, o.waitAndReport(ctx, to, allocations)
}

// releaseOf returns the release a version is: itself if it is one, the
// release tagged on that commit if it is a commit.
func releaseOf(version string, releases []forge.Tag) (string, error) {
	if v, ok := semver.Parse(version); ok {
		return v.String(), nil
	}
	var found []semver.Version
	for _, t := range releases {
		if strings.HasPrefix(t.Commit, version) {
			if v, ok := semver.Parse(t.Name); ok {
				found = append(found, v)
			}
		}
	}
	if len(found) == 0 {
		return "", fmt.Errorf("staging runs commit %s, which is not a release - release it first ('urbex release' releases what staging runs), then promote", version)
	}
	latest := found[0]
	for _, v := range found[1:] {
		if v.After(latest) {
			latest = v
		}
	}
	return latest.String(), nil
}

func orNone(version string) string {
	if version == "" {
		return "none"
	}
	return version
}

// applied checks that every declared service has been applied to the
// environment - an LXC allocation and a folder in the GitOps repo.
func (o *Orchestrator) applied(opts Options) (map[string]allocation.Entry, envrepo.Repo, error) {
	repo := envrepo.Repo{Path: opts.GitOpsRepoPath}
	if !ValidEnvs[opts.Env] {
		return nil, repo, fmt.Errorf("invalid environment %q: must be one of staging, prod", opts.Env)
	}
	if err := o.checkManifest(opts.Env); err != nil {
		return nil, repo, err
	}
	if err := o.checkPlatform(); err != nil {
		return nil, repo, err
	}
	ledger, err := o.loadLedger(opts)
	if err != nil {
		return nil, repo, err
	}
	allocations, unprovisioned := o.lookupAllocations(ledger, opts.Env)
	if len(unprovisioned) > 0 || !repo.Exists(opts.Env, o.Manifest.Project) {
		return nil, repo, fmt.Errorf("%s is not applied to %s yet (%v) - run 'urbex apply %s' first",
			o.Manifest.Project, opts.Env, unprovisioned, opts.Env)
	}
	return allocations, repo, nil
}

// versions returns what each service's version file says in env.
func (o *Orchestrator) versions(repo envrepo.Repo, env string) (map[string]envrepo.VersionFileState, error) {
	versions := map[string]envrepo.VersionFileState{}
	for _, svc := range o.Manifest.Deployables() {
		v, err := repo.Version(env, o.Manifest.Project, svc.Name)
		if err != nil {
			return nil, err
		}
		versions[svc.Name] = v
	}
	return versions, nil
}

func (o *Orchestrator) refresh(ctx context.Context, opts Options) error {
	if o.RefreshGitOps == nil {
		return nil
	}
	if err := o.RefreshGitOps(ctx, opts.GitOpsRepoPath); err != nil {
		return fmt.Errorf("updating the gitops repo from gitea: %w", err)
	}
	return nil
}

func (o *Orchestrator) sync(ctx context.Context, opts Options, verb string) error {
	if o.SyncGitOps == nil {
		return nil
	}
	msg := fmt.Sprintf("urbex %s %s %s", verb, o.Manifest.Project, opts.Env)
	if err := o.SyncGitOps(ctx, opts.GitOpsRepoPath, msg); err != nil {
		return fmt.Errorf("syncing the gitops repo: %w", err)
	}
	return nil
}

// waitAndReport waits for Komodo to run what the GitOps repo asks for,
// then prints where each service is.
func (o *Orchestrator) waitAndReport(ctx context.Context, opts Options, allocations map[string]allocation.Entry) error {
	return o.waitAndReportServices(ctx, opts, allocations, o.deployables())
}

// deployables are what the environment runs, without the applications
// apply skipped.
func (o *Orchestrator) deployables() []manifest.Service {
	var out []manifest.Service
	for _, svc := range o.Manifest.Deployables() {
		if !o.skipped[svc.Name] {
			out = append(out, svc)
		}
	}
	return out
}

// waitAndReportServices is waitAndReport for some of the environment's
// services only.
func (o *Orchestrator) waitAndReportServices(ctx context.Context, opts Options, allocations map[string]allocation.Entry, services []manifest.Service) error {
	target := o.targetOf(opts.Env, services)
	if len(target.Services) == 0 {
		// Every application is waiting for its shares: nothing to wait for.
		return nil
	}
	// A password regenerated for a lost one is set on its role here, for
	// the commands that deploy without apply.
	if err := o.ensureDatabases(ctx, opts.Env, false); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Waiting for Komodo to deploy %s (%s) from the GitOps repo...\n", o.Manifest.Project, opts.Env)
	deployed, err := o.Rollout.WaitDeployed(ctx, target, envrepo.Repo{Path: opts.GitOpsRepoPath})
	if err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Deployed %s (%s):\n", o.Manifest.Project, opts.Env)
	for i, svc := range target.Services {
		fmt.Fprintf(o.Out, "  %-16s %s  %s (%s)\n", svc.Name, o.address(opts.Env, svc, allocations), deployed[i].Want, deployed[i].Image)
		if host := o.PublicHostname(opts.Env, svc); host != "" && svc.Public {
			fmt.Fprintf(o.Out, "  %-16s https://%s\n", "", host)
		} else if o.QuickTunnel != nil && svc.Public && !svc.IsWeb() {
			o.reportQuickTunnel(ctx, MachineHostname(o.Manifest.Project, svc, opts.Env), allocations)
		}
	}
	return nil
}

// reportQuickTunnel prints a public service's Cloudflare Quick Tunnel
// URL (ADR-0025), or why it couldn't be found - the connector on a
// freshly started container needs some time to register with
// Cloudflare's edge, hence the bounded wait.
func (o *Orchestrator) reportQuickTunnel(ctx context.Context, hostname string, allocations map[string]allocation.Entry) {
	qctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	url, err := o.QuickTunnel(qctx, allocations[hostname].IP)
	if err != nil {
		fmt.Fprintf(o.Out, "  %-16s (cloudflare quick tunnel not ready: %v)\n", "", err)
		return
	}
	fmt.Fprintf(o.Out, "  %-16s %s (cloudflare quick tunnel: random URL, no authentication, changes on every restart - never a substitute for cloudflare.accountId/zoneId in production, see ADR-0025)\n", "", url)
}

// checkManifest refuses an environment the stack doesn't have, and what
// the manifest declares that urbex can't act on yet.
func (o *Orchestrator) checkManifest(env string) error {
	if !o.Manifest.HasEnvironment(env) {
		return fmt.Errorf("%s has no %s environment (environments: %v in urbex.yaml)", o.Manifest.Project, env, o.Manifest.EnvironmentList())
	}
	if errs := ManifestErrors(o.Manifest); len(errs) > 0 {
		return fmt.Errorf("urbex.yaml: %s", strings.Join(errs, "; "))
	}
	return nil
}

func (o *Orchestrator) checkPlatform() error {
	if o.Rollout == nil {
		return fmt.Errorf("no rollout configured - run 'urbex bootstrap' first")
	}
	if missing := o.Credentials.MissingForPlatform(); len(missing) > 0 {
		return fmt.Errorf("missing platform credentials %v - run 'urbex bootstrap' on this machine first", missing)
	}
	if o.Config.Cloudflare.Enabled() && o.Credentials.CloudflareToken == "" {
		return fmt.Errorf("missing required credentials: [URBEX_CLOUDFLARE_TOKEN] (urbex.platform.yaml sets cloudflare.accountId)")
	}
	if o.Manifest.Frontend != nil && o.Manifest.Frontend.Type == "web" && !o.Config.Cloudflare.Enabled() {
		return fmt.Errorf("urbex.yaml has a web frontend, which is deployed to Cloudflare: set cloudflare.accountId and zoneId in urbex.platform.yaml and run 'urbex bootstrap'")
	}
	return nil
}

func (o *Orchestrator) target(env string) rollout.Target {
	hostnames := map[string]string{}
	services := o.deployables()
	for i, svc := range services {
		if host := o.PublicHostname(env, svc); host != "" && (svc.Public || svc.IsWeb()) {
			hostnames[svc.Name] = host
		}
		if svc.Auth != nil && svc.Auth.Keycloak {
			services[i].Extra = o.keycloakEnv(env)
		}
		// The applications that join its network, from the whole
		// manifest: a deploy of this one alone keeps their ports.
		for _, other := range o.Manifest.Services {
			if other.Network == svc.Name {
				services[i].Joiners = append(services[i].Joiners, other)
			}
		}
	}
	return rollout.Target{Project: o.Manifest.Project, Env: env, Services: services, Hostnames: hostnames, Logs: o.Manifest.ShipsLogs(), Timezone: o.Config.Timezone}
}

// targetOf is the target of env restricted to some of its services.
// withoutDatabases leaves out of t the postgres providers, which
// deployDatabases has deployed already: each Stack is deployed once per
// apply (urbforge/urbex-cli#201).
func (o *Orchestrator) withoutDatabases(t rollout.Target) rollout.Target {
	var kept []manifest.Service
	for _, svc := range t.Services {
		if svc.Provides != manifest.InterfacePostgres {
			kept = append(kept, svc)
		}
	}
	t.Services = kept
	return t
}

func (o *Orchestrator) targetOf(env string, services []manifest.Service) rollout.Target {
	t := o.target(env)
	keep := map[string]bool{}
	for _, svc := range services {
		keep[svc.Name] = true
	}
	var kept []manifest.Service
	for _, svc := range t.Services {
		if keep[svc.Name] {
			kept = append(kept, svc)
		}
	}
	t.Services = kept
	return t
}

func (o *Orchestrator) loadLedger(opts Options) (*allocation.Ledger, error) {
	ledgerPath := filepath.Join(opts.GitOpsRepoPath, "state", "allocations.json")
	ledger, err := allocation.Load(ledgerPath, o.Config.Proxmox.VMIDBase+100, o.Config.Proxmox.Network.BaseHostOffset+10)
	if err != nil {
		return nil, fmt.Errorf("loading allocation ledger: %w", err)
	}
	return ledger, nil
}

// lookupAllocations returns the ledger entries of every declared service
// in env, plus the hostnames of those that have none.
func (o *Orchestrator) lookupAllocations(ledger *allocation.Ledger, env string) (map[string]allocation.Entry, []string) {
	allocations := make(map[string]allocation.Entry, len(o.Manifest.Services))
	var missing []string
	for _, svc := range o.Manifest.Services {
		hostname := MachineHostname(o.Manifest.Project, svc, env)
		if _, done := allocations[hostname]; done || slices.Contains(missing, hostname) {
			continue
		}
		entry, ok := ledger.Lookup(hostname)
		if !ok {
			missing = append(missing, hostname)
			continue
		}
		allocations[hostname] = entry
	}
	return allocations, missing
}

// Destroy runs `terraform destroy` for every declared service that has
// been applied (see urbex apply) to opts.Env, then removes their entries
// from the allocation ledger. Services that were never applied are
// silently skipped - there's nothing to destroy for them. If none of the
// manifest's services have been applied, Destroy is a no-op.
//
// This only tears down project-service infrastructure; base/platform
// services created by urbex bootstrap are out of scope.
func (o *Orchestrator) Destroy(ctx context.Context, opts Options) error {
	if !ValidEnvs[opts.Env] {
		return fmt.Errorf("invalid environment %q: must be one of staging, prod", opts.Env)
	}
	if len(o.Manifest.Services) == 0 {
		return fmt.Errorf("urbex.yaml declares no services - nothing to destroy")
	}
	if missing := o.Credentials.MissingForProvisioning(); len(missing) > 0 {
		return fmt.Errorf("missing required credentials: %v", missing)
	}

	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	ledgerPath := filepath.Join(opts.GitOpsRepoPath, "state", "allocations.json")
	ledger, err := allocation.Load(ledgerPath, o.Config.Proxmox.VMIDBase+100, o.Config.Proxmox.Network.BaseHostOffset+10)
	if err != nil {
		return fmt.Errorf("loading allocation ledger: %w", err)
	}

	allocations := make(map[string]allocation.Entry)
	var toDestroy []manifest.Service
	var hostnames []string
	for _, svc := range o.Manifest.Services {
		hostname := MachineHostname(o.Manifest.Project, svc, opts.Env)
		if entry, ok := ledger.Lookup(hostname); ok {
			if _, seen := allocations[hostname]; !seen {
				hostnames = append(hostnames, hostname)
			}
			allocations[hostname] = entry
			toDestroy = append(toDestroy, svc)
		}
	}

	if len(toDestroy) == 0 {
		fmt.Fprintf(o.Out, "Nothing to destroy: no services of %s (%s) have been applied.\n", o.Manifest.Project, opts.Env)
		return nil
	}
	o.Progress.Begin(PhaseDestroyCheck)
	repo := envrepo.Repo{Path: opts.GitOpsRepoPath}
	existing, err := o.existingContainers(ctx)
	if err != nil {
		return err
	}
	// Services urbex.yaml no longer declares that no apply has removed
	// yet: the environment's folder, the proof of them, goes below.
	removed, err := o.removedServices(ctx, opts.Env, repo, allocations, existing)
	if err != nil {
		return err
	}
	if err := o.checkDeleteData(ctx, opts, toDestroy, allocations, removed); err != nil {
		return err
	}

	// Komodo first, while the LXCs can still answer: take the Stacks
	// down and delete them. Their Servers go after the LXCs, or the
	// agents would just register again.
	target := rollout.Target{Project: o.Manifest.Project, Env: opts.Env, Services: toDestroy}
	// The web frontend has no LXC, but a Stack and a Worker.
	stacks := target
	for _, svc := range o.Manifest.Deployables() {
		if svc.IsWeb() {
			stacks.Services = append(append([]manifest.Service{}, toDestroy...), svc)
		}
	}
	o.Progress.Begin(PhaseDestroyStacks)
	if o.Rollout != nil {
		if err := o.Rollout.RemoveServices(ctx, o.Manifest.Project, opts.Env, removedNames(removed), nil); err != nil {
			return fmt.Errorf("removing komodo stacks: %w", err)
		}
		if err := o.Rollout.RemoveEnv(ctx, stacks); err != nil {
			return fmt.Errorf("removing komodo stacks: %w", err)
		}
	}
	o.Progress.Begin(PhaseDestroyUnlink)
	if err := o.unpublish(ctx, opts.Env, toDestroy); err != nil {
		return fmt.Errorf("removing from cloudflare: %w", err)
	}
	if err := o.unregisterDNS(ctx, opts.Env, toDestroy, allocations); err != nil {
		return fmt.Errorf("removing internal dns: %w", err)
	}
	if err := o.unlinkRemoved(ctx, opts.Env, repo, removed); err != nil {
		return fmt.Errorf("removing the addresses of %s: %w", strings.Join(removedNames(removed), ", "), err)
	}
	if err := o.unpublishWeb(ctx, opts.Env); err != nil {
		return fmt.Errorf("removing the web frontend from cloudflare: %w", err)
	}
	if err := o.teardownIdentity(ctx, opts.Env); err != nil {
		return fmt.Errorf("removing the keycloak realm: %w", err)
	}

	o.Progress.Begin(PhaseDestroyMachines)
	if err := materialize.Assets(opts.GitOpsRepoPath); err != nil {
		return fmt.Errorf("materializing base assets: %w", err)
	}
	if err := materialize.ProjectTerraform(opts.GitOpsRepoPath, o.Manifest.Project, opts.Env); err != nil {
		return fmt.Errorf("materializing project terraform: %w", err)
	}

	_, prefixLen, err := netalloc.Allocate(o.Config.Proxmox.Network.CIDR, 0, 1)
	if err != nil {
		return fmt.Errorf("parsing network cidr: %w", err)
	}

	tfDir := filepath.Join(opts.GitOpsRepoPath, "terraform", "projects", o.Manifest.Project, opts.Env)
	nameservers, err := o.nameservers()
	if err != nil {
		return err
	}
	if err := writeTFVars(tfDir, o.Config, o.Manifest.Project, opts.Env, toDestroy, allocations, prefixLen, nameservers, 0, 0, nil); err != nil {
		return fmt.Errorf("writing terraform vars: %w", err)
	}

	env := tfEnv(o.Credentials)
	if err := o.Runner.Run(ctx, runner.Command{Dir: tfDir, Name: "terraform", Args: []string{"init"}, Env: env}); err != nil {
		return fmt.Errorf("terraform init: %w", err)
	}
	// Every machine of the state goes, those urbex.yaml no longer declares
	// too: their ledger entries go with them (urbforge/urbex-cli#115).
	inState, err := stateHostnames(tfDir)
	if err != nil {
		return fmt.Errorf("reading terraform state: %w", err)
	}
	if err := o.forgetVanished(ctx, tfDir, env); err != nil {
		return err
	}
	if err := runner.TerraformChange(ctx, o.Runner, o.Out, tfDir, "destroy", env); err != nil {
		return err
	}
	o.Progress.Begin(PhaseDestroyServers)
	if o.Rollout != nil {
		if err := o.Rollout.RemoveServers(ctx, target); err != nil {
			return fmt.Errorf("removing komodo servers: %w", err)
		}
		// The Builds and the release webhook belong to the project, not
		// to an environment: they go with its last environment.
		envs, err := repo.Environments(o.Manifest.Project)
		if err != nil {
			return err
		}
		remaining := 0
		for _, env := range envs {
			if env != opts.Env {
				remaining++
			}
		}
		if remaining == 0 {
			if err := o.Rollout.RemoveProject(ctx, o.Manifest.Project, o.Manifest.Deployables()); err != nil {
				return fmt.Errorf("removing komodo builds: %w", err)
			}
		}
	}

	o.Progress.Begin(PhaseDestroyGitOps)
	// The environment's folder goes last, right before the commit: the
	// release Action can still update it (a push to main) until then, and
	// a change to a file we delete would conflict when pulling. Its Stacks
	// are already gone, so nothing deploys it meanwhile.
	if err := o.refresh(ctx, opts); err != nil {
		return err
	}
	if err := repo.RemoveProject(opts.Env, o.Manifest.Project); err != nil {
		return err
	}
	for _, host := range o.target(opts.Env).TelemetryHosts() {
		if err := bootstrap.RemoveTelemetryAgent(opts.GitOpsRepoPath, host); err != nil {
			return err
		}
	}
	// Terraform's state of the destroyed LXCs is empty now; it and the
	// environment's inventory are of no further use.
	for _, dir := range []string{
		tfDir,
		filepath.Join(opts.GitOpsRepoPath, "ansible", "projects", o.Manifest.Project, opts.Env),
	} {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		os.Remove(filepath.Dir(dir)) // the project's directory, once it has no environment left
	}
	var destroyed []string
	for _, entry := range allocations {
		destroyed = append(destroyed, entry.IP)
	}
	if err := knownhosts.Forget(opts.GitOpsRepoPath, destroyed...); err != nil {
		return fmt.Errorf("updating known hosts: %w", err)
	}
	for _, hostname := range hostnames {
		ledger.Remove(hostname)
	}
	for hostname := range inState {
		ledger.Remove(hostname)
	}
	if err := ledger.Save(ledgerPath); err != nil {
		return fmt.Errorf("saving allocation ledger: %w", err)
	}
	if o.SyncGitOps != nil {
		msg := fmt.Sprintf("urbex destroy %s %s", o.Manifest.Project, opts.Env)
		if err := o.SyncGitOps(ctx, opts.GitOpsRepoPath, msg); err != nil {
			return fmt.Errorf("destroyed, but syncing the gitops repo failed: %w", err)
		}
	}

	fmt.Fprintf(o.Out, "Destroyed %s (%s): %v.\n", o.Manifest.Project, opts.Env, hostnames)
	return nil
}

// runAnsible runs the project playbook, with each of extraVars (JSON)
// that isn't empty.
func (o *Orchestrator) runAnsible(ctx context.Context, opts Options, extraVars ...string) error {
	ansibleDir := filepath.Join(opts.GitOpsRepoPath, "ansible", "projects", o.Manifest.Project, opts.Env)
	args := []string{"-i", "inventory.yml", filepath.Join(opts.GitOpsRepoPath, "ansible", "project-playbook.yml")}
	for _, vars := range extraVars {
		if vars != "" {
			args = append(args, "--extra-vars", vars)
		}
	}
	if err := o.Runner.Run(ctx, runner.Command{
		Dir:  ansibleDir,
		Name: "ansible-playbook",
		Args: args,
		Env:  o.Credentials.Env("URBEX_KOMODO_ONBOARDING_KEY", "URBEX_AGE_KEY"),
	}); err != nil {
		return fmt.Errorf("ansible-playbook: %w", err)
	}
	return nil
}

// prepare validates inputs, allocates VMIDs/IPs, and materializes
// Terraform/Ansible assets - the steps shared by Plan and Apply. It
// returns the Terraform working directory for the project+env.
func (o *Orchestrator) prepare(ctx context.Context, opts Options) (string, error) {
	if !ValidEnvs[opts.Env] {
		return "", fmt.Errorf("invalid environment %q: must be one of staging, prod", opts.Env)
	}
	if errs := o.Config.Validate(); len(errs) > 0 {
		return "", fmt.Errorf("invalid platform config: %v", errs)
	}
	if err := o.checkManifest(opts.Env); err != nil {
		return "", err
	}
	if err := o.checkVolumes(); err != nil {
		return "", err
	}
	if missing := o.Credentials.MissingForProvisioning(); len(missing) > 0 {
		return "", fmt.Errorf("missing required credentials: %v", missing)
	}

	ledgerPath := filepath.Join(opts.GitOpsRepoPath, "state", "allocations.json")
	ledger, err := allocation.Load(ledgerPath, o.Config.Proxmox.VMIDBase+100, o.Config.Proxmox.Network.BaseHostOffset+10)
	if err != nil {
		return "", fmt.Errorf("loading allocation ledger: %w", err)
	}

	allocations := make(map[string]allocation.Entry, len(o.Manifest.Services))
	for _, svc := range o.Manifest.Services {
		hostname := MachineHostname(o.Manifest.Project, svc, opts.Env)
		entry, err := ledger.Allocate(hostname, o.Config.Proxmox.Network.CIDR, o.Config.Proxmox.Network.Gateway)
		if err != nil {
			return "", fmt.Errorf("allocating resources for %s: %w", hostname, err)
		}
		allocations[hostname] = entry
	}
	if err := ledger.Save(ledgerPath); err != nil {
		return "", fmt.Errorf("saving allocation ledger: %w", err)
	}

	if err := materialize.Assets(opts.GitOpsRepoPath); err != nil {
		return "", fmt.Errorf("materializing base assets: %w", err)
	}
	if err := materialize.ProjectTerraform(opts.GitOpsRepoPath, o.Manifest.Project, opts.Env); err != nil {
		return "", fmt.Errorf("materializing project terraform: %w", err)
	}

	_, prefixLen, err := netalloc.Allocate(o.Config.Proxmox.Network.CIDR, 0, 1)
	if err != nil {
		return "", fmt.Errorf("parsing network cidr: %w", err)
	}

	tfDir := filepath.Join(opts.GitOpsRepoPath, "terraform", "projects", o.Manifest.Project, opts.Env)
	nameservers, err := o.nameservers()
	if err != nil {
		return "", err
	}
	o.cloneVMID = o.templateVMID()
	if o.vmCloneVMID, err = o.vmTemplateVMID(ctx, opts); err != nil {
		return "", err
	}
	if o.kept, err = o.keptDisks(ctx, tfDir, opts.Env, allocations); err != nil {
		return "", err
	}
	if err := writeTFVars(tfDir, o.Config, o.Manifest.Project, opts.Env, o.Manifest.Services, allocations, prefixLen, nameservers, o.cloneVMID, o.vmCloneVMID, o.kept); err != nil {
		return "", fmt.Errorf("writing terraform vars: %w", err)
	}

	return tfDir, nil
}

// Hostname is the LXC hostname for one service in one environment, e.g.
// ("my-app", "api", "staging") -> "my-app-api-staging".
// nameservers are the project LXCs' nameservers: Technitium only
// (ADR-0027, urbforge/urbex-cli#182).
func (o *Orchestrator) nameservers() ([]string, error) {
	ep, err := bootstrap.EndpointsFor(o.Config)
	if err != nil {
		return nil, err
	}
	return o.Config.LXCNameservers(ep.TechnitiumIP), nil
}

func Hostname(project, service, env string) string {
	return rollout.ResourceName(project, service, env)
}

// MachineHostname is the LXC (or VM) svc runs on in env: its own, or its
// LXC group's (ADR-0037).
func MachineHostname(project string, svc manifest.Service, env string) string {
	return rollout.MachineName(project, svc, env)
}

func tfEnv(creds *credentials.Credentials) []string {
	return []string{"TF_VAR_proxmox_api_token=" + creds.ProxmoxToken}
}

// existingContainers returns the VMIDs of the LXCs on the Proxmox node, or
// nil without a Proxmox client.
func (o *Orchestrator) existingContainers(ctx context.Context) (map[int]bool, error) {
	if o.Proxmox == nil {
		return nil, nil
	}
	ids, err := o.Proxmox.ListContainerIDs(ctx, o.Config.Proxmox.Node)
	if err != nil {
		return nil, fmt.Errorf("listing proxmox containers: %w", err)
	}
	existing := make(map[int]bool, len(ids))
	for _, id := range ids {
		existing[id] = true
	}
	return existing, nil
}

// address is where a service of the environment is reached: its LXC's
// LAN address, or a web frontend's public URL.
func (o *Orchestrator) address(env string, svc manifest.Service, allocations map[string]allocation.Entry) string {
	if svc.IsWeb() {
		return "https://" + o.PublicHostname(env, svc)
	}
	entry := allocations[MachineHostname(o.Manifest.Project, svc, env)]
	return LANAddress(entry.IP, svc.Port)
}

// templateVMID is urbex's LXC template new LXCs are cloned from (the
// platform phase builds it, redemptor#18): the current one, or the
// newest, outdated, with a note (urbforge/urbex-cli#108); or 0: create
// them from the Debian template, which says so too.
func (o *Orchestrator) templateVMID() int {
	p, ok := o.Proxmox.(bootstrap.TemplateProxmox)
	if !ok {
		return 0
	}
	vmid, current, err := bootstrap.TemplateToClone(context.Background(), p, o.Config)
	switch {
	case err != nil:
		fmt.Fprintf(o.Out, "Warning: couldn't check urbex's LXC template (%v): new LXCs are created from %s.\n", err, o.Config.Proxmox.LXCTemplate)
		return 0
	case vmid == 0:
		fmt.Fprintf(o.Out, "No urbex LXC template: new LXCs are created from %s and install Docker and the agents themselves ('urbex bootstrap' builds the template).\n", o.Config.Proxmox.LXCTemplate)
	case !current:
		fmt.Fprintf(o.Out, "urbex's LXC template (%d) is out of date: new LXCs are cloned from it and brought up to date ('urbex bootstrap' rebuilds it).\n", vmid)
	}
	return vmid
}

// vmTemplateVMID is urbex's VM template the environment's VMs are cloned
// from, or 0 when no application runs in a VM. Apply builds it when it
// is missing or outdated (ADR-0033); plan only looks for the current one.
func (o *Orchestrator) vmTemplateVMID(ctx context.Context, opts Options) (int, error) {
	var vms []string
	for _, svc := range o.Manifest.Services {
		if svc.IsVM() {
			vms = append(vms, svc.Name)
		}
	}
	if len(vms) == 0 {
		return 0, nil
	}
	fmt.Fprintf(o.Out, "Running in a VM (machine: vm): %s.\n", strings.Join(vms, ", "))
	p, ok := o.Proxmox.(bootstrap.VMTemplateProxmox)
	if !ok {
		return 0, nil
	}
	if !o.buildVMTemplate {
		return bootstrap.CurrentVMTemplate(ctx, p, o.Config)
	}
	b := &bootstrap.VMTemplateBuilder{Proxmox: p, Config: o.Config, Runner: o.Runner, Out: o.Out}
	return b.Ensure(ctx, opts.GitOpsRepoPath)
}

// LANAddress is where a service is reached on the LAN: its LXC's address
// and port, or only the address for an application without a port.
func LANAddress(ip string, port int) string {
	if port == 0 {
		return ip
	}
	return fmt.Sprintf("http://%s:%d", ip, port)
}
