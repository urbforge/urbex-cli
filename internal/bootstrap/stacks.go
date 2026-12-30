package bootstrap

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/urbforge/urbex-cli/internal/platform"
	assets "github.com/urbforge/urbex-cli/platform"

	"github.com/urbforge/urbex-cli/internal/komodo"
	"github.com/urbforge/urbex-cli/internal/secrets"
)

// SecretWriter writes a secrets file encrypted for the platform's age key
// (secrets.Store; a fake in tests, which have no sops).
type SecretWriter interface {
	Write(ctx context.Context, path string, values map[string]string) error
}

// PlatformStack is a platform service Komodo deploys from the GitOps repo
// like a project service (ADR-0027): its folder platform/<Dir>/, with the
// files of urbex-cli's platform/stacks/<Dir>, a config.env and a
// secrets.sops.env; the Stack Name runs on the Server of the same name.
type PlatformStack struct {
	Name, Dir string
	// Server is the Komodo Server it runs on; "" is the Server of the
	// same name as the Stack (its own LXC).
	Server  string
	Config  map[string]string
	Secrets map[string]string
	// Generated are files urbex writes besides the embedded ones, by
	// their path in the Stack's folder; a path mapped to "" is removed,
	// so that a file no longer wanted doesn't stay behind.
	Generated map[string]string
	// Environment is the Stack's .env, for compose itself (profiles,
	// interpolation), set in Komodo; "" leaves it empty.
	Environment string
	// ProjectName is the compose project; "" is "urbex", the base
	// services' own.
	ProjectName string
	// After deploys it once the others are up: it reads their volumes,
	// which their first deploy creates (a backup Stack and its service's
	// dumps).
	After bool
}

// ComposeWrapper is the command every Stack deployed from the GitOps repo
// runs `docker compose up` through: a script on the LXC (Ansible role
// sops-tools) that decrypts the Stack's secrets, if it has any, for the
// duration of the command.
const ComposeWrapper = "/opt/urbex/bin/urbex-compose [[COMPOSE_COMMAND]]"

// StackFilesVar is the variable of a platform Stack's config.env that
// holds the hash of the Stack's files.
const StackFilesVar = "URBEX_STACK_FILES"

// PlatformStacksDir is the GitOps repo's folder of the platform's Stacks.
const PlatformStacksDir = "platform"

// platformStacks are the platform services deployed from the GitOps
// repo: Keycloak, the observability stack and, with Cloudflare, the
// tunnel, whose connector token is tunnelToken.
func (o *Orchestrator) platformStacks(tunnelToken string) ([]PlatformStack, error) {
	// Keycloak runs in production mode on its own PostgreSQL, in the same
	// Stack (urbex-cli#36). Both containers read config.env and the
	// secrets: KC_* configure Keycloak, POSTGRES_* the database.
	keycloak := map[string]string{
		"KC_DB":                       "postgres",
		"KC_DB_URL":                   "jdbc:postgresql://postgres:5432/" + keycloakDBName,
		"KC_DB_USERNAME":              keycloakDBUser,
		"POSTGRES_DB":                 keycloakDBName,
		"POSTGRES_USER":               keycloakDBUser,
		"KC_BOOTSTRAP_ADMIN_USERNAME": "admin",
		// Java4Shell (CVE-2026-114938, urbforge/urbex-cli#130): OpenJDK's
		// Base64 intrinsic on CPUs with AVX-512 VBMI corrupts memory, and
		// Keycloak decodes Base64 before login. Off until a fixed image;
		// kc.sh appends it to the JVM's options.
		"JAVA_OPTS_APPEND": JavaMitigationFlags,
		// The heap from the Keycloak LXC's memory, not the node's
		// (urbforge/urbex-cli#198): see keycloakHeap.
		"JAVA_OPTS_KC_HEAP": keycloakHeap,
		// Production mode wants HTTPS; TLS ends before Keycloak - at
		// Cloudflare, or nowhere on the LAN.
		"KC_HTTP_ENABLED": "true",
		// Logs worth having in Loki: every request, and logins at INFO.
		"KC_HTTP_ACCESS_LOG_ENABLED":                         "true",
		"KC_SPI_EVENTS_LISTENER_JBOSS_LOGGING_SUCCESS_LEVEL": "info",
	}
	if pub := PublicEndpointsFor(o.Config); pub.Keycloak != "" {
		// Public through the platform's tunnel (ADR-0022): the issuer users
		// and apps see; services inside may use the internal name for
		// back-channel calls.
		keycloak["KC_HOSTNAME"] = "https://" + pub.Keycloak
		keycloak["KC_HOSTNAME_BACKCHANNEL_DYNAMIC"] = "true"
		keycloak["KC_PROXY_HEADERS"] = "xforwarded"
	} else {
		// On the LAN only: no fixed hostname, the URL each request comes
		// in on - by IP or internal name - is the issuer.
		keycloak["KC_HOSTNAME_STRICT"] = "false"
	}
	stacks := []PlatformStack{
		{Name: Hostname("keycloak"), Dir: "keycloak", Config: keycloak,
			Secrets: map[string]string{
				"KC_BOOTSTRAP_ADMIN_PASSWORD": o.Credentials.KeycloakAdminPassword,
				"KC_DB_PASSWORD":              o.Credentials.KeycloakDBPassword,
				"POSTGRES_PASSWORD":           o.Credentials.KeycloakDBPassword,
			}},
	}
	observability, err := o.observabilityStack()
	if err != nil {
		return nil, err
	}
	stacks = append(stacks, observability)
	if o.Config.Cloudflare.Enabled() {
		stacks = append(stacks, PlatformStack{Name: Hostname(TunnelService.Name), Dir: "tunnel", Config: map[string]string{},
			Secrets: map[string]string{"TUNNEL_TOKEN": tunnelToken}})
	}
	// The builder's cache, pruned on Komodo's LXC (urbforge/urbex-cli#92).
	bc := o.Config.Komodo.BuildCache.WithDefaults()
	every, _ := time.ParseDuration(bc.Every) // validated
	stacks = append(stacks, PlatformStack{Name: Hostname("build-cache"), Dir: "build-cache", Server: KomodoServerName,
		Config: map[string]string{
			"KEEP_STORAGE": bc.KeepStorage,
			"KEEP_FOR":     bc.KeepFor,
			"KEEP_EVERY":   fmt.Sprint(int(every.Seconds())),
		}})
	if o.filesReady {
		stacks = append(stacks, o.fileBackupStacks()...)
	}
	return stacks, nil
}

// SplitProxmoxToken splits an API token, "user@realm!name=secret", into
// the user, the token's name and its secret.
func SplitProxmoxToken(token string) (user, name, value string, err error) {
	id, value, ok := strings.Cut(token, "=")
	user, name, ok2 := strings.Cut(id, "!")
	if !ok || !ok2 || user == "" || name == "" || value == "" || strings.Index(user, "@") < 1 {
		return "", "", "", fmt.Errorf("not a Proxmox API token: expected user@realm!name=secret")
	}
	return user, name, value, nil
}

// nodeIP is the address of the Proxmox API's host, resolved if it is a
// name.
func nodeIP(apiURL string) (string, error) {
	u, err := url.Parse(apiURL)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("proxmox.apiUrl %q has no host", apiURL)
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		return ip.String(), nil
	}
	ips, err := net.LookupIP(u.Hostname())
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("resolving the Proxmox node %s: %v", u.Hostname(), err)
	}
	return ips[0].String(), nil
}

// observabilityStack is Prometheus, Loki and Grafana; with
// observability.alerts, Grafana also sends Urbex's alerts to its channels
// (urbforge/urbex-cli#95), and its links point to its own address; with
// the node's read-only token, pve-exporter reads the node's metrics
// (urbforge/urbex-cli#94).
func (o *Orchestrator) observabilityStack() (PlatformStack, error) {
	ep, err := EndpointsFor(o.Config)
	if err != nil {
		return PlatformStack{}, err
	}
	forge, err := url.Parse(ep.GiteaURL)
	if err != nil {
		return PlatformStack{}, err
	}
	st := PlatformStack{Name: Hostname("observability"), Dir: "observability", Config: map[string]string{},
		Secrets: map[string]string{"GF_SECURITY_ADMIN_PASSWORD": o.Credentials.GrafanaAdminPassword},
		Generated: map[string]string{AlertsProvisioningFile: "",
			BlackboxFile: BlackboxConfig(o.Config.InternalName("git"), forge.Hostname(), DNSProbeExternal)}}
	// Technitium for blackbox-exporter and Grafana, and a forwarder for
	// Grafana when it doesn't answer (urbforge/urbex-cli#185).
	dnsEnv := "URBEX_TECHNITIUM_IP=" + ep.TechnitiumIP + "\nURBEX_DNS_FALLBACK=" + o.Config.DNSForwarders()[0] + "\n"
	// Written even without the node's token, so that removing it turns
	// the exporter off.
	st.Environment = "COMPOSE_PROFILES=\nURBEX_PVE_NODE_IP=\n" + dnsEnv
	if tz := o.Config.Timezone; tz != "" {
		// What the dashboards show, for who doesn't choose another.
		st.Config["GF_DATE_FORMATS_DEFAULT_TIMEZONE"] = tz
	}
	file, secrets, err := AlertsProvisioning(o.Config.Observability.Alerts, o.Credentials)
	if err != nil {
		return st, err
	}
	if file != "" {
		st.Generated[AlertsProvisioningFile] = file
		for k, v := range secrets {
			st.Secrets[k] = v
		}
		st.Config["GF_SERVER_ROOT_URL"] = GrafanaURL(o.Config)
	}
	// The node's metrics, with its read-only token (urbforge/urbex-cli#94).
	if o.Credentials.ProxmoxMonitorToken == "" {
		return st, nil
	}
	user, name, value, err := SplitProxmoxToken(o.Credentials.ProxmoxMonitorToken)
	if err != nil {
		return st, fmt.Errorf("proxmoxMonitorToken: %w", err)
	}
	ip, err := nodeIP(o.Config.Proxmox.APIURL)
	if err != nil {
		return st, err
	}
	st.Secrets["PVE_USER"], st.Secrets["PVE_TOKEN_NAME"], st.Secrets["PVE_TOKEN_VALUE"] = user, name, value
	// The exporter reaches the node as pve-node, so its certificate's name
	// never matches; the node's is self-signed anyway, and the token only
	// reads.
	st.Config["PVE_VERIFY_SSL"] = "false"
	st.Environment = "COMPOSE_PROFILES=pve\nURBEX_PVE_NODE_IP=" + ip + "\n" + dnsEnv
	return st, nil
}

// BlackboxFile is blackbox-exporter's configuration in the observability
// Stack's folder: what it asks Technitium (urbforge/urbex-cli#185).
const BlackboxFile = "blackbox.yml"

// BlackboxConfig is blackbox-exporter's configuration: the internal name
// it asks Technitium for, which must answer with forgeIP, and the
// external one, which Technitium forwards. Prometheus' job technitium
// uses the two modules.
func BlackboxConfig(internalName, forgeIP, externalName string) string {
	return fmt.Sprintf(`# Generated by urbex bootstrap (Stack urbex-observability) - do not edit.
# What blackbox-exporter asks Technitium, every LXC's only nameserver
# (urbforge/urbex-cli#185).
modules:
  dns_internal:
    prober: dns
    timeout: 5s
    dns:
      query_name: %q
      query_type: A
      preferred_ip_protocol: ip4
      ip_protocol_fallback: false
      valid_rcodes: [NOERROR]
      validate_answer_rrs:
        fail_if_none_matches_regexp: [%q]
  dns_external:
    prober: dns
    timeout: 5s
    dns:
      query_name: %q
      query_type: A
      preferred_ip_protocol: ip4
      ip_protocol_fallback: false
      valid_rcodes: [NOERROR]
      validate_answer_rrs:
        fail_if_none_matches_regexp: ['.*\sIN\sA\s.*']
`, internalName, `.*\sIN\sA\s`+regexp.QuoteMeta(forgeIP)+`$`, externalName)
}

// GrafanaURL is the address the alerts link to: Grafana behind Access with
// Cloudflare, else its internal name, on the LAN or the VPN.
func GrafanaURL(cfg *platform.Config) string {
	if host := PublicEndpointsFor(cfg).Grafana; host != "" {
		return "https://" + host + "/"
	}
	return "http://" + cfg.InternalName("grafana") + ":3000/"
}

// JavaMitigationFlags are the JVM flags every JVM Urbex runs gets:
// Keycloak, and the images of `runtime: java` (platform/dockerfiles).
// -XX:-UseBASE64Intrinsics turns off the Base64 intrinsic behind
// Java4Shell (CVE-2026-114938, urbforge/urbex-cli#130). The images now
// carry a fixed OpenJDK (21.0.13.1); the flag stays as a second line, at
// no cost worth measuring for Keycloak.
const JavaMitigationFlags = "-XX:-UseBASE64Intrinsics"

// keycloakHeap sizes Keycloak's heap, in place of kc.sh's default
// (urbforge/urbex-cli#198). kc.sh sizes it as a share of the memory the
// JVM sees - 70% at most, 50% from the start - but in Docker on an LXC
// the JVM sees no limit: the container's cgroup has none, and the LXC's
// is above the cgroup namespace's root. It falls back to the Proxmox
// node's memory, and on a 48 GiB node starts with a 24 GiB heap on a
// 2 GiB LXC: G1 rarely collects, the JVM keeps touching new pages, the
// LXC swaps, and Keycloak gets slower and slower until a restart.
// MaxRAM tells the JVM what it has: 1.5 GiB of the Keycloak LXC's 2 GiB
// (platform/terraform/base), the rest for PostgreSQL and the system -
// a heap of about 1 GiB, 768 MiB from the start.
const keycloakHeap = "-XX:MaxRAM=1536m -XX:MaxRAMPercentage=70 -XX:MinRAMPercentage=70 -XX:InitialRAMPercentage=50"

// Keycloak's database and its owner, in the Keycloak Stack's PostgreSQL.
const (
	keycloakDBName = "keycloak"
	keycloakDBUser = "keycloak"
)

// secretWriter is o.Secrets, or a sops-backed store for the platform's
// age key.
func (o *Orchestrator) secretWriter() (SecretWriter, error) {
	if o.Secrets != nil {
		return o.Secrets, nil
	}
	return secrets.NewStore(o.Credentials.AgeKey)
}

// writePlatformStacks writes each Stack's folder into the GitOps repo:
// the embedded files, config.env, and the secrets encrypted with SOPS.
func (o *Orchestrator) writePlatformStacks(ctx context.Context, gitopsRepoPath string, stacks []PlatformStack) error {
	store, err := o.secretWriter()
	if err != nil {
		return err
	}
	for _, st := range stacks {
		dir := filepath.Join(gitopsRepoPath, PlatformStacksDir, st.Dir)
		src := path.Join("stacks", st.Dir)
		files := sha256.New()
		err := fs.WalkDir(assets.Stacks, src, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := assets.Stacks.ReadFile(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(files, "%s %d\n", p, len(data))
			files.Write(data)
			dest := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(p, src+"/")))
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			return os.WriteFile(dest, data, 0o644)
		})
		if err != nil {
			return fmt.Errorf("writing the %s stack: %w", st.Dir, err)
		}
		generated := make([]string, 0, len(st.Generated))
		for p := range st.Generated {
			generated = append(generated, p)
		}
		sort.Strings(generated)
		for _, p := range generated {
			dest := filepath.Join(dir, filepath.FromSlash(p))
			data := st.Generated[p]
			if data == "" {
				if err := os.Remove(dest); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
				continue
			}
			fmt.Fprintf(files, "%s %d\n", p, len(data))
			files.Write([]byte(data))
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(dest, []byte(data), 0o644); err != nil {
				return err
			}
		}
		// The files' hash in config.env, which the containers that read
		// the files also read: compose recreates them when a file
		// changes. A container keeps a single bind-mounted file as it
		// was, and Grafana reads its provisioning only when it starts.
		config := map[string]string{StackFilesVar: hex.EncodeToString(files.Sum(nil))[:16]}
		for k, v := range st.Config {
			config[k] = v
		}
		if err := os.WriteFile(filepath.Join(dir, "config.env"), []byte(renderEnv(config)), 0o644); err != nil {
			return err
		}
		if len(st.Secrets) == 0 {
			continue // no secrets file, and no wrapper to decrypt it (platformStackDeploys)
		}
		if err := store.Write(ctx, filepath.Join(dir, "secrets.sops.env"), st.Secrets); err != nil {
			return fmt.Errorf("encrypting the %s stack's secrets: %w", st.Dir, err)
		}
	}
	return nil
}

func renderEnv(vars map[string]string) string {
	var b strings.Builder
	b.WriteString("# Generated by urbex bootstrap - non-secret configuration of this\n")
	b.WriteString("# platform Stack; secrets are in secrets.sops.env.\n")
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString(k + "=" + vars[k] + "\n")
	}
	return b.String()
}

// stackDeploy is a Stack Komodo deploys, with its config and kind tag.
type stackDeploy struct {
	name  string
	cfg   komodo.StackConfig
	tag   string
	after bool
}

// platformStackDeploys are the platform's Stacks, deployed from the GitOps
// repo on the Server of the same name, tagged platform. Their compose
// project is "urbex", as when Ansible ran them: an existing platform
// keeps its volumes, and so its data.
func (o *Orchestrator) platformStackDeploys(stacks []PlatformStack) ([]stackDeploy, error) {
	internal, err := InternalEndpointsFor(o.Config)
	if err != nil {
		return nil, err
	}
	var deploys []stackDeploy
	for _, st := range stacks {
		server := st.Server
		if server == "" {
			server = st.Name
		}
		cfg := komodo.StackConfig{
			ServerID:     server,
			GitProvider:  internal.Registry,
			GitAccount:   GiteaAdminUser,
			Repo:         o.Config.Git.Org + "/" + GitOpsRepoName,
			Branch:       TrunkBranch,
			RunDirectory: PlatformStacksDir + "/" + st.Dir,
			ProjectName:  cmp.Or(st.ProjectName, "urbex"),
			ConfigFiles: []komodo.ConfigFile{
				{Path: "config.env", Requires: "Redeploy"},
			},
			Environment: st.Environment,
		}
		// Secrets are decrypted by the compose wrapper (sops-tools); a
		// Stack without them needs neither - the wrapper isn't on
		// Komodo's own LXC, where the build cache's Stack runs.
		if len(st.Secrets) > 0 {
			cfg.ConfigFiles = append(cfg.ConfigFiles, komodo.ConfigFile{Path: "secrets.sops.env", Requires: "Redeploy"})
			cfg.ComposeCmdWrapper = ComposeWrapper
		}
		deploys = append(deploys, stackDeploy{name: st.Name, tag: PlatformTag, cfg: cfg, after: st.After})
	}
	return deploys, nil
}

// deployStacks has Komodo create, tag and deploy the Stacks. They don't
// depend on each other - each on its own Server, or an agent next to a
// service - so they are deployed all at once (urbforge/urbex-cli#30):
// the time of the slowest, not of all of them. Every deploy runs to its
// end; the error names each Stack that failed.
func (o *Orchestrator) deployStacks(ctx context.Context, k KomodoAPI, deploys []stackDeploy) error {
	for _, d := range deploys {
		if err := k.EnsureStack(ctx, d.name, d.cfg); err != nil {
			return fmt.Errorf("komodo stack %s: %w", d.name, err)
		}
		if err := k.TagResource(ctx, "Stack", d.name, d.tag); err != nil {
			return err
		}
	}
	// Two waves: the Stacks marked after wait for the others.
	var first, after []stackDeploy
	for _, d := range deploys {
		if d.after {
			after = append(after, d)
		} else {
			first = append(first, d)
		}
	}
	for _, wave := range [][]stackDeploy{first, after} {
		if err := deployWave(ctx, k, wave); err != nil {
			return err
		}
	}
	for _, d := range deploys {
		fmt.Fprintf(o.Out, "Deployed %s with Komodo.\n", d.name)
	}
	return nil
}

// deployWave deploys the Stacks at once and waits for them all.
func deployWave(ctx context.Context, k KomodoAPI, deploys []stackDeploy) error {
	errs := make([]error, len(deploys))
	var wg sync.WaitGroup
	for i, d := range deploys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			done, err := k.DeployStack(ctx, d.name)
			switch {
			case err != nil:
				errs[i] = fmt.Errorf("komodo stack %s: %w", d.name, err)
			case !done.Success:
				errs[i] = fmt.Errorf("komodo could not deploy stack %s - see its last update in Komodo", d.name)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}
