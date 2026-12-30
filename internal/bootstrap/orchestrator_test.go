package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urbforge/urbex-cli/internal/credentials"
	"github.com/urbforge/urbex-cli/internal/komodo"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/technitium"
)

var errProxmoxUnreachable = errors.New("proxmox unreachable")

type fakeProxmox struct {
	hostnames []string
	err       error
}

func (f *fakeProxmox) ListContainerHostnames(ctx context.Context, node string) ([]string, error) {
	return f.hostnames, f.err
}

type fakeRunner struct {
	calls []Command
	err   error
}

func (f *fakeRunner) Run(ctx context.Context, c Command) error {
	f.calls = append(f.calls, c)
	return f.err
}

func validConfig() *platform.Config {
	return &platform.Config{
		Domain: "example.com",
		Git:    platform.GitConfig{ForgeURL: "https://git.example.com", Org: "urbex"},
		Proxmox: platform.ProxmoxConfig{
			APIURL:       "https://proxmox.example.internal:8006/api2/json",
			Node:         "pve",
			StoragePool:  "local-lvm",
			LXCTemplate:  "local:vztmpl/debian-13-standard_13.1-2_amd64.tar.zst",
			SSHPublicKey: "ssh-ed25519 AAAA... test",
			VMIDBase:     9000,
			Network: platform.NetworkConfig{
				CIDR:           "192.168.1.0/24",
				Gateway:        "192.168.1.1",
				BaseHostOffset: 200,
			},
		},
	}
}

// A real age secret key (generated for these tests, used nowhere else):
// bootstrap derives the recipient of the GitOps repo's secrets from it.
const testAgeKey = "AGE-SECRET-KEY-13E9XGFYJN5M6PKTQJFHSXX3MCEZS9XT2EA88VFZ3Z3RFA3VHXGGQ6LS0RC"

func validCredentials() *credentials.Credentials {
	return &credentials.Credentials{ProxmoxToken: "pve-token", AgeKey: testAgeKey}
}

// fakePlatform records what bootstrap's platform setup phase asks of
// Gitea, Komodo, and git.
type fakePlatform struct {
	staleTechnitiumToken string            // a token Technitium refuses
	tokens               map[string]string // token name -> password used
	orgs, repos          []string
	apiKeys              int
	onboardingKeys       int
	gitAccounts          []string
	regAccounts          []string
	synced               []string            // remote URLs
	pulled               []string            // remote URLs
	tags                 map[string][]string // "Kind name" -> tags
	stacks               map[string]komodo.StackConfig
	deployed             []string
	deployFails          map[string]bool // Stacks whose deploy fails
	mu                   sync.Mutex      // Stacks are deployed concurrently
	keycloakWaits        []string        // the Keycloak URLs waited for
	keycloakDown         bool            // Keycloak never answers
	waitedServers        []string
	hooks                []string
	deletedHooks         []string
	actions              map[string]komodo.ActionConfig
	variables            map[string]string
	procedures           map[string]komodo.ProcedureConfig
	ensuredTriggers      []bool   // the deploy Action's webhook as EnsureAction set it
	triggers             []bool   // SetActionTriggers' and SetProcedureTriggers' calls
	procRunning          int      // ActionState and ProcedureState report a run in progress this many times
	procRuns             int      // the deploy Action's and the Procedure's runs
	komodoDown           bool     // the first WaitReady fails: Komodo down when bootstrap starts
	deleted              []string // "Kind name" of the resources and variables deleted
	technitiumZones      []string
	deletedZones         []string
	forwarders           []string
	records              map[string]string // zone/name -> ip
}

func (f *fakePlatform) clients() Clients {
	return Clients{
		Gitea:  func(baseURL, token string) GiteaAPI { return &fakeGitea{f} },
		Komodo: func(baseURL, key, secret string) KomodoAPI { return &fakeKomodo{f} },
		SyncRepo: func(ctx context.Context, dir, remoteURL, token, message string) error {
			f.synced = append(f.synced, remoteURL)
			return nil
		},
		PullRepo: func(ctx context.Context, dir, remoteURL, token string) error {
			f.pulled = append(f.pulled, remoteURL)
			return nil
		},
		Technitium: func(baseURL, token string) TechnitiumAPI { return &fakeTechnitium{f, token} },
		KeycloakReady: func(ctx context.Context, baseURL string, waiting func()) error {
			f.keycloakWaits = append(f.keycloakWaits, baseURL)
			if f.keycloakDown {
				waiting()
				return errors.New("keycloak at " + baseURL + " didn't answer within 15m0s")
			}
			return nil
		},
	}
}

type fakeGitea struct{ f *fakePlatform }

func (g *fakeGitea) WaitReady(ctx context.Context, timeout time.Duration) error { return nil }
func (g *fakeGitea) CreateToken(ctx context.Context, user, password, name string, scopes []string) (string, error) {
	if g.f.tokens == nil {
		g.f.tokens = map[string]string{}
	}
	g.f.tokens[name] = password
	return "token-" + name, nil
}
func (g *fakeGitea) EnsureOrg(ctx context.Context, org string) error {
	g.f.orgs = append(g.f.orgs, org)
	return nil
}
func (g *fakeGitea) EnsureRepo(ctx context.Context, owner, name string) error {
	g.f.repos = append(g.f.repos, owner+"/"+name)
	return nil
}
func (g *fakeGitea) EnsureWebhook(ctx context.Context, owner, repo, targetURL, secret, filter string) error {
	g.f.hooks = append(g.f.hooks, owner+"/"+repo+" -> "+targetURL+" ("+filter+")")
	return nil
}
func (g *fakeGitea) DeleteWebhook(ctx context.Context, owner, repo, targetURL string) error {
	g.f.deletedHooks = append(g.f.deletedHooks, owner+"/"+repo+" -> "+targetURL)
	return nil
}

type fakeTechnitium struct {
	f     *fakePlatform
	token string
}

func (d *fakeTechnitium) CreateToken(ctx context.Context, user, pass, name string) (string, error) {
	return "technitium-token", nil
}
func (d *fakeTechnitium) EnsureZone(ctx context.Context, zone string) error {
	if d.token != "" && d.token == d.f.staleTechnitiumToken {
		return technitium.ErrInvalidToken
	}
	d.f.technitiumZones = append(d.f.technitiumZones, zone)
	return nil
}
func (d *fakeTechnitium) DeleteZone(ctx context.Context, zone string) error {
	d.f.deletedZones = append(d.f.deletedZones, zone)
	return nil
}
func (d *fakeTechnitium) SetForwarders(ctx context.Context, servers []string) error {
	d.f.forwarders = servers
	return nil
}
func (d *fakeTechnitium) SetRecord(ctx context.Context, zone, name, ip string) error {
	if d.f.records == nil {
		d.f.records = map[string]string{}
	}
	d.f.records[zone+"/"+name] = ip
	return nil
}

type fakeKomodo struct{ f *fakePlatform }

func (k *fakeKomodo) WaitReady(ctx context.Context, timeout time.Duration) error {
	if k.f.komodoDown {
		k.f.komodoDown = false // up once Ansible has run
		return errors.New("komodo: connection refused")
	}
	return nil
}
func (k *fakeKomodo) Login(ctx context.Context, user, password string) (string, error) {
	return "jwt", nil
}
func (k *fakeKomodo) CreateAPIKey(ctx context.Context, jwt, name string) (string, string, error) {
	k.f.apiKeys++
	return "K_key_K", "S_secret_S", nil
}
func (k *fakeKomodo) CreateOnboardingKey(ctx context.Context, name string) (string, error) {
	k.f.onboardingKeys++
	return "O_onboarding_O", nil
}
func (k *fakeKomodo) EnsureVariable(ctx context.Context, name, value string, secret bool) error {
	if k.f.variables == nil {
		k.f.variables = map[string]string{}
	}
	if secret {
		value = "secret:" + value
	}
	k.f.variables[name] = value
	return nil
}
func (k *fakeKomodo) EnsureAction(ctx context.Context, name string, cfg komodo.ActionConfig) error {
	if k.f.actions == nil {
		k.f.actions = map[string]komodo.ActionConfig{}
	}
	k.f.actions[name] = cfg
	if name == DeployAction {
		k.f.ensuredTriggers = append(k.f.ensuredTriggers, cfg.WebhookEnabled)
	}
	return nil
}
func (k *fakeKomodo) SetActionTriggers(ctx context.Context, name string, enabled bool) error {
	cfg, ok := k.f.actions[name]
	if !ok {
		return errors.New("no action " + name)
	}
	cfg.WebhookEnabled, cfg.ScheduleEnabled = enabled, enabled
	k.f.actions[name] = cfg
	k.f.triggers = append(k.f.triggers, enabled)
	return nil
}
func (k *fakeKomodo) ActionState(ctx context.Context, name string) (bool, bool, error) {
	_, ok := k.f.actions[name]
	if ok && k.f.procRunning > 0 {
		k.f.procRunning--
		return true, true, nil
	}
	return ok, false, nil
}
func (k *fakeKomodo) StartAction(ctx context.Context, name string) error {
	if name != DeployAction {
		return errors.New("unexpected action " + name)
	}
	k.f.procRuns++
	return nil
}
func (k *fakeKomodo) EnsureProcedure(ctx context.Context, name string, cfg komodo.ProcedureConfig) error {
	if k.f.procedures == nil {
		k.f.procedures = map[string]komodo.ProcedureConfig{}
	}
	k.f.procedures[name] = cfg
	return nil
}
func (k *fakeKomodo) SetProcedureTriggers(ctx context.Context, name string, enabled bool) error {
	cfg, ok := k.f.procedures[name]
	if !ok {
		return errors.New("no procedure " + name)
	}
	cfg.WebhookEnabled, cfg.ScheduleEnabled = enabled, enabled
	k.f.procedures[name] = cfg
	k.f.triggers = append(k.f.triggers, enabled)
	return nil
}
func (k *fakeKomodo) ProcedureState(ctx context.Context, name string) (bool, bool, error) {
	_, ok := k.f.procedures[name]
	if ok && k.f.procRunning > 0 {
		k.f.procRunning--
		return true, true, nil
	}
	return ok, false, nil
}
func (k *fakeKomodo) RunProcedure(ctx context.Context, name string) error {
	k.f.procRuns++
	return nil
}
func (k *fakeKomodo) DeleteVariable(ctx context.Context, name string) error {
	delete(k.f.variables, name)
	k.f.deleted = append(k.f.deleted, "Variable "+name)
	return nil
}
func (k *fakeKomodo) DeleteResource(ctx context.Context, kind, name string) error {
	switch kind {
	case "Procedure":
		delete(k.f.procedures, name)
	case "Action":
		delete(k.f.actions, name)
	}
	k.f.deleted = append(k.f.deleted, kind+" "+name)
	return nil
}
func (k *fakeKomodo) EnsureGitProviderAccount(ctx context.Context, domain string, https bool, user, token string) error {
	k.f.gitAccounts = append(k.f.gitAccounts, domain+"|"+token)
	return nil
}
func (k *fakeKomodo) EnsureDockerRegistryAccount(ctx context.Context, domain, user, token string) error {
	k.f.regAccounts = append(k.f.regAccounts, domain+"|"+token)
	return nil
}

// newRunOrchestrator returns an Orchestrator with fake Proxmox, runner,
// and platform clients, and points HOME at a temp dir so generated
// credentials never touch the real ~/.urbex.
func newRunOrchestrator(t *testing.T, proxmox *fakeProxmox) (*Orchestrator, *fakeRunner, *fakePlatform) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	runner := &fakeRunner{}
	fp := &fakePlatform{}
	return &Orchestrator{
		Config:      validConfig(),
		Credentials: validCredentials(),
		Proxmox:     proxmox,
		Runner:      runner,
		Out:         &bytes.Buffer{},
		Clients:     fp.clients(),
		Secrets:     plainSecrets{},
	}, runner, fp
}

// plainSecrets writes "secrets" as KEY=value, in plaintext: tests have no
// sops.
type plainSecrets struct{}

func (plainSecrets) Write(_ context.Context, path string, values map[string]string) error {
	return os.WriteFile(path, []byte(renderEnv(values)), 0o600)
}

func TestRun_DryRun_MaterializesAssetsWithoutExecuting(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeRunner{}

	o := &Orchestrator{
		Config:      validConfig(),
		Credentials: validCredentials(),
		Proxmox:     &fakeProxmox{},
		Runner:      runner,
		Out:         &bytes.Buffer{},
	}

	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir, DryRun: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(runner.calls) != 0 {
		t.Errorf("expected no commands run in dry-run mode, got: %+v", runner.calls)
	}

	for _, want := range []string{
		"terraform/base/main.tf",
		"terraform/modules/lxc/main.tf",
		"terraform/base/terraform.auto.tfvars.json",
		"ansible/playbook.yml",
		"ansible/inventory.yml",
	} {
		if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
			t.Errorf("expected %s to be materialized: %v", want, err)
		}
	}
}

func TestRun_ExecutesTerraformThenAnsible(t *testing.T) {
	dir := t.TempDir()
	o, runner, _ := newRunOrchestrator(t, &fakeProxmox{})

	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(runner.calls) != 4 {
		t.Fatalf("expected 4 commands (terraform init, terraform apply, ansible-playbook twice), got %d: %+v", len(runner.calls), runner.calls)
	}

	want := [][2]string{
		{"terraform", "init"},
		{"terraform", "apply"},
		{"ansible-playbook", "-i"},
	}
	for i, w := range want {
		if runner.calls[i].Name != w[0] || runner.calls[i].Args[0] != w[1] {
			t.Errorf("call %d = %s %v, want starting with %s %s", i, runner.calls[i].Name, runner.calls[i].Args, w[0], w[1])
		}
	}

	foundToken := false
	for _, e := range runner.calls[0].Env {
		if e == "TF_VAR_proxmox_api_token=pve-token" {
			foundToken = true
		}
	}
	if !foundToken {
		t.Errorf("expected TF_VAR_proxmox_api_token in terraform init env, got: %v", runner.calls[0].Env)
	}
}

func TestRun_MissingCredentials(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeRunner{}

	o := &Orchestrator{
		Config:      validConfig(),
		Credentials: &credentials.Credentials{},
		Proxmox:     &fakeProxmox{},
		Runner:      runner,
		Out:         &bytes.Buffer{},
	}

	err := o.Run(context.Background(), Options{GitOpsRepoPath: dir})
	if err == nil {
		t.Fatal("expected an error for missing credentials")
	}
	if len(runner.calls) != 0 {
		t.Errorf("expected no commands run when credentials are missing, got: %+v", runner.calls)
	}
}

func TestRun_InvalidConfig(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeRunner{}

	o := &Orchestrator{
		Config:      &platform.Config{},
		Credentials: validCredentials(),
		Proxmox:     &fakeProxmox{},
		Runner:      runner,
		Out:         &bytes.Buffer{},
	}

	err := o.Run(context.Background(), Options{GitOpsRepoPath: dir})
	if err == nil {
		t.Fatal("expected an error for an invalid platform config")
	}
}

func TestRun_ExistingUntrackedContainerAborts(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeRunner{}

	o := &Orchestrator{
		Config:      validConfig(),
		Credentials: validCredentials(),
		Proxmox:     &fakeProxmox{hostnames: []string{"urbex-gitea"}},
		Runner:      runner,
		Out:         &bytes.Buffer{},
	}

	err := o.Run(context.Background(), Options{GitOpsRepoPath: dir})
	if err == nil {
		t.Fatal("expected an error when a base-service hostname exists without local terraform state")
	}
	if len(runner.calls) != 0 {
		t.Errorf("expected no commands run when aborting on an untracked existing container, got: %+v", runner.calls)
	}
}

func TestRun_ExistingTrackedContainerProceeds(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "terraform", "base")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "terraform.tfstate"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("write state file: %v", err)
	}

	o, runner, _ := newRunOrchestrator(t, &fakeProxmox{hostnames: []string{"urbex-gitea"}})

	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(runner.calls) != 4 {
		t.Errorf("expected provisioning to proceed when the existing container is already tracked, got %d calls", len(runner.calls))
	}
}

func TestRun_ProxmoxCheckFails(t *testing.T) {
	dir := t.TempDir()
	runner := &fakeRunner{}

	o := &Orchestrator{
		Config:      validConfig(),
		Credentials: validCredentials(),
		Proxmox:     &fakeProxmox{err: errProxmoxUnreachable},
		Runner:      runner,
		Out:         &bytes.Buffer{},
	}

	err := o.Run(context.Background(), Options{GitOpsRepoPath: dir})
	if err == nil {
		t.Fatal("expected an error when the Proxmox pre-flight check fails")
	}
}

func TestRun_SetsUpGiteaAndKomodoAndPushesGitOpsRepo(t *testing.T) {
	dir := t.TempDir()
	o, runner, fp := newRunOrchestrator(t, &fakeProxmox{})

	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	creds := o.Credentials
	if creds.ForgeAdminPassword == "" || creds.KomodoDBPassword == "" || creds.KeycloakAdminPassword == "" || creds.TechnitiumAdminPassword == "" {
		t.Errorf("expected platform secrets to be generated, got %+v", creds)
	}
	if creds.TechnitiumToken != "technitium-token" {
		t.Errorf("expected the technitium token to be minted and stored, got %q", creds.TechnitiumToken)
	}
	if len(fp.technitiumZones) != 1 || fp.technitiumZones[0] != "urbex.example.com" {
		t.Errorf("expected the platform's subdomain as the internal DNS zone, got %v", fp.technitiumZones)
	}
	ips, _, _ := allocateIPs(o.Config)
	for name, host := range map[string]string{"git": "urbex-gitea", "dns": "urbex-technitium", "auth": "urbex-keycloak", "hooks": "urbex-komodo", "loki": "urbex-observability"} {
		if got := fp.records["urbex.example.com/"+name+".urbex.example.com"]; got != ips[host] {
			t.Errorf("record %s = %q, want %s's address %q", name, got, host, ips[host])
		}
	}
	if len(fp.forwarders) == 0 {
		t.Error("expected technitium's forwarders to be set")
	}
	if len(fp.deletedZones) != 1 || fp.deletedZones[0] != "example.com" {
		t.Errorf("expected the old domain-named zone to be deleted, got %v", fp.deletedZones)
	}
	ansible := runner.calls[2]
	env := strings.Join(ansible.Env, "\n")
	for _, want := range []string{"URBEX_FORGE_ADMIN_PASSWORD=" + creds.ForgeAdminPassword, "URBEX_KOMODO_JWT_SECRET=" + creds.KomodoJWTSecret} {
		if !strings.Contains(env, want) {
			t.Errorf("expected %q in ansible env", want)
		}
	}
	if strings.Contains(env, "pve-token") {
		t.Error("the proxmox token must not be passed to ansible")
	}

	if fp.tokens["urbex-cli"] != creds.ForgeAdminPassword || len(fp.tokens) != 1 {
		t.Errorf("expected exactly the cli token, created with the admin password, got %v", fp.tokens)
	}
	if creds.ForgeToken != "token-urbex-cli" || creds.KomodoOnboardingKey != "O_onboarding_O" {
		t.Errorf("token/onboarding key not stored in credentials: %+v", creds)
	}
	if creds.KomodoAPIKey != "K_key_K" || creds.KomodoAPISecret != "S_secret_S" {
		t.Errorf("komodo api key not stored: %+v", creds)
	}
	if strings.Join(fp.repos, ",") != "urbex/gitops" {
		t.Errorf("expected the gitops repo in the default org, got %v", fp.repos)
	}
	// Komodo reaches Gitea by name (ADR-0027); urbex, from here, by
	// address: .200 in validConfig's network.
	if len(fp.regAccounts) != 1 || fp.regAccounts[0] != "git.urbex.example.com:3000|token-urbex-cli" {
		t.Errorf("unexpected registry accounts %v", fp.regAccounts)
	}
	if len(fp.gitAccounts) != 1 || fp.gitAccounts[0] != "git.urbex.example.com:3000|token-urbex-cli" {
		t.Errorf("unexpected git provider accounts %v", fp.gitAccounts)
	}
	if strings.Join(fp.synced, ",") != "http://192.168.1.200:3000/urbex/gitops.git" {
		t.Errorf("unexpected gitops push targets %v", fp.synced)
	}

	// What every project shares: the Action that builds release tags and
	// the Procedure that deploys from the GitOps repo, on its webhook and
	// on a schedule.
	action := fp.actions["urbex-release"]
	if !action.WebhookEnabled || !strings.Contains(action.FileContents, "refs") || !strings.Contains(action.FileContents, "RunBuild") {
		t.Errorf("expected the release action with its script, got %+v", action)
	}
	if fp.variables["URBEX_GITEA_URL"] != "http://git.urbex.example.com:3000" || fp.variables["URBEX_GITEA_TOKEN"] != "secret:token-urbex-cli" ||
		fp.variables["URBEX_ORG"] != "urbex" || fp.variables["URBEX_GITEA_USER"] != "urbex-admin" {
		t.Errorf("unexpected komodo variables for the release action: %v", fp.variables)
	}
	proc := fp.procedures["urbex-gitops"]
	if proc.WebhookEnabled || proc.ScheduleEnabled || len(proc.Stages) != 1 {
		t.Fatalf("unexpected gitops procedure %+v: only the deploy Action runs it", proc)
	}
	deploy := fp.actions["urbex-deploy"]
	if !deploy.WebhookEnabled || !deploy.ScheduleEnabled || deploy.Schedule == "" || !strings.Contains(deploy.FileContents, `const PROCEDURE = "urbex-gitops"`) {
		t.Errorf("unexpected deploy action %+v", deploy)
	}
	if v, ok := fp.variables[DeployLatestVariable]; !ok || v != "" || !strings.Contains(deploy.FileContents, `"`+DeployLatestVariable+`"`) {
		t.Errorf("the deploy action needs the variable %s, got %q, %v", DeployLatestVariable, v, ok)
	}
	exec := proc.Stages[0].Executions[0].Execution
	if exec.Type != "BatchDeployStackIfChanged" || exec.Params["pattern"] != GitOpsStacksPattern {
		t.Errorf("expected the procedure to redeploy changed stacks, got %+v", exec)
	}
	const hook = "urbex/gitops -> http://komodo.urbex.example.com:9120/listener/github/action/urbex-deploy/main (main)"
	if len(fp.hooks) != 1 || fp.hooks[0] != hook {
		t.Errorf("unexpected webhooks %v", fp.hooks)
	}
	// The webhooks an older urbex set up, to the Procedure, go.
	const oldHook = "urbex/gitops -> http://%s:9120/listener/github/procedure/urbex-gitops/main"
	if want := []string{fmt.Sprintf(oldHook, "komodo.urbex.example.com"), fmt.Sprintf(oldHook, "192.168.1.201")}; !reflect.DeepEqual(fp.deletedHooks, want) {
		t.Errorf("removed webhooks %v, want %v", fp.deletedHooks, want)
	}
	sopsConfig, err := os.ReadFile(filepath.Join(dir, ".sops.yaml"))
	if err != nil || !strings.Contains(string(sopsConfig), "age: age1") {
		t.Errorf("expected .sops.yaml with the age recipient (%v):\n%s", err, sopsConfig)
	}
	if strings.Contains(string(sopsConfig), "AGE-SECRET-KEY") {
		t.Error("the age secret key must never be written to the gitops repo")
	}

	inventory, err := os.ReadFile(filepath.Join(dir, "ansible", "inventory.yml"))
	if err != nil {
		t.Fatal(err)
	}
	// The addresses ADR-0027 allows: the LXCs' own and their resolvers.
	ip := regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	for _, line := range strings.Split(string(inventory), "\n") {
		if !strings.Contains(line, "ansible_host:") && !strings.Contains(line, "urbex_nameservers:") && ip.MatchString(line) {
			t.Errorf("inventory holds an address (ADR-0027): %q", line)
		}
	}
	if !strings.Contains(string(inventory), "gitea_registry: git.urbex.example.com:3000") {
		t.Errorf("expected gitea_registry in inventory vars:\n%s", inventory)
	}
	if strings.Contains(string(inventory), creds.ForgeAdminPassword) {
		t.Error("secrets must never be written to the inventory")
	}

	// Re-running keeps existing secrets and tokens instead of rotating them.
	password, token := creds.ForgeAdminPassword, creds.ForgeToken
	technitiumPassword, technitiumToken := creds.TechnitiumAdminPassword, creds.TechnitiumToken
	fp.tokens, fp.apiKeys, fp.onboardingKeys = nil, 0, 0
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if creds.ForgeAdminPassword != password || creds.ForgeToken != token || len(fp.tokens) != 0 || fp.apiKeys != 0 || fp.onboardingKeys != 0 {
		t.Errorf("expected no secret/token rotation on re-run (tokens=%v apiKeys=%d onboardingKeys=%d)", fp.tokens, fp.apiKeys, fp.onboardingKeys)
	}
	if creds.TechnitiumAdminPassword != technitiumPassword || creds.TechnitiumToken != technitiumToken {
		t.Errorf("expected no technitium secret/token rotation on re-run, got password changed=%v token changed=%v",
			creds.TechnitiumAdminPassword != technitiumPassword, creds.TechnitiumToken != technitiumToken)
	}
	// EnsureZone itself is idempotent on Technitium's side (tolerates
	// "already exists"); urbex calls it every run regardless.
	if len(fp.technitiumZones) != 2 {
		t.Errorf("expected EnsureZone called on every run, got %v", fp.technitiumZones)
	}
}

func TestRun_RejectsAMalformedAgeKeyBeforeProvisioning(t *testing.T) {
	dir := t.TempDir()
	o, runner, _ := newRunOrchestrator(t, &fakeProxmox{})
	o.Credentials.AgeKey = "not-an-age-key"

	err := o.Run(context.Background(), Options{GitOpsRepoPath: dir})
	if err == nil || !strings.Contains(err.Error(), "URBEX_AGE_KEY") {
		t.Fatalf("expected an age key error, got %v", err)
	}
	if len(runner.calls) != 0 {
		t.Errorf("expected nothing to be provisioned with a malformed age key, got %+v", runner.calls)
	}
}

func (k *fakeKomodo) WaitServers(ctx context.Context, names []string, timeout time.Duration) ([]string, error) {
	k.f.waitedServers = append(k.f.waitedServers, names...)
	return nil, nil
}
func (k *fakeKomodo) EnsureStack(ctx context.Context, name string, cfg komodo.StackConfig) error {
	if k.f.stacks == nil {
		k.f.stacks = map[string]komodo.StackConfig{}
	}
	k.f.stacks[name] = cfg
	return nil
}
func (k *fakeKomodo) DeployStack(ctx context.Context, name string) (*komodo.Update, error) {
	k.f.mu.Lock()
	defer k.f.mu.Unlock()
	k.f.deployed = append(k.f.deployed, name)
	return &komodo.Update{Success: !k.f.deployFails[name]}, nil
}
func (k *fakeKomodo) TagResource(ctx context.Context, kind, name string, tags ...string) error {
	if k.f.tags == nil {
		k.f.tags = map[string][]string{}
	}
	k.f.tags[kind+" "+name] = tags
	return nil
}

// A platform created by urbex 0.1.0 runs Gitea 1.24, whose database
// Forgejo can't open (urbforge/urbex-cli#116): bootstrap refuses before
// it changes anything, and says how to move on.
func TestRun_RefusesAPlatformStillOnGitea(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"terraform/base/terraform.tfstate", "platform/gitea/compose.yaml"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "terraform/base/terraform.tfstate"), []byte("{}"), 0o644)
	compose := "services:\n  gitea:\n    image: gitea/gitea:1.24\n    restart: unless-stopped\n"
	os.WriteFile(filepath.Join(dir, "platform/gitea/compose.yaml"), []byte(compose), 0o644)

	o, runner, _ := newRunOrchestrator(t, &fakeProxmox{hostnames: []string{"urbex-gitea", "urbex-komodo"}})
	err := o.Run(context.Background(), Options{GitOpsRepoPath: dir})
	if !errors.Is(err, ErrPlatformRunsGitea) {
		t.Fatalf("Run: %v, want ErrPlatformRunsGitea", err)
	}
	for _, want := range []string{"gitea/gitea:1.24", "urbex 0.1.0", "urbex teardown", "urbex destroy", "back them up", "Upgrading"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error doesn't say %q:\n%v", want, err)
		}
	}
	if len(runner.calls) != 0 {
		t.Errorf("ran %v before refusing", runner.calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "ansible")); err == nil {
		t.Error("materialized the assets before refusing")
	}

	// The same platform on Forgejo goes on.
	os.WriteFile(filepath.Join(dir, "platform/gitea/compose.yaml"), []byte("services:\n  gitea:\n    image: codeberg.org/forgejo/forgejo:15.0.11@sha256:5d05\n"), 0o644)
	if err := refuseGiteaPlatform(dir); err != nil {
		t.Errorf("a Forgejo platform refused: %v", err)
	}
	// So does a platform without the copy (a new one).
	if err := refuseGiteaPlatform(t.TempDir()); err != nil {
		t.Errorf("no compose copy refused: %v", err)
	}
	if err := refuseGiteaPlatform(dir + "/nope"); err != nil {
		t.Error(err)
	}
	for _, img := range []string{"docker.io/gitea/gitea:1.24", "gitea/gitea@sha256:abcd"} {
		os.WriteFile(filepath.Join(dir, "platform/gitea/compose.yaml"), []byte("services:\n  gitea:\n    image: "+img+"\n"), 0o644)
		if !errors.Is(refuseGiteaPlatform(dir), ErrPlatformRunsGitea) {
			t.Errorf("%s not refused", img)
		}
	}
}

func TestObservabilityStack_Timezone(t *testing.T) {
	for zone, want := range map[string]string{"": "", "Europe/Rome": "Europe/Rome"} {
		cfg := validConfig()
		cfg.Timezone = zone
		st, err := (&Orchestrator{Config: cfg, Credentials: &credentials.Credentials{}}).observabilityStack()
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Config["GF_DATE_FORMATS_DEFAULT_TIMEZONE"]; got != want {
			t.Errorf("zone %q: Grafana's is %q", zone, got)
		}
	}
}
