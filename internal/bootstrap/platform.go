package bootstrap

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/forge"
	"github.com/urbforge/urbex-cli/internal/gitopspause"
	"github.com/urbforge/urbex-cli/internal/gitsync"
	"github.com/urbforge/urbex-cli/internal/komodo"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/secrets"
	"github.com/urbforge/urbex-cli/internal/technitium"
)

// Fixed names of what bootstrap sets up inside Gitea and Komodo.
const (
	GiteaAdminUser   = "urbex-admin"
	KomodoAdminUser  = "urbex-admin"
	KomodoServerName = "urbex-komodo" // Periphery server + builder on the Komodo LXC
	KomodoVersion    = "2.3.4"        // Core and Periphery must match exactly
	GitOpsRepoName   = "gitops"

	// TrunkBranch is the one long-lived branch of every repo urbex
	// manages: projects are developed trunk-based, and the GitOps repo is
	// deployed from it.
	TrunkBranch = "main"
	// ReleaseAction is the Komodo Action that builds a project's release
	// tags; GitOpsProcedure is the Komodo Procedure that redeploys the
	// Stacks whose folder of the GitOps repo changed. See
	// docs/decisions/0020-trunk-releases-gitops-environments.md.
	ReleaseAction   = "urbex-release"
	GitOpsProcedure = "urbex-gitops"
	// DeployAction is the Komodo Action that runs GitOpsProcedure, one
	// run at a time: on the GitOps repo's webhook, on DeploySchedule and
	// when urbex asks (platform/komodo/deploy.ts, urbforge/urbex-cli#213).
	// DeployLatestVariable is where its runs say which is the last.
	DeployAction         = "urbex-deploy"
	DeployLatestVariable = "URBEX_DEPLOY_LATEST"
	DeploySchedule       = "0 */15 * * * *"
	// ReconcileAction is the Komodo Action that, every minute, deploys
	// again the applications that use others and are down, once what
	// they use is ready: after a wait that gave up, a reboot, a provider
	// back late. ReconcileStateVariable is where it keeps its backoffs,
	// circuit breakers and heartbeat. See platform/komodo/reconcile.ts
	// and urbforge/urbex-cli#43.
	ReconcileAction        = "urbex-reconcile"
	ReconcileStateVariable = "URBEX_RECONCILE_STATE"
	// ReconcileSchedule runs it every minute (cron, with seconds).
	ReconcileSchedule = "0 * * * * *"
)

// GraphVariable is the Komodo variable where urbex apply keeps an
// environment's graph of links, for the reconciler: URBEX_GRAPH_<PROJECT>_<ENV>.
func GraphVariable(project, env string) string {
	return "URBEX_GRAPH_" + strings.ToUpper(strings.ReplaceAll(project+"_"+env, "-", "_"))
}

// ReconcileScript is the reconciler's code: its logic, without the
// exports that only its tests need, then what drives it from Komodo.
func ReconcileScript() (string, error) {
	return komodoScript("komodo/reconcile_logic.ts", "komodo/reconcile.ts")
}

// DeployScript is the deploy Action's code: how its runs take turns, then
// what drives them from Komodo.
func DeployScript() (string, error) {
	return komodoScript("komodo/deploy_logic.ts", "komodo/deploy.ts")
}

// ReleaseScript is the release Action's code: how it reports a build,
// then what drives the builds from Komodo.
func ReleaseScript() (string, error) {
	return komodoScript("komodo/release_logic.ts", "komodo/release.ts")
}

// Scopes of the Gitea token bootstrap creates, used by the CLI and by
// Komodo, which clones repos and pushes/pulls images with it.
var cliTokenScopes = []string{"write:organization", "write:repository", "write:package"}

// Endpoints are the LAN addresses of the base services, derived from the
// deterministic static-IP allocation in urbex.platform.yaml. They are
// plain HTTP until ingress/TLS exists - see
// docs/decisions/0018-image-build-komodo-gitea-registry.md.
type Endpoints struct {
	GiteaURL  string // e.g. http://192.168.1.200:3000
	Registry  string // e.g. 192.168.1.200:3000 (Gitea's container registry)
	KomodoURL string // e.g. http://192.168.1.201:9120
	// LokiPushURL is where the LXCs' log agents send logs, e.g.
	// http://192.168.1.204:3100/loki/api/v1/push.
	LokiPushURL string
	// PrometheusWriteURL is where they send metrics (remote write).
	PrometheusWriteURL string
	// KeycloakURL is Keycloak on the LAN, e.g. http://192.168.1.203:8080.
	KeycloakURL string
	// TechnitiumURL is Technitium's API on the LAN, e.g.
	// http://192.168.1.202:5380.
	TechnitiumURL string
	// TechnitiumIP is Technitium's address: every LXC's first nameserver.
	TechnitiumIP string
	// Grafana is the observability stack's Grafana (http://host:3000).
	Grafana string
	// RegistryMirrors are the machines' Docker Hub mirrors
	// (docker.registryMirrors), for their daemon.json.
	RegistryMirrors []string
}

// InternalEndpointsFor computes the base services' endpoints by internal
// DNS name - what services are configured with, so they reach each
// other by name, never by IP (ADR-0027). EndpointsFor is the same by
// LAN address: what the CLI uses from the operator's machine, which
// needn't resolve the internal zone. TechnitiumIP stays an address: it
// is the LXCs' resolver.
func InternalEndpointsFor(cfg *platform.Config) (Endpoints, error) {
	ep, err := EndpointsFor(cfg)
	if err != nil {
		return Endpoints{}, err
	}
	name := cfg.InternalName
	return Endpoints{
		GiteaURL:           "http://" + name("git") + ":3000",
		Registry:           name("git") + ":3000",
		KomodoURL:          "http://" + name("komodo") + ":9120",
		LokiPushURL:        "http://" + name("loki") + ":3100/loki/api/v1/push",
		Grafana:            "http://" + name("grafana") + ":3000",
		PrometheusWriteURL: "http://" + name("prometheus") + ":9090/api/v1/write",
		KeycloakURL:        "http://" + name("auth") + ":8080",
		TechnitiumURL:      "http://" + name("dns") + ":5380",
		TechnitiumIP:       ep.TechnitiumIP,
		RegistryMirrors:    ep.RegistryMirrors,
	}, nil
}

// EndpointsFor computes the base services' endpoints for cfg.
func EndpointsFor(cfg *platform.Config) (Endpoints, error) {
	ips, _, err := allocateIPs(cfg)
	if err != nil {
		return Endpoints{}, err
	}
	giteaIP := ips[Hostname("gitea")]
	return Endpoints{
		GiteaURL:           "http://" + giteaIP + ":3000",
		Registry:           giteaIP + ":3000",
		KomodoURL:          "http://" + ips[Hostname("komodo")] + ":9120",
		LokiPushURL:        "http://" + ips[Hostname("observability")] + ":3100/loki/api/v1/push",
		Grafana:            "http://" + ips[Hostname("observability")] + ":3000",
		PrometheusWriteURL: "http://" + ips[Hostname("observability")] + ":9090/api/v1/write",
		KeycloakURL:        "http://" + ips[Hostname("keycloak")] + ":8080",
		TechnitiumURL:      "http://" + ips[Hostname("technitium")] + ":5380",
		TechnitiumIP:       ips[Hostname("technitium")],
		RegistryMirrors:    cfg.Docker.RegistryMirrors,
	}, nil
}

// ActionWebhook is the URL Gitea calls to run a Komodo Action on a push
// to any ref - branches and tags alike.
func (e Endpoints) ActionWebhook(action string) string {
	return e.KomodoURL + "/listener/github/action/" + action + "/__ANY__"
}

// BranchWebhook is the URL Gitea calls to run a Komodo "action" or
// "procedure" on a push to branch.
func (e Endpoints) BranchWebhook(kind, name, branch string) string {
	return e.KomodoURL + "/listener/github/" + kind + "/" + name + "/" + branch
}

// RepoURL is the http clone URL of org/repo on Gitea.
func (e Endpoints) RepoURL(org, repo string) string {
	return e.GiteaURL + "/" + url.PathEscape(org) + "/" + url.PathEscape(repo) + ".git"
}

// GiteaAPI is the subset of the Gitea client bootstrap uses.
type GiteaAPI interface {
	WaitReady(ctx context.Context, timeout time.Duration) error
	CreateToken(ctx context.Context, username, password, name string, scopes []string) (string, error)
	EnsureOrg(ctx context.Context, org string) error
	EnsureRepo(ctx context.Context, owner, name string) error
	EnsureWebhook(ctx context.Context, owner, repo, targetURL, secret, branchFilter string) error
	DeleteWebhook(ctx context.Context, owner, repo, targetURL string) error
}

// KomodoAPI is the subset of the Komodo client bootstrap uses.
type KomodoAPI interface {
	WaitReady(ctx context.Context, timeout time.Duration) error
	Login(ctx context.Context, username, password string) (string, error)
	CreateAPIKey(ctx context.Context, jwt, name string) (string, string, error)
	CreateOnboardingKey(ctx context.Context, name string) (string, error)
	EnsureGitProviderAccount(ctx context.Context, domain string, https bool, username, token string) error
	EnsureDockerRegistryAccount(ctx context.Context, domain, username, token string) error
	EnsureAction(ctx context.Context, name string, cfg komodo.ActionConfig) error
	EnsureVariable(ctx context.Context, name, value string, secret bool) error
	EnsureProcedure(ctx context.Context, name string, cfg komodo.ProcedureConfig) error
	gitopspause.Komodo
	DeleteVariable(ctx context.Context, name string) error
	DeleteResource(ctx context.Context, kind, name string) error
	WaitServers(ctx context.Context, names []string, timeout time.Duration) ([]string, error)
	TagResource(ctx context.Context, kind, name string, tags ...string) error
	EnsureStack(ctx context.Context, name string, cfg komodo.StackConfig) error
	DeployStack(ctx context.Context, name string) (*komodo.Update, error)
}

// Komodo tags (as on Grafana's labels, kind): the platform's resources
// are tagged PlatformTag, the projects' AppTag plus the project's name
// and, for an environment's, the environment.
const (
	PlatformTag = string(platform.KindPlatform) // the kinds of the service catalog
	AppTag      = string(platform.KindApp)
)

// Clients builds API clients and syncs repos; replaced by fakes in tests.
type Clients struct {
	Gitea    func(baseURL, token string) GiteaAPI
	Komodo   func(baseURL, apiKey, apiSecret string) KomodoAPI
	SyncRepo func(ctx context.Context, dir, remoteURL, token, message string) error
	// PullRepo updates a working copy from Gitea (used by Teardown); nil
	// means the real one.
	PullRepo func(ctx context.Context, dir, remoteURL, token string) error
	// AdoptRepo makes a working copy the restored forge's repo (used by
	// bootstrap --restore); nil means gitsync.Adopt.
	AdoptRepo func(ctx context.Context, dir, remoteURL, token, branch string, keep []string) error
	// Cloudflare builds the Cloudflare client; nil means the real one.
	Cloudflare func(token, accountID, zoneID string) CloudflareAPI
	// Technitium builds the Technitium client; nil means the real one.
	Technitium func(baseURL, token string) TechnitiumAPI
	// KeycloakReady waits until the Keycloak at baseURL answers, calling
	// waiting once if it doesn't yet; nil means the real wait.
	KeycloakReady func(ctx context.Context, baseURL string, waiting func()) error
}

// DefaultClients returns Clients backed by the real HTTP clients and git.
func DefaultClients() Clients {
	return Clients{
		Gitea:      func(u, t string) GiteaAPI { return forge.New(u, t) },
		Komodo:     func(u, k, s string) KomodoAPI { return komodo.New(u, k, s) },
		SyncRepo:   SyncRepo,
		PullRepo:   PullRepo,
		Technitium: func(u, t string) TechnitiumAPI { return technitium.New(u, t) },
	}
}

// ansibleSecretEnv are the secrets the base-service roles read with
// lookup('env', ...). ensureSecrets generates any that are missing.
var ansibleSecretEnv = []string{
	"URBEX_FORGE_ADMIN_PASSWORD",
	"URBEX_KOMODO_ADMIN_PASSWORD",
	"URBEX_KOMODO_DB_PASSWORD",
	"URBEX_KOMODO_JWT_SECRET",
	"URBEX_KOMODO_WEBHOOK_SECRET",
	"URBEX_TECHNITIUM_ADMIN_PASSWORD",
}

// stackSecretEnv are the secrets of the platform's Stacks from the
// GitOps repo (ADR-0027), encrypted there with SOPS - never passed to
// Ansible. ensureSecrets generates them too.
var stackSecretEnv = []string{
	"URBEX_KEYCLOAK_ADMIN_PASSWORD",
	"URBEX_KEYCLOAK_DB_PASSWORD",
	"URBEX_GRAFANA_ADMIN_PASSWORD",
}

// ensureSecrets generates any missing platform secret - the base-service
// Ansible roles' and the platform Stacks' - persisting them to
// ~/.urbex/credentials.yaml.
func ensureSecrets(creds *credentials.Credentials) error {
	generated := map[string]string{}
	for _, name := range append(append([]string{}, ansibleSecretEnv...), stackSecretEnv...) {
		if creds.Get(name) != "" {
			continue
		}
		secret, err := credentials.RandomSecret()
		if err != nil {
			return err
		}
		generated[name] = secret
	}
	if len(generated) == 0 {
		return nil
	}
	return creds.Update(func(c *credentials.Credentials) {
		for name, value := range generated {
			c.Set(name, value)
		}
	})
}

// setupPlatform wires the freshly provisioned base services together:
// a Gitea token, org and GitOps repo; a Komodo API key and the onboarding
// key project LXCs join with; Komodo's git provider and registry accounts
// pointing at Gitea; the release Action and the GitOps Procedure; the
// first push of the GitOps repo, and the webhook that makes every later
// push deploy.
func (o *Orchestrator) setupPlatform(ctx context.Context, clients Clients, gitopsRepoPath string) error {
	// ep is how urbex reaches the services from here; internal, how they
	// reach each other - what Komodo and Gitea are configured with.
	ep, err := EndpointsFor(o.Config)
	if err != nil {
		return err
	}
	internal, err := InternalEndpointsFor(o.Config)
	if err != nil {
		return err
	}
	creds := o.Credentials

	g := clients.Gitea(ep.GiteaURL, "")
	if err := g.WaitReady(ctx, 3*time.Minute); err != nil {
		return err
	}
	if creds.ForgeToken == "" {
		token, err := g.CreateToken(ctx, GiteaAdminUser, creds.ForgeAdminPassword, "urbex-cli", cliTokenScopes)
		if err != nil {
			return err
		}
		if err := creds.Update(func(c *credentials.Credentials) { c.ForgeToken = token }); err != nil {
			return fmt.Errorf("saving gitea token: %w", err)
		}
	}
	g = clients.Gitea(ep.GiteaURL, creds.ForgeToken)
	if err := g.EnsureOrg(ctx, o.Config.Git.Org); err != nil {
		return err
	}
	if err := g.EnsureRepo(ctx, o.Config.Git.Org, GitOpsRepoName); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Forgejo ready at %s (org %s).\n", ep.GiteaURL, o.Config.Git.Org)

	k := clients.Komodo(ep.KomodoURL, "", "")
	if err := k.WaitReady(ctx, 3*time.Minute); err != nil {
		return err
	}
	if creds.KomodoAPIKey == "" || creds.KomodoAPISecret == "" {
		jwt, err := k.Login(ctx, KomodoAdminUser, creds.KomodoAdminPassword)
		if err != nil {
			return err
		}
		key, secret, err := k.CreateAPIKey(ctx, jwt, "urbex-cli")
		if err != nil {
			return err
		}
		if err := creds.Update(func(c *credentials.Credentials) { c.KomodoAPIKey, c.KomodoAPISecret = key, secret }); err != nil {
			return fmt.Errorf("saving komodo api key: %w", err)
		}
	}
	k = clients.Komodo(ep.KomodoURL, creds.KomodoAPIKey, creds.KomodoAPISecret)
	if creds.KomodoOnboardingKey == "" {
		// Project LXCs' Periphery agents register themselves with this key.
		key, err := k.CreateOnboardingKey(ctx, "urbex-projects")
		if err != nil {
			return err
		}
		if err := creds.Update(func(c *credentials.Credentials) { c.KomodoOnboardingKey = key }); err != nil {
			return fmt.Errorf("saving komodo onboarding key: %w", err)
		}
	}
	if err := k.EnsureGitProviderAccount(ctx, internal.Registry, false, GiteaAdminUser, creds.ForgeToken); err != nil {
		return err
	}
	if err := k.EnsureDockerRegistryAccount(ctx, internal.Registry, GiteaAdminUser, creds.ForgeToken); err != nil {
		return err
	}

	// The two pieces of Komodo that every project shares: the Action that
	// builds main and releases and moves the environments that follow
	// main, and the Procedure that redeploys the Stacks whose folder of
	// the GitOps repo changed. The Action reaches Gitea with these.
	variables := []struct {
		name, value string
		secret      bool
	}{
		// Named for Gitea still: the Actions of existing platforms read
		// them (docs/decisions/0034-forgejo-lts-forge.md).
		{"URBEX_GITEA_URL", internal.GiteaURL, false},
		{"URBEX_GITEA_USER", GiteaAdminUser, false},
		{"URBEX_GITEA_TOKEN", creds.ForgeToken, true},
		{"URBEX_ORG", o.Config.Git.Org, false},
		// Where the reconciler sends its heartbeat and its errors, which
		// Grafana alerts on.
		{"URBEX_LOKI_PUSH_URL", internal.LokiPushURL, false},
	}
	if o.Config.Cloudflare.Enabled() {
		// What the web frontends' Stacks deploy to Cloudflare Workers with.
		variables = append(variables,
			struct {
				name, value string
				secret      bool
			}{"URBEX_CLOUDFLARE_TOKEN", creds.CloudflareToken, true},
			struct {
				name, value string
				secret      bool
			}{"URBEX_CLOUDFLARE_ACCOUNT_ID", o.Config.Cloudflare.AccountID, false},
		)
	}
	for _, v := range variables {
		if err := k.EnsureVariable(ctx, v.name, v.value, v.secret); err != nil {
			return err
		}
	}
	script, err := ReleaseScript()
	if err != nil {
		return err
	}
	if err := k.EnsureAction(ctx, ReleaseAction, komodo.ActionConfig{FileContents: script, WebhookEnabled: true}); err != nil {
		return err
	}
	reconcile, err := ReconcileScript()
	if err != nil {
		return err
	}
	if err := k.EnsureAction(ctx, ReconcileAction, komodo.ActionConfig{
		FileContents:    reconcile,
		ScheduleFormat:  "Cron",
		Schedule:        ReconcileSchedule,
		ScheduleEnabled: true,
	}); err != nil {
		return err
	}
	// The Procedure runs only through the deploy Action, never on its own:
	// a second run while one is going fails (urbforge/urbex-cli#213). An
	// older urbex ran it on its webhook and schedule.
	gitops := komodo.ProcedureConfig{
		ScheduleFormat: "Cron",
		Schedule:       DeploySchedule,
		Stages: []komodo.Stage{
			komodo.NewStage("Deploy changed stacks", "BatchDeployStackIfChanged", "pattern", []string{GitOpsStacksPattern}),
		},
	}
	if err := k.EnsureProcedure(ctx, GitOpsProcedure, gitops); err != nil {
		return err
	}
	if err := k.EnsureVariable(ctx, DeployLatestVariable, "", false); err != nil {
		return err
	}
	deploy, err := DeployScript()
	if err != nil {
		return err
	}
	// On every push to the GitOps repo (its webhook), and every 15
	// minutes regardless: the periodic run converges anything a webhook
	// missed.
	// Off while bootstrap holds it, turned on when it ends (gitops.go).
	if err := k.EnsureAction(ctx, DeployAction, komodo.ActionConfig{
		FileContents:    deploy,
		WebhookEnabled:  !o.gitopsHeld,
		ScheduleFormat:  "Cron",
		Schedule:        DeploySchedule,
		ScheduleEnabled: !o.gitopsHeld,
	}); err != nil {
		return err
	}
	o.gitopsEnsured = true
	if err := o.setupBackups(ctx, k); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "Komodo ready at %s (builder %s).\n", ep.KomodoURL, KomodoServerName)

	// Secrets in the GitOps repo are encrypted for the platform's age key.
	recipient, err := secrets.Recipient(creds.AgeKey)
	if err != nil {
		return err
	}
	if err := secrets.WriteSopsConfig(gitopsRepoPath, recipient); err != nil {
		return fmt.Errorf("writing .sops.yaml: %w", err)
	}

	if err := clients.SyncRepo(ctx, gitopsRepoPath, ep.RepoURL(o.Config.Git.Org, GitOpsRepoName), creds.ForgeToken, "urbex bootstrap"); err != nil {
		return fmt.Errorf("syncing gitops repo: %w", err)
	}
	fmt.Fprintf(o.Out, "GitOps repo pushed to %s.\n", ep.RepoURL(o.Config.Git.Org, GitOpsRepoName))

	// From now on a push to the GitOps repo is what deploys.
	hook := internal.BranchWebhook("action", DeployAction, TrunkBranch)
	if err := g.EnsureWebhook(ctx, o.Config.Git.Org, GitOpsRepoName, hook, creds.KomodoWebhookSecret, TrunkBranch); err != nil {
		return err
	}
	// The webhooks an older urbex set up go: to the Procedure, by Komodo's
	// name (ADR-0027) or, before that, by its address.
	for _, e := range []Endpoints{internal, ep} {
		if err := g.DeleteWebhook(ctx, o.Config.Git.Org, GitOpsRepoName, e.BranchWebhook("procedure", GitOpsProcedure, TrunkBranch)); err != nil {
			return err
		}
	}
	return nil
}

// SyncRepo commits every change in the repo working directory at dir
// (initializing it if needed), rebases it onto the main branch of
// remoteURL - others push there too: people, and Komodo for environments
// that follow main - and pushes it. Used to keep the GitOps repo on
// Gitea the source of truth.
func SyncRepo(ctx context.Context, dir, remoteURL, token, message string) error {
	if _, err := gitsync.CommitAll(ctx, dir, message); err != nil {
		return err
	}
	if err := gitsync.Pull(ctx, dir, remoteURL, token, TrunkBranch); err != nil {
		return err
	}
	return gitsync.Push(ctx, dir, remoteURL, token, "HEAD:refs/heads/"+TrunkBranch)
}

// PullRepo brings the repo working directory at dir up to date with the
// main branch of remoteURL.
func PullRepo(ctx context.Context, dir, remoteURL, token string) error {
	return gitsync.Pull(ctx, dir, remoteURL, token, TrunkBranch)
}

// connectPlatformServers connects the base services' LXCs to Komodo as
// Servers - Periphery on each, but Komodo's own, which already runs it -
// so Komodo monitors their containers, and tags the platform's Komodo
// resources "platform".
func (o *Orchestrator) connectPlatformServers(ctx context.Context, clients Clients, ansibleDir string, stacks []PlatformStack) error {
	// The age key: Periphery decrypts the platform Stacks' secrets with it.
	env := o.Credentials.Env("URBEX_KOMODO_ONBOARDING_KEY", "URBEX_AGE_KEY")
	args := []string{"-i", "inventory.yml", "platform-periphery.yml"}
	if err := o.Runner.Run(ctx, Command{Dir: ansibleDir, Name: "ansible-playbook", Args: args, Env: env}); err != nil {
		return fmt.Errorf("ansible-playbook platform-periphery.yml: %w", err)
	}
	ep, err := EndpointsFor(o.Config)
	if err != nil {
		return err
	}
	k := clients.Komodo(ep.KomodoURL, o.Credentials.KomodoAPIKey, o.Credentials.KomodoAPISecret)
	var servers []string
	for _, svc := range BaseServicesFor(o.Config) {
		if svc.Name != "komodo" {
			servers = append(servers, Hostname(svc.Name))
		}
	}
	if _, err := k.WaitServers(ctx, servers, 5*time.Minute); err != nil {
		return fmt.Errorf("waiting for the base services' Komodo servers: %w", err)
	}
	for _, name := range append(servers, KomodoServerName) {
		if err := k.TagResource(ctx, "Server", name, PlatformTag); err != nil {
			return err
		}
	}
	if err := adoptBootstrapServices(ctx, k); err != nil {
		return err
	}
	o.Progress.Begin(PhaseStacks)
	platformDeploys, err := o.platformStackDeploys(stacks)
	if err != nil {
		return err
	}
	telemetryDeploys, err := o.telemetryStackDeploys()
	if err != nil {
		return err
	}
	if err := o.deployStacks(ctx, k, append(platformDeploys, telemetryDeploys...)); err != nil {
		return err
	}
	// The builder (ADR-0027: every Komodo resource has a kind).
	if err := k.TagResource(ctx, "Builder", KomodoServerName, PlatformTag); err != nil {
		return err
	}
	for _, action := range []string{ReleaseAction, ReconcileAction, DeployAction} {
		if err := k.TagResource(ctx, "Action", action, PlatformTag); err != nil {
			return err
		}
	}
	return k.TagResource(ctx, "Procedure", GitOpsProcedure, PlatformTag)
}

// GitOpsStacksPattern selects the Stacks deployed from the GitOps repo -
// the environments' <project>-<service>-<env> (staging or prod), the
// platform's Keycloak, observability and tunnel, and every LXC's
// telemetry agent - for the GitOps
// Procedure: never the bootstrap services' files-on-host Stacks,
// which Komodo has never deployed and so would count as changed, and
// would redeploy - Komodo itself among them, from inside.
const GitOpsStacksPattern = `\^(.+-(staging|prod)|urbex-(keycloak|observability|tunnel|telemetry-.+))$\`

// BootstrapServices are the base services Komodo can't depend on to
// deploy themselves (ADR-0027): Technitium (every LXC resolves through
// it), Gitea (it holds the GitOps repo) and Komodo itself. Ansible
// installs them; Komodo adopts them as Stacks whose compose files are on
// their servers, so a broken redeploy is repaired by re-running
// urbex bootstrap, without Komodo or DNS.
var BootstrapServices = []string{"technitium", "gitea", "komodo"}

// BootstrapComposeDir is where Ansible writes a base service's compose
// project ("urbex") on its LXC - and where Periphery reads it, mounted at
// the same path.
const BootstrapComposeDir = "/opt/urbex"

// adoptBootstrapServices has Komodo manage the bootstrap services as
// files-on-host Stacks named after their LXCs: with the existing compose
// project's name, Komodo takes over the running containers without
// redeploying them.
func adoptBootstrapServices(ctx context.Context, k KomodoAPI) error {
	for _, svc := range BootstrapServices {
		name := Hostname(svc)
		cfg := komodo.StackConfig{
			ServerID:     name,
			FilesOnHost:  true,
			RunDirectory: BootstrapComposeDir,
			ProjectName:  "urbex",
			FilePaths:    []string{"docker-compose.yml"},
		}
		if err := k.EnsureStack(ctx, name, cfg); err != nil {
			return fmt.Errorf("adopting %s as a komodo stack: %w", svc, err)
		}
		if err := k.TagResource(ctx, "Stack", name, PlatformTag); err != nil {
			return err
		}
	}
	return nil
}
