package bootstrap

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urbforge/urbex-cli/internal/cloudflare"
	"github.com/urbforge/urbex-cli/internal/cloudflare/cloudflaretest"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/progress"
)

// withCloudflare turns Cloudflare on in o's config and points it at a fake
// Cloudflare API.
func withCloudflare(t *testing.T, o *Orchestrator) *cloudflaretest.Server {
	t.Helper()
	fake := cloudflaretest.NewServer()
	t.Cleanup(fake.Close)
	o.Config.Domain = "cubotto.net"
	o.Config.Cloudflare = platform.CloudflareConfig{
		AccountID: "acc", ZoneID: "zone", Name: "urbex", Hostnames: platform.HostnamesFlat,
		TunnelName: "urbex-platform", Access: platform.AccessConfig{Emails: []string{"me@example.com"}},
	}
	o.Credentials.CloudflareToken = "cf-token"
	o.Clients.Cloudflare = func(token, account, zone string) CloudflareAPI {
		return cloudflare.New(fake.URL, token, account, zone)
	}
	return fake
}

func TestRun_PublishesThePlatformOnCloudflare(t *testing.T) {
	dir := t.TempDir()
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	fake := withCloudflare(t, o)
	fake.IdPs = nil // a new Zero Trust organization: no login method yet

	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(fake.Tunnels) != 1 {
		t.Fatalf("expected one tunnel, got %d", len(fake.Tunnels))
	}
	var tunnelID string
	for id, tun := range fake.Tunnels {
		tunnelID = id
		if tun.Name != "urbex-platform" {
			t.Errorf("tunnel name %q", tun.Name)
		}
	}
	routes := fake.RoutesOf(tunnelID)
	want := map[string]string{
		"auth-urbex.cubotto.net":       "http://auth.urbex.cubotto.net:8080",
		"git-urbex.cubotto.net":        "http://git.urbex.cubotto.net:3000",
		"komodo-urbex.cubotto.net":     "http://komodo.urbex.cubotto.net:9120",
		"hooks-urbex.cubotto.net":      "http://hooks.urbex.cubotto.net:9120 ^/listener/",
		"dns-urbex.cubotto.net":        "http://dns.urbex.cubotto.net:5380",
		"grafana-urbex.cubotto.net":    "http://grafana.urbex.cubotto.net:3000",
		"prometheus-urbex.cubotto.net": "http://prometheus.urbex.cubotto.net:9090",
		"loki-urbex.cubotto.net":       "http://loki.urbex.cubotto.net:3100",
	}
	for h, svc := range want {
		if routes[h] != svc {
			t.Errorf("route %s = %q, want %q", h, routes[h], svc)
		}
	}
	names := fake.RecordNames()
	sort.Strings(names)
	if strings.Join(names, ",") != "auth-urbex.cubotto.net,dns-urbex.cubotto.net,git-urbex.cubotto.net,grafana-urbex.cubotto.net,hooks-urbex.cubotto.net,komodo-urbex.cubotto.net,loki-urbex.cubotto.net,prometheus-urbex.cubotto.net" {
		t.Errorf("DNS records = %v", names)
	}
	var protected []string
	for _, app := range fake.Apps {
		protected = append(protected, app["domain"].(string))
	}
	sort.Strings(protected)
	// Admin and internal UIs behind Access (ADR-0027); Keycloak's realms
	// and the webhooks stay public.
	wantProtected := "auth-urbex.cubotto.net/admin,auth-urbex.cubotto.net/realms/master,dns-urbex.cubotto.net,git-urbex.cubotto.net,grafana-urbex.cubotto.net,komodo-urbex.cubotto.net,loki-urbex.cubotto.net,prometheus-urbex.cubotto.net"
	if strings.Join(protected, ",") != wantProtected {
		t.Errorf("Access protects %v, want %s", protected, wantProtected)
	}
	if fp.variables["URBEX_CLOUDFLARE_TOKEN"] != "secret:cf-token" || fp.variables["URBEX_CLOUDFLARE_ACCOUNT_ID"] != "acc" {
		t.Errorf("Komodo needs the Cloudflare token and account for the web frontends, variables = %v", fp.variables)
	}
	if len(fake.IdPs) != 1 || fake.IdPs[0] != "onetimepin" {
		t.Errorf("expected the one-time PIN login to be enabled, got %v", fake.IdPs)
	}

	// The connector's token is its Stack's secret now, not Ansible's.
	inventory, _ := os.ReadFile(filepath.Join(dir, "ansible", "inventory.yml"))
	for _, want := range []string{"urbex_tunnel", "192.168.1.205", "keycloak_public_url: https://auth-urbex.cubotto.net"} {
		if !strings.Contains(string(inventory), want) {
			t.Errorf("inventory lacks %q:\n%s", want, inventory)
		}
	}
	tfvars, _ := os.ReadFile(filepath.Join(dir, "terraform", "base", "terraform.auto.tfvars.json"))
	if !strings.Contains(string(tfvars), `"urbex-tunnel"`) {
		t.Errorf("terraform should create the tunnel LXC:\n%s", tfvars)
	}
	for _, f := range []string{"inventory.yml"} {
		data, _ := os.ReadFile(filepath.Join(dir, "ansible", f))
		if strings.Contains(string(data), "token-of-") {
			t.Errorf("the tunnel token must not be written to %s", f)
		}
	}
}

func TestRun_WithoutCloudflareNoTunnel(t *testing.T) {
	dir := t.TempDir()
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	inventory, _ := os.ReadFile(filepath.Join(dir, "ansible", "inventory.yml"))
	tfvars, _ := os.ReadFile(filepath.Join(dir, "terraform", "base", "terraform.auto.tfvars.json"))
	if strings.Contains(string(inventory), "urbex_tunnel") || strings.Contains(string(tfvars), "urbex-tunnel") || strings.Contains(string(inventory), "keycloak_public_url") {
		t.Error("a platform without Cloudflare must have no tunnel LXC and no public Keycloak URL")
	}
}

func TestRun_CloudflareNeedsItsToken(t *testing.T) {
	o, runner, _ := newRunOrchestrator(t, &fakeProxmox{})
	withCloudflare(t, o)
	o.Credentials.CloudflareToken = ""
	err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "URBEX_CLOUDFLARE_TOKEN") || len(runner.calls) != 0 {
		t.Errorf("expected a refusal naming the token before anything runs, got %v", err)
	}
}

func TestTeardown_RemovesThePlatformFromCloudflare(t *testing.T) {
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	fake := withCloudflare(t, o)
	dir := gitopsRepo(t)
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Something else in the zone, not urbex's.
	fake.Records["theirs"] = &cloudflaretest.Record{ID: "theirs", Type: "A", Name: "www.cubotto.net"}

	if err := o.Teardown(context.Background(), TeardownOptions{GitOpsRepoPath: dir, Yes: true}); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	for _, tun := range fake.Tunnels {
		if !tun.Deleted {
			t.Errorf("tunnel %s should be deleted", tun.Name)
		}
	}
	if names := fake.RecordNames(); len(names) != 1 || names[0] != "www.cubotto.net" {
		t.Errorf("only urbex's records should be gone, left %v", names)
	}
	if len(fake.Apps) != 0 || len(fake.Policies) != 0 {
		t.Errorf("Access objects left: %d apps, %d policies", len(fake.Apps), len(fake.Policies))
	}
}

// Found on a real account: routes published before Access failed left
// Gitea and Komodo open to the internet. Access comes first, and if it
// can't be set up, nothing is published.
func TestRun_NothingPublishedWhenAccessCantBeSetUp(t *testing.T) {
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	fake := withCloudflare(t, o)
	fake.Forbidden["access/identity_providers"] = false
	fake.IdPs = nil
	// The token may list login methods but not add one.
	o.Clients.Cloudflare = func(token, account, zone string) CloudflareAPI {
		return noPINAllowed{cloudflare.New(fake.URL, token, account, zone)}
	}

	err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "One-time PIN") {
		t.Fatalf("expected a failure about the login method, got %v", err)
	}
	for id := range fake.Tunnels {
		if routes := fake.RoutesOf(id); len(routes) != 0 {
			t.Errorf("nothing may be routed without Access, got %v", routes)
		}
	}
	if names := fake.RecordNames(); len(names) != 0 {
		t.Errorf("no DNS record may exist without Access, got %v", names)
	}
}

type noPINAllowed struct{ *cloudflare.Client }

func (noPINAllowed) EnableOneTimePIN(context.Context) error {
	return &cloudflare.APIError{Status: 403}
}

// Every base service's LXC runs the telemetry agent too, labelled as the
// platform's, with its service name.
func TestRun_BaseInventoryLabelsPlatformTelemetry(t *testing.T) {
	dir := t.TempDir()
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	inventory, _ := os.ReadFile(filepath.Join(dir, "ansible", "inventory.yml"))
	for _, want := range []string{
		"urbex_kind: platform",
		"loki_push_url: http://loki.urbex.example.com:3100/loki/api/v1/push",
		"prometheus_write_url: http://prometheus.urbex.example.com:9090/api/v1/write",
		"urbex_service: gitea", "urbex_service: observability",
		// The images Komodo deploys later, pulled by the parallel play.
		"- quay.io/keycloak/keycloak:", "- docker.io/grafana/grafana:", "- docker.io/prom/prometheus:",
	} {
		if !strings.Contains(string(inventory), want) {
			t.Errorf("base inventory lacks %q:\n%s", want, inventory)
		}
	}
	playbook, _ := os.ReadFile(filepath.Join(dir, "ansible", "playbook.yml"))
	if !strings.Contains(string(playbook), "- telemetry") {
		t.Error("the base playbook should install the telemetry agent")
	}
	if !strings.Contains(string(playbook), "docker pull --quiet {{ item }}") {
		t.Error("the parallel play should pull each LXC's Stack images")
	}
}

// The base services' LXCs become Komodo Servers (Periphery, but on
// Komodo's own LXC which has it), and the platform's Komodo resources are
// tagged "platform", as on Grafana.
func TestRun_ConnectsAndTagsThePlatformInKomodo(t *testing.T) {
	dir := t.TempDir()
	o, runner, fp := newRunOrchestrator(t, &fakeProxmox{})
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	last := runner.calls[len(runner.calls)-1]
	if last.Name != "ansible-playbook" || last.Args[len(last.Args)-1] != "platform-periphery.yml" {
		t.Errorf("expected the platform-periphery playbook last, got %+v", last)
	}
	if strings.Join(fp.waitedServers, ",") != "urbex-gitea,urbex-technitium,urbex-keycloak,urbex-observability" {
		t.Errorf("waited for %v", fp.waitedServers)
	}
	for _, r := range []string{"Server urbex-gitea", "Server urbex-komodo", "Server urbex-observability", "Builder urbex-komodo", "Action urbex-release", "Action urbex-reconcile", "Action urbex-deploy", "Procedure urbex-gitops"} {
		if strings.Join(fp.tags[r], ",") != "platform" {
			t.Errorf("%s tags = %v, want platform", r, fp.tags[r])
		}
	}
	inventory, _ := os.ReadFile(filepath.Join(dir, "ansible", "inventory.yml"))
	if !strings.Contains(string(inventory), "komodo_core_address: http://komodo.urbex.example.com:9120") {
		t.Errorf("the inventory needs Komodo's address for Periphery:\n%s", inventory)
	}
}

// Prometheus' remote write and Loki's push stay internal (ADR-0027): on
// their public hostnames those paths answer 404, and the rule comes
// before the hostname's own, or cloudflared would never reach it.
func TestRun_WritePathsStayInternal(t *testing.T) {
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	fake := withCloudflare(t, o)
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var ingress []string
	for id := range fake.Tunnels {
		ingress = fake.IngressOf(id)
	}
	index := func(rule string) int {
		for i, r := range ingress {
			if r == rule {
				return i
			}
		}
		t.Fatalf("no rule %q in %v", rule, ingress)
		return -1
	}
	if index("prometheus-urbex.cubotto.net ^/api/v1/(write|otlp) -> http_status:404") > index("prometheus-urbex.cubotto.net -> http://prometheus.urbex.cubotto.net:9090") {
		t.Error("Prometheus' write block must come before its route")
	}
	if index("loki-urbex.cubotto.net ^/(loki/api/v1/push|api/prom/push|otlp/) -> http_status:404") > index("loki-urbex.cubotto.net -> http://loki.urbex.cubotto.net:3100") {
		t.Error("Loki's push block must come before its route")
	}
}

// Technitium, Gitea and Komodo become Komodo Stacks with their compose
// files on their servers (ADR-0027), adopting the running compose project
// "urbex" rather than redeploying it, tagged platform.
func TestRun_KomodoAdoptsTheBootstrapServices(t *testing.T) {
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, name := range []string{"urbex-technitium", "urbex-gitea", "urbex-komodo"} {
		cfg, ok := fp.stacks[name]
		if !ok {
			t.Errorf("no stack %s, stacks: %v", name, fp.stacks)
			continue
		}
		if cfg.ServerID != name || !cfg.FilesOnHost || cfg.RunDirectory != "/opt/urbex" || cfg.ProjectName != "urbex" || cfg.Repo != "" {
			t.Errorf("stack %s = %+v, want files on host in /opt/urbex, project urbex, on server %s", name, cfg, name)
		}
		if strings.Join(fp.tags["Stack "+name], ",") != "platform" {
			t.Errorf("stack %s tags = %v", name, fp.tags["Stack "+name])
		}
	}
	if cfg := fp.stacks["urbex-keycloak"]; cfg.FilesOnHost {
		t.Error("Keycloak isn't a bootstrap service: it comes from the GitOps repo")
	}
}

// Keycloak, the observability stack and the tunnel are Komodo Stacks from
// the GitOps repo's platform/ folder (ADR-0027): files, configuration
// and encrypted secrets written by bootstrap, deployed by Komodo, the
// secrets never in the plain configuration nor in Ansible's environment.
func TestRun_PlatformStacksFromTheGitOpsRepo(t *testing.T) {
	dir := t.TempDir()
	o, runner, fp := newRunOrchestrator(t, &fakeProxmox{})
	withCloudflare(t, o)
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, f := range []string{
		"platform/keycloak/compose.yaml", "platform/keycloak/config.env", "platform/keycloak/secrets.sops.env",
		"platform/observability/compose.yaml", "platform/observability/prometheus.yml",
		"platform/observability/grafana/dashboards/urbex-resources.json",
		"platform/observability/grafana/provisioning/datasources/urbex.yml",
		"platform/tunnel/compose.yaml", "platform/tunnel/secrets.sops.env",
	} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("missing %s in the gitops repo", f)
		}
	}
	config, _ := os.ReadFile(filepath.Join(dir, "platform/keycloak/config.env"))
	if !strings.Contains(string(config), "KC_HOSTNAME=https://auth-urbex.cubotto.net") || o.Credentials.KeycloakAdminPassword == "" || strings.Contains(string(config), o.Credentials.KeycloakAdminPassword) {
		t.Errorf("keycloak config.env: public hostname expected, no password:\n%s", config)
	}
	sec, _ := os.ReadFile(filepath.Join(dir, "platform/tunnel/secrets.sops.env"))
	if !strings.Contains(string(sec), "TUNNEL_TOKEN=token-of-") {
		t.Errorf("the tunnel's token should be its stack's secret:\n%s", sec)
	}
	for _, name := range []string{"urbex-keycloak", "urbex-observability", "urbex-tunnel"} {
		cfg := fp.stacks[name]
		if cfg.ServerID != name || cfg.RunDirectory != "platform/"+name[len("urbex-"):] || cfg.Repo != "urbex/gitops" || cfg.ProjectName != "urbex" || cfg.ComposeCmdWrapper != ComposeWrapper {
			t.Errorf("stack %s = %+v", name, cfg)
		}
		if strings.Join(fp.tags["Stack "+name], ",") != "platform" {
			t.Errorf("stack %s tags = %v", name, fp.tags["Stack "+name])
		}
	}
	// The builder's cache is pruned by a Stack on Komodo's Server, with
	// the defaults (urbforge/urbex-cli#92).
	bc := fp.stacks["urbex-build-cache"]
	if bc.ServerID != KomodoServerName || bc.RunDirectory != "platform/build-cache" || bc.ComposeCmdWrapper != "" || len(bc.ConfigFiles) != 1 {
		t.Errorf("build-cache stack = %+v", bc)
	}
	bcEnv, _ := os.ReadFile(filepath.Join(dir, "platform/build-cache/config.env"))
	for _, want := range []string{"KEEP_STORAGE=3GB", "KEEP_FOR=168h", "KEEP_EVERY=86400"} {
		if !strings.Contains(string(bcEnv), want) {
			t.Errorf("build-cache config.env lacks %s:\n%s", want, bcEnv)
		}
	}
	want := "urbex-build-cache,urbex-keycloak,urbex-observability,urbex-tunnel," +
		"urbex-telemetry-urbex-gitea,urbex-telemetry-urbex-komodo,urbex-telemetry-urbex-technitium," +
		"urbex-telemetry-urbex-keycloak,urbex-telemetry-urbex-observability,urbex-telemetry-urbex-tunnel"
	// All at once (urbforge/urbex-cli#30): in any order.
	sort.Strings(fp.deployed)
	wantSorted := strings.Split(want, ",")
	sort.Strings(wantSorted)
	if strings.Join(fp.deployed, ",") != strings.Join(wantSorted, ",") {
		t.Errorf("deployed %v", fp.deployed)
	}
	// Every LXC's telemetry agent: a Stack of its own, kind agent, its
	// config labelled with the LXC's main service.
	cfg := fp.stacks["urbex-telemetry-urbex-gitea"]
	if cfg.ServerID != "urbex-gitea" || cfg.RunDirectory != "platform/telemetry/urbex-gitea" || cfg.ProjectName != "telemetry" {
		t.Errorf("telemetry stack = %+v", cfg)
	}
	if strings.Join(fp.tags["Stack urbex-telemetry-urbex-gitea"], ",") != "agent" {
		t.Errorf("telemetry stack tags = %v", fp.tags["Stack urbex-telemetry-urbex-gitea"])
	}
	alloy, _ := os.ReadFile(filepath.Join(dir, "platform/telemetry/urbex-gitea/config.alloy"))
	for _, want := range []string{`replacement  = "platform"`, `replacement  = "gitea"`, "http://loki.urbex.cubotto.net:3100/loki/api/v1/push", `host = "urbex-gitea"`} {
		if !strings.Contains(string(alloy), want) {
			t.Errorf("config.alloy lacks %q:\n%s", want, alloy)
		}
	}
	for _, call := range runner.calls {
		for _, e := range call.Env {
			if strings.HasPrefix(e, "URBEX_KEYCLOAK_ADMIN_PASSWORD=") || strings.HasPrefix(e, "URBEX_GRAFANA_ADMIN_PASSWORD=") || strings.HasPrefix(e, "URBEX_CLOUDFLARE_TUNNEL_TOKEN=") {
				t.Errorf("%s %v gets %s: these are the Stacks' secrets now", call.Name, call.Args, strings.SplitN(e, "=", 2)[0])
			}
		}
	}
}

// The Stacks are deployed all at once: a failed one doesn't stop the
// others, and fails the bootstrap with its name (urbforge/urbex-cli#30).
func TestRun_AFailedStackDeployNamesIt(t *testing.T) {
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	fp.deployFails = map[string]bool{"urbex-observability": true}
	err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "urbex-observability") || strings.Contains(err.Error(), "urbex-keycloak") {
		t.Fatalf("Run = %v, want an error naming urbex-observability only", err)
	}
	if !slices.Contains(fp.deployed, "urbex-keycloak") || !slices.Contains(fp.deployed, "urbex-telemetry-urbex-gitea") {
		t.Errorf("the other Stacks should still be deployed: %v", fp.deployed)
	}
}

// The platform is ready once Keycloak answers: its first start takes
// minutes, and apply needs it right after (urbforge/urbex-cli#32).
func TestRun_WaitsForKeycloakBeforeThePlatformIsReady(t *testing.T) {
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	out := &bytes.Buffer{}
	o.Out = out
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(fp.keycloakWaits) != 1 || !strings.HasSuffix(fp.keycloakWaits[0], ":8080") {
		t.Errorf("waited for Keycloak at %v, want its LAN address once", fp.keycloakWaits)
	}

	o, _, fp = newRunOrchestrator(t, &fakeProxmox{})
	out.Reset()
	o.Out = out
	fp.keycloakDown = true
	err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "didn't answer within") {
		t.Fatalf("Run = %v, want Keycloak's timeout", err)
	}
	if !strings.Contains(out.String(), "Waiting for Keycloak to start") || strings.Contains(out.String(), "Platform ready") {
		t.Errorf("bootstrap should say it waits, and not call the platform ready:\n%s", out)
	}
}

// Waiting for Keycloak is a phase of its own for 'urbex status --progress':
// on a first start it is the longest one (urbforge/urbex-cli#37).
func TestRun_RecordsTheKeycloakWait(t *testing.T) {
	for _, down := range []bool{false, true} {
		o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
		fp.keycloakDown = down
		dir := t.TempDir()
		tr, err := progress.Start(dir, "bootstrap", "urbex bootstrap", Phases(o.Config))
		if err != nil {
			t.Fatal(err)
		}
		o.Progress = tr
		tr.Finish(o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}))
		run, _ := progress.Latest(dir)
		states := map[string]progress.State{}
		for _, p := range run.Phases {
			states[p.ID] = p.State
		}
		want, result := progress.Done, progress.ResultOK
		if down {
			want, result = progress.Failed, progress.ResultFailed
		}
		if states[PhaseStacks] != progress.Done || states[PhaseKeycloak] != want || run.Result != result {
			t.Errorf("Keycloak down %v: stacks %s, keycloak %s, result %s", down, states[PhaseStacks], states[PhaseKeycloak], run.Result)
		}
	}
}

// Every base service's LXC runs services of the catalog (ADR-0027): a new
// base service needs its catalog entries.
func TestBaseServicesAreInTheCatalog(t *testing.T) {
	cfg := validConfig()
	cfg.Cloudflare = platform.CloudflareConfig{AccountID: "a", ZoneID: "z", Name: "urbex"}
	for _, svc := range BaseServicesFor(cfg) {
		found := false
		for _, s := range platform.Catalog {
			found = found || s.LXC == svc.Name
		}
		if !found {
			t.Errorf("base service %s has no entry in the service catalog (internal/platform/catalog.go)", svc.Name)
		}
	}
}

// Technitium's probe (urbforge/urbex-cli#185): blackbox-exporter asks
// Technitium, at its address, for the forge's internal name, which must
// answer with the forge's address, and for an external name; Grafana
// gets Technitium and a forwarder for when it doesn't answer.
func TestRun_TechnitiumProbe(t *testing.T) {
	dir := t.TempDir()
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	env := fp.stacks["urbex-observability"].Environment
	if !strings.Contains(env, "URBEX_TECHNITIUM_IP=192.168.1.202\n") || !strings.Contains(env, "URBEX_DNS_FALLBACK=192.168.1.1\n") {
		t.Errorf("observability environment = %q", env)
	}
	data, err := os.ReadFile(filepath.Join(dir, "platform/observability/blackbox.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Modules map[string]struct {
			Prober string `yaml:"prober"`
			DNS    struct {
				QueryName string `yaml:"query_name"`
				Validate  struct {
					Match []string `yaml:"fail_if_none_matches_regexp"`
				} `yaml:"validate_answer_rrs"`
			} `yaml:"dns"`
		} `yaml:"modules"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("blackbox.yml: %v\n%s", err, data)
	}
	internal, external := cfg.Modules["dns_internal"], cfg.Modules["dns_external"]
	if internal.Prober != "dns" || internal.DNS.QueryName != o.Config.InternalName("git") || external.DNS.QueryName != DNSProbeExternal {
		t.Errorf("modules = %+v", cfg.Modules)
	}
	// The answer as blackbox-exporter prints it (miekg/dns): the forge's
	// address matches, another doesn't.
	if len(internal.DNS.Validate.Match) != 1 {
		t.Fatalf("internal validation = %v", internal.DNS.Validate.Match)
	}
	re := regexp.MustCompile(internal.DNS.Validate.Match[0])
	if !re.MatchString("git.urbex.example.com.\t300\tIN\tA\t192.168.1.200") || re.MatchString("git.urbex.example.com.\t300\tIN\tA\t192.168.1.2000") {
		t.Errorf("regexp %s", re)
	}
}

// The node's metrics (urbforge/urbex-cli#94): with the read-only token,
// pve-exporter's profile is on, reaching the node by its address, the
// token's parts in the Stack's secrets; without it, the profile is
// explicitly off.
func TestRun_NodeMetricsWithTheMonitoringToken(t *testing.T) {
	dir := t.TempDir()
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	o.Config.Proxmox.APIURL = "https://192.0.2.10:8006/api2/json"
	o.Credentials.ProxmoxMonitorToken = "urbex-monitor@pve!metrics=00000000-1111-2222-3333-444444444444"
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if env := fp.stacks["urbex-observability"].Environment; env != "COMPOSE_PROFILES=pve\nURBEX_PVE_NODE_IP=192.0.2.10\nURBEX_TECHNITIUM_IP=192.168.1.202\nURBEX_DNS_FALLBACK=192.168.1.1\n" {
		t.Errorf("observability environment = %q", env)
	}
	secrets, _ := os.ReadFile(filepath.Join(dir, "platform/observability/secrets.sops.env"))
	for _, want := range []string{"PVE_USER=urbex-monitor@pve", "PVE_TOKEN_NAME=metrics", "PVE_TOKEN_VALUE=00000000-1111-2222-3333-444444444444"} {
		if !strings.Contains(string(secrets), want) {
			t.Errorf("secrets lack %s:\n%s", want, secrets)
		}
	}
	config, _ := os.ReadFile(filepath.Join(dir, "platform/observability/config.env"))
	if strings.Contains(string(config), "00000000-1111") || !strings.Contains(string(config), "PVE_VERIFY_SSL=false") {
		t.Errorf("config.env:\n%s", config)
	}

	o2, _, fp2 := newRunOrchestrator(t, &fakeProxmox{})
	if err := o2.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run without the token: %v", err)
	}
	if env := fp2.stacks["urbex-observability"].Environment; env != "COMPOSE_PROFILES=\nURBEX_PVE_NODE_IP=\nURBEX_TECHNITIUM_IP=192.168.1.202\nURBEX_DNS_FALLBACK=192.168.1.1\n" {
		t.Errorf("without the token, environment = %q", env)
	}

	o3, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	o3.Credentials.ProxmoxMonitorToken = "not-a-token"
	if err := o3.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "proxmoxMonitorToken") {
		t.Errorf("a malformed token: %v", err)
	}
}

func TestSplitProxmoxToken(t *testing.T) {
	u, n, v, err := SplitProxmoxToken("urbex@pve!urbex=a-b=c")
	if err != nil || u != "urbex@pve" || n != "urbex" || v != "a-b=c" {
		t.Errorf("got %q %q %q %v", u, n, v, err)
	}
	for _, bad := range []string{"", "urbex@pve!urbex", "urbex!x=y", "@pve!x=y", "u@pve!=y", "u@pve!x="} {
		if _, _, _, err := SplitProxmoxToken(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Java4Shell (urbforge/urbex-cli#130): Keycloak's JVM starts without
// the Base64 intrinsic, from the Stack's config.env.
func TestRun_KeycloakWithoutBase64Intrinsics(t *testing.T) {
	dir := t.TempDir()
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	env, err := os.ReadFile(filepath.Join(dir, "platform/keycloak/config.env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "\nJAVA_OPTS_APPEND=-XX:-UseBASE64Intrinsics\n") {
		t.Errorf("keycloak config.env has no JAVA_OPTS_APPEND:\n%s", env)
	}
}

// urbforge/urbex-cli#198: Keycloak's heap is sized on its LXC's memory,
// not on the Proxmox node's, which the JVM sees in Docker on an LXC.
func TestRun_KeycloakHeapFromItsLXC(t *testing.T) {
	dir := t.TempDir()
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	env, err := os.ReadFile(filepath.Join(dir, "platform/keycloak/config.env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "\nJAVA_OPTS_KC_HEAP=-XX:MaxRAM=1536m ") {
		t.Errorf("keycloak config.env doesn't size the heap with MaxRAM:\n%s", env)
	}
}
