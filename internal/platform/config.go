// Package platform loads, validates, and scaffolds urbex.platform.yaml,
// the platform-wide (non-sensitive) configuration used by urbex bootstrap.
// See docs/decisions/0012-platform-config-and-credentials.md in
// urbforge/urbex.
package platform

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urbforge/urbex-cli/internal/sizeparse"
)

// DockerConfig is about the machines' Docker.
type DockerConfig struct {
	// RegistryMirrors are pull-through caches of Docker Hub, as Docker's
	// registry-mirrors, e.g. "http://192.168.1.50:5000": Docker Hub's
	// images are pulled through them, not counted against its anonymous
	// limit (urbforge/urbex-cli#150). An http:// mirror is also trusted
	// as an insecure registry.
	RegistryMirrors []string `yaml:"registryMirrors,omitempty"`
}

// Config is the parsed content of urbex.platform.yaml.
type Config struct {
	Domain string `yaml:"domain"`

	// Timezone is the platform's IANA time zone, e.g. Europe/Rome: the TZ
	// of the projects' services, and the default of the backups' schedule,
	// Grafana and Komodo. "" is UTC (urbforge/urbex-cli#227).
	Timezone string `yaml:"timezone,omitempty"`

	Git        GitConfig        `yaml:"git"`
	Cloudflare CloudflareConfig `yaml:"cloudflare"`
	Proxmox    ProxmoxConfig    `yaml:"proxmox"`
	DNS        DNSConfig        `yaml:"dns"`
	Keycloak   KeycloakConfig   `yaml:"keycloak"`
	Storage    StorageConfig    `yaml:"storage,omitempty"`
	// Docker is how the machines' Docker pulls images.
	Docker DockerConfig `yaml:"docker,omitempty"`
	Komodo KomodoConfig `yaml:"komodo,omitempty"`
	// Resources are the sizes of the platform's LXCs, by service: only
	// Komodo's memory for now (urbforge/urbex-cli#233; the others are
	// urbforge/urbex-cli#64).
	Resources map[string]ServiceResources `yaml:"resources,omitempty"`
	// Observability is about the observability stack (Grafana).
	Observability ObservabilityConfig `yaml:"observability,omitempty"`
	// Backups are the platform's and the projects' backups (ADR-0036).
	Backups BackupsConfig `yaml:"backups,omitempty"`
}

// BackupsConfig is what is backed up, where and when (ADR-0036). Each
// layer is off until its target is set: there is no default target.
type BackupsConfig struct {
	// Schedule is when the backups run every day, "HH:MM" (default
	// 03:00), in Timezone.
	Schedule string `yaml:"schedule,omitempty"`
	// Timezone is Schedule's, an IANA name such as Europe/Rome (default
	// Etc/UTC, Komodo's).
	Timezone string `yaml:"timezone,omitempty"`
	// Proxmox is the Proxmox layer: whole machines, with vzdump.
	Proxmox ProxmoxBackups `yaml:"proxmox,omitempty"`
	// Files is the file layer: the dumps and the data, with restic.
	Files FilesBackups `yaml:"files,omitempty"`
}

// FilesBackups is the file layer (ADR-0036, point 4): restic copies of
// the platform's data - the forge, Komodo's and Keycloak's dumps - into
// one repository per platform, encrypted with backupPassword.
type FilesBackups struct {
	// Target is the restic repository: an S3-compatible bucket in
	// restic's syntax, "s3:https://<endpoint>/<bucket>[/<prefix>]", or
	// "share:<name>[/<folder>]", a folder of one of storage.shares.
	// Empty: the layer is off.
	Target string `yaml:"target,omitempty"`
	// Keep is how many snapshots restic forget keeps.
	Keep Retention `yaml:"keep,omitempty"`
}

// Enabled reports whether the file layer is on: it has a target.
func (f FilesBackups) Enabled() bool { return f.Target != "" }

// S3 reports whether the target is an S3-compatible bucket.
func (f FilesBackups) S3() bool { return strings.HasPrefix(f.Target, FilesS3Prefix) }

// Share is the share the target is on and the folder inside it ("" for
// its root), or "" when the target isn't a share.
func (f FilesBackups) Share() (name, folder string) {
	rest, ok := strings.CutPrefix(f.Target, FilesSharePrefix)
	if !ok {
		return "", ""
	}
	name, folder, _ = strings.Cut(rest, "/")
	return name, strings.Trim(folder, "/")
}

// The file layer's targets (FilesBackups.Target).
const (
	FilesS3Prefix    = "s3:"
	FilesSharePrefix = "share:"
)

// ProxmoxBackups is the Proxmox layer (ADR-0036, point 3): vzdump of the
// pool's machines to a storage the operator named.
type ProxmoxBackups struct {
	// Storage is the Proxmox storage the backups go to: a Proxmox Backup
	// Server datastore added to the node, or any storage whose content
	// includes backup. Empty: the layer is off.
	Storage string `yaml:"storage,omitempty"`
	// Machines are which of the pool's machines: platform, projects, or
	// both (the default).
	Machines []string `yaml:"machines,omitempty"`
	// Mode is vzdump's mode: snapshot (the default), suspend or stop.
	Mode string `yaml:"mode,omitempty"`
	// Modes override Mode for some machines, by hostname.
	Modes map[string]string `yaml:"modes,omitempty"`
	// Keep is how many backups of each machine vzdump keeps.
	Keep Retention `yaml:"keep,omitempty"`
}

// Retention is how many daily, weekly and monthly backups are kept; 0
// is the default.
type Retention struct {
	Daily   int `yaml:"daily,omitempty"`
	Weekly  int `yaml:"weekly,omitempty"`
	Monthly int `yaml:"monthly,omitempty"`
}

// The backups' defaults (ADR-0036, point 6).
const (
	DefaultBackupSchedule = "03:00"
	DefaultBackupTimezone = "Etc/UTC"
	DefaultBackupMode     = "snapshot"
	DefaultKeepDaily      = 7
	DefaultKeepWeekly     = 4
	DefaultKeepMonthly    = 6
)

// Which machines the Proxmox layer backs up (ProxmoxBackups.Machines).
const (
	BackupPlatform = "platform"
	BackupProjects = "projects"
)

// vzdump's modes.
var backupModes = []string{"snapshot", "suspend", "stop"}

// WithDefaults is b with the defaults where it sets nothing.
func (b BackupsConfig) WithDefaults() BackupsConfig {
	if b.Schedule == "" {
		b.Schedule = DefaultBackupSchedule
	}
	if b.Timezone == "" {
		b.Timezone = DefaultBackupTimezone
	}
	p := &b.Proxmox
	if len(p.Machines) == 0 {
		p.Machines = []string{BackupPlatform, BackupProjects}
	}
	if p.Mode == "" {
		p.Mode = DefaultBackupMode
	}
	if p.Keep.Daily == 0 {
		p.Keep.Daily = DefaultKeepDaily
	}
	if p.Keep.Weekly == 0 {
		p.Keep.Weekly = DefaultKeepWeekly
	}
	if p.Keep.Monthly == 0 {
		p.Keep.Monthly = DefaultKeepMonthly
	}
	b.Files.Keep = b.Files.Keep.withDefaults()
	return b
}

// withDefaults is r with ADR-0036's counts where it sets none.
func (r Retention) withDefaults() Retention {
	if r.Daily == 0 {
		r.Daily = DefaultKeepDaily
	}
	if r.Weekly == 0 {
		r.Weekly = DefaultKeepWeekly
	}
	if r.Monthly == 0 {
		r.Monthly = DefaultKeepMonthly
	}
	return r
}

// Enabled reports whether the Proxmox layer is on: it has a storage.
func (p ProxmoxBackups) Enabled() bool { return p.Storage != "" }

// Backs reports whether the Proxmox layer backs up the machines of a
// kind: BackupPlatform or BackupProjects.
func (p ProxmoxBackups) Backs(kind string) bool {
	return p.Enabled() && slices.Contains(p.Machines, kind)
}

// Cron is Schedule as a cron expression with seconds, as Komodo's
// Procedures take it: "0 0 3 * * *" for 03:00.
func (b BackupsConfig) Cron() string {
	h, m, _ := strings.Cut(b.WithDefaults().Schedule, ":")
	return fmt.Sprintf("0 %d %d * * *", atoi(m), atoi(h))
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}

// ObservabilityConfig is about the observability stack.
type ObservabilityConfig struct {
	Alerts AlertsConfig `yaml:"alerts,omitempty"`
}

// AlertsConfig is where Grafana sends Urbex's alerts besides its own
// Alerting page (urbforge/urbex-cli#95): none, one or several channels.
// Their secrets - the bot token, the webhooks' URLs - are credentials
// (credentials.yaml), never here.
type AlertsConfig struct {
	// Telegram sends them to a chat through a bot: ChatID here, the bot's
	// token as the credential telegramBotToken.
	Telegram *TelegramAlerts `yaml:"telegram,omitempty"`
	// Discord sends them to a channel's webhook, the credential
	// discordWebhookUrl.
	Discord bool `yaml:"discord,omitempty"`
	// Webhook posts them as JSON to the credential alertsWebhookUrl.
	Webhook bool `yaml:"webhook,omitempty"`
}

// TelegramAlerts is the chat a Telegram bot sends the alerts to.
type TelegramAlerts struct {
	ChatID string `yaml:"chatId"`
}

// Any reports whether a channel is configured.
func (a AlertsConfig) Any() bool { return a.Telegram != nil || a.Discord || a.Webhook }

// KomodoConfig is about Komodo, the platform's builder and deployer.
type KomodoConfig struct {
	BuildCache BuildCacheConfig `yaml:"buildCache,omitempty"`
}

// ServiceResources is the size of a platform service's LXC, in the
// units of urbex.yaml's resources.
type ServiceResources struct {
	Memory string `yaml:"memory,omitempty"` // e.g. 4Gi
	CPU    string `yaml:"cpu,omitempty"`    // not supported yet
	Disk   string `yaml:"disk,omitempty"`   // not supported yet
}

// The memory of Komodo's LXC, in MiB: the default, and the least that
// leaves room for Komodo and for a build (see the Ansible role komodo,
// which gives the builds what is left).
const (
	DefaultKomodoMemoryMB = 2048
	MinKomodoMemoryMB     = 1024
)

// KomodoMemoryMB is the memory of Komodo's LXC, in MiB.
func (c *Config) KomodoMemoryMB() int {
	mb, err := sizeparse.MB(c.Resources["komodo"].Memory)
	if err != nil {
		return DefaultKomodoMemoryMB // not set: validated
	}
	return mb
}

func (c *Config) validateResources() []string {
	var errs []string
	for _, name := range slices.Sorted(maps.Keys(c.Resources)) {
		r := c.Resources[name]
		if name != "komodo" || r.CPU != "" || r.Disk != "" {
			errs = append(errs, "resources."+name+": only resources.komodo.memory can be set for now (urbforge/urbex-cli#64)")
			continue
		}
		if r.Memory == "" {
			continue
		}
		mb, err := sizeparse.MB(r.Memory)
		switch {
		case err != nil:
			errs = append(errs, "resources.komodo.memory: "+r.Memory+" is not a size such as 4Gi or 3072Mi")
		case mb < MinKomodoMemoryMB:
			errs = append(errs, fmt.Sprintf("resources.komodo.memory: %s is too small for Komodo and its builds: 1Gi or more (2Gi is the default)", r.Memory))
		}
	}
	return errs
}

// BuildCacheConfig bounds what builds leave on Komodo's disk
// (urbforge/urbex-cli#92): every Every, BuildKit's cache is pruned beyond
// KeepStorage or older than KeepFor, and so are images no container uses
// older than KeepFor.
type BuildCacheConfig struct {
	KeepStorage string `yaml:"keepStorage,omitempty"` // e.g. 3GB
	KeepFor     string `yaml:"keepFor,omitempty"`     // a duration, e.g. 168h
	Every       string `yaml:"every,omitempty"`       // a duration, e.g. 24h
}

// WithDefaults is b with the defaults where it sets nothing.
func (b BuildCacheConfig) WithDefaults() BuildCacheConfig {
	if b.KeepStorage == "" {
		b.KeepStorage = DefaultBuildCacheKeepStorage
	}
	if b.KeepFor == "" {
		b.KeepFor = DefaultBuildCacheKeepFor
	}
	if b.Every == "" {
		b.Every = DefaultBuildCacheEvery
	}
	return b
}

// The build cache's defaults: for Komodo's 10 GiB disk, about 6 GiB of
// which the platform and a first build use.
const (
	DefaultBuildCacheKeepStorage = "3GB"
	DefaultBuildCacheKeepFor     = "168h"
	DefaultBuildCacheEvery       = "24h"
)

// StorageConfig is storage that exists outside Urbex (ADR-0028).
type StorageConfig struct {
	// Shares are folders the operator provides - a NAS mounted on the
	// Proxmox node - that applications mount by name.
	Shares map[string]Share `yaml:"shares,omitempty"`
}

// Share is a folder on the Proxmox node, at Path.
type Share struct {
	Path string `yaml:"path"`
}

// GitConfig is the platform's forge (Forgejo, ADR-0034) and the org of
// its repos.
type GitConfig struct {
	ForgeURL string `yaml:"forgeUrl"`
	Org      string `yaml:"org"`
	// LegacyGiteaURL is giteaUrl, the key before the forge was Forgejo:
	// still read, forgeUrl wins (LoadFile moves it there).
	LegacyGiteaURL string `yaml:"giteaUrl,omitempty"`
}

// CloudflareConfig is where the platform's public endpoints live: the
// account and zone (of Config.Domain) Urbex creates its tunnel, DNS
// records, Access applications and Workers in. See
// docs/decisions/0022-cloudflare-tunnel-access-workers.md in urbforge/urbex.
type CloudflareConfig struct {
	AccountID string `yaml:"accountId"`
	ZoneID    string `yaml:"zoneId"`
	// TunnelName is the tunnel Urbex creates and routes through (default
	// "<name>-platform").
	TunnelName string `yaml:"tunnelName"`
	// Name is the last label of every hostname Urbex publishes, telling
	// them apart from anything else in the zone (default "urbex").
	Name string `yaml:"name,omitempty"`
	// Hostnames is how labels are joined: "flat" (auth-urbex.example.com,
	// covered by Cloudflare's free certificate) or "nested"
	// (auth.urbex.example.com, which needs Advanced Certificate Manager).
	Hostnames string `yaml:"hostnames,omitempty"`
	// Access lists who may reach the protected platform services.
	Access AccessConfig `yaml:"access,omitempty"`
	// QuickTunnel starts a Cloudflare Quick Tunnel (cloudflared tunnel
	// --url, no account, domain or token needed) on the LXC of every
	// manifest service marked public: true, instead of routing it
	// through AccountID/ZoneID's named tunnel. A stand-in for when
	// Cloudflare isn't configured yet, not a production substitute: the
	// hostname is random and changes on every restart, the tunnel
	// doesn't always recover from a network interruption, and there is
	// no authentication in front of the service. See
	// docs/decisions/0025-cloudflare-quick-tunnel.md in urbforge/urbex.
	QuickTunnel bool `yaml:"quickTunnel,omitempty"`
}

// AccessConfig is who Cloudflare Access lets through to Gitea and Komodo.
type AccessConfig struct {
	Emails []string `yaml:"emails,omitempty"`
}

// Enabled reports whether the platform publishes endpoints on Cloudflare.
func (c CloudflareConfig) Enabled() bool {
	return c.AccountID != "" && c.ZoneID != ""
}

// Hostname builds a public hostname from labels, most specific first -
// ("auth") for Keycloak, ("api", "staging", "hello") for a service - then
// the platform's name, under domain.
func (c CloudflareConfig) Hostname(domain string, labels ...string) string {
	labels = append(append([]string{}, labels...), c.Name)
	sep := "-"
	if c.Hostnames == HostnamesNested {
		sep = "."
	}
	return strings.Join(labels, sep) + "." + domain
}

// Hostname schemes (CloudflareConfig.Hostnames).
const (
	HostnamesFlat   = "flat"
	HostnamesNested = "nested"
)

type ProxmoxConfig struct {
	APIURL       string        `yaml:"apiUrl"`
	Insecure     bool          `yaml:"insecure"`
	Node         string        `yaml:"node"`
	StoragePool  string        `yaml:"storagePool"`
	LXCTemplate  string        `yaml:"lxcTemplate"`
	SSHPublicKey string        `yaml:"sshPublicKey"`
	VMIDBase     int           `yaml:"vmIdBase"`
	Network      NetworkConfig `yaml:"network"`
	// Pool is the Proxmox resource pool every LXC is created in. Required
	// when the API token's permissions are scoped to a pool; empty for none.
	Pool string `yaml:"pool,omitempty"`
	// Keyctl enables the LXC keyctl feature, which Docker needs on some
	// hosts. Proxmox only lets root@pam set it, so it is off unless set to
	// true: the default works with a non-root, pool-scoped token.
	Keyctl *bool `yaml:"keyctl,omitempty"`
	// VMImage is the Debian 13 cloud image, on a storage with the import
	// content type, that urbex's VM template is built from; required
	// only once an application asks for a VM (ADR-0033).
	VMImage string `yaml:"vmImage,omitempty"`
}

// KeyctlEnabled reports whether LXCs get the keyctl feature (default false).
func (p ProxmoxConfig) KeyctlEnabled() bool {
	return p.Keyctl != nil && *p.Keyctl
}

// NetworkConfig describes the network base-service LXCs are attached to.
// Base services get static IPs deterministically allocated from CIDR,
// starting at BaseHostOffset - see internal/netalloc.
type NetworkConfig struct {
	CIDR           string `yaml:"cidr"`
	Gateway        string `yaml:"gateway"`
	BaseHostOffset int    `yaml:"baseHostOffset"`
	// Bridge is the Proxmox bridge LXCs attach to (default vmbr0).
	Bridge string `yaml:"bridge,omitempty"`
	// DNSServers are the LXCs' nameservers. Empty: they copy the Proxmox
	// host's resolv.conf, which fails when the host resolves through
	// something the LXCs can't reach (e.g. Tailscale's MagicDNS).
	DNSServers []string `yaml:"dnsServers,omitempty"`
}

// DNSConfig is the platform's internal DNS, served by Technitium. See
// docs/decisions/0027-service-conventions.md in urbforge/urbex.
type DNSConfig struct {
	TechnitiumURL string `yaml:"technitiumUrl"`
	// Zone is the zone Technitium serves the services' internal names in
	// (default "<cloudflare.name>.<domain>": the platform's own subdomain).
	Zone string `yaml:"zone,omitempty"`
	// Forwarders resolve every name outside Zone (default
	// proxmox.network.dnsServers, or the gateway when that is empty).
	Forwarders []string `yaml:"forwarders,omitempty"`
}

// InternalZone is the zone the services' internal names live in.
func (c *Config) InternalZone() string {
	if c.DNS.Zone != "" {
		return strings.TrimSuffix(c.DNS.Zone, ".")
	}
	name := c.Cloudflare.Name
	if name == "" {
		name = "urbex"
	}
	return name + "." + c.Domain
}

// InternalName builds an internal name from labels, most specific first -
// ("git") for Gitea, ("api", "staging", "hello") for a service: the
// nested form of the public hostnames, under InternalZone.
func (c *Config) InternalName(labels ...string) string {
	return strings.Join(append(append([]string{}, labels...), c.InternalZone()), ".")
}

// ServiceInternalName is a project service's internal name:
// <service>.<project>.<zone> in prod, <service>.<env>.<project>.<zone>
// elsewhere.
func (c *Config) ServiceInternalName(project, env, service string) string {
	labels := []string{service}
	if env != "prod" {
		labels = append(labels, env)
	}
	return c.InternalName(append(labels, project)...)
}

// DNSForwarders are where Technitium sends every name outside its zone.
func (c *Config) DNSForwarders() []string {
	if len(c.DNS.Forwarders) > 0 {
		return append([]string{}, c.DNS.Forwarders...)
	}
	if len(c.Proxmox.Network.DNSServers) > 0 {
		return append([]string{}, c.Proxmox.Network.DNSServers...)
	}
	return []string{c.Proxmox.Network.Gateway}
}

// LXCNameservers are the nameservers of every LXC but Technitium's own,
// given Technitium's address: Technitium only (ADR-0027). With its
// forwarders too, musl - Alpine images - asks every nameserver at once
// and takes the first answer, and a forwarder's NXDOMAIN for an internal
// name can win (urbforge/urbex-cli#182).
func (c *Config) LXCNameservers(technitiumIP string) []string {
	return []string{technitiumIP}
}

// TechnitiumNameservers are the nameservers of Technitium's own LXC,
// given its address: Technitium, for the internal names (its Komodo
// agent connects to Komodo by name), then its forwarders, for the time
// before Technitium runs on its first bootstrap. No Alpine image runs
// there to race them (urbforge/urbex-cli#182).
func (c *Config) TechnitiumNameservers(technitiumIP string) []string {
	servers := []string{technitiumIP}
	for _, f := range c.DNSForwarders() {
		if f != technitiumIP {
			servers = append(servers, f)
		}
	}
	return servers
}

// PlatformLabel is the internal name of one of the platform's services.
type PlatformLabel struct {
	Label   string // under InternalZone: "git", "auth", ...
	Service string // the base service answering it: "gitea", "keycloak", ...
}

// PlatformLabels are the platform services' internal names - the labels
// of their public hostnames where they have one - from the service
// catalog. No project may take one as its name.
var PlatformLabels = labels() // from the service catalog

// ReservedLabel reports whether name is one of PlatformLabels.
func ReservedLabel(name string) bool {
	for _, l := range PlatformLabels {
		if l.Label == name {
			return true
		}
	}
	return false
}

type KeycloakConfig struct {
	BaseURL       string `yaml:"baseUrl"`
	PlatformRealm string `yaml:"platformRealm"`
}

// LoadFile reads and parses a urbex.platform.yaml file, filling in
// defaults for optional fields.
func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}

	applyDefaults(&cfg)
	return &cfg, nil
}

func applyDefaults(cfg *Config) {
	cfg.Komodo.BuildCache = cfg.Komodo.BuildCache.WithDefaults()
	if cfg.Backups.Timezone == "" {
		cfg.Backups.Timezone = cfg.Timezone
	}
	cfg.Backups = cfg.Backups.WithDefaults()
	if cfg.Git.ForgeURL == "" {
		cfg.Git.ForgeURL = cfg.Git.LegacyGiteaURL
	}
	if cfg.Proxmox.StoragePool == "" {
		cfg.Proxmox.StoragePool = "local-lvm"
	}
	if cfg.Proxmox.VMIDBase == 0 {
		cfg.Proxmox.VMIDBase = 9000
	}
	if cfg.Proxmox.Network.BaseHostOffset == 0 {
		cfg.Proxmox.Network.BaseHostOffset = 200
	}
	if cfg.Git.Org == "" {
		cfg.Git.Org = "urbex"
	}
	if cfg.Proxmox.Network.Bridge == "" {
		cfg.Proxmox.Network.Bridge = "vmbr0"
	}
	if cfg.Cloudflare.Name == "" {
		cfg.Cloudflare.Name = "urbex"
	}
	if cfg.Cloudflare.Hostnames == "" {
		cfg.Cloudflare.Hostnames = HostnamesFlat
	}
	if cfg.Cloudflare.TunnelName == "" {
		cfg.Cloudflare.TunnelName = cfg.Cloudflare.Name + "-platform"
	}
	if cfg.Keycloak.PlatformRealm == "" {
		cfg.Keycloak.PlatformRealm = "platform"
	}
}

// Validate returns a human-readable list of problems with the config, or
// an empty slice if it's valid enough to attempt a bootstrap run.
func (c *Config) Validate() []string {
	var errs []string

	require := func(v, field string) {
		if v == "" {
			errs = append(errs, field+" is required")
		}
	}

	require(c.Domain, "domain")
	require(c.Proxmox.APIURL, "proxmox.apiUrl")
	require(c.Proxmox.Node, "proxmox.node")
	require(c.Proxmox.LXCTemplate, "proxmox.lxcTemplate")
	require(c.Proxmox.SSHPublicKey, "proxmox.sshPublicKey")
	require(c.Proxmox.Network.CIDR, "proxmox.network.cidr")
	require(c.Proxmox.Network.Gateway, "proxmox.network.gateway")
	require(c.Git.ForgeURL, "git.forgeUrl")

	cf := c.Cloudflare
	if (cf.AccountID == "") != (cf.ZoneID == "") {
		errs = append(errs, "cloudflare.accountId and cloudflare.zoneId go together: set both, or neither")
	}
	if cf.Hostnames != "" && cf.Hostnames != HostnamesFlat && cf.Hostnames != HostnamesNested {
		errs = append(errs, "cloudflare.hostnames must be flat or nested")
	}
	if cf.Enabled() && len(cf.Access.Emails) == 0 {
		errs = append(errs, "cloudflare.access.emails is required: who may reach Forgejo and Komodo through Cloudflare Access")
	}
	for _, f := range c.DNS.Forwarders {
		if net.ParseIP(f) == nil {
			errs = append(errs, "dns.forwarders: "+f+" is not an IP address")
		}
	}
	if z := c.DNS.Zone; z != "" && (strings.Contains(z, "..") || strings.HasPrefix(z, ".") || !strings.Contains(z, ".")) {
		errs = append(errs, "dns.zone: "+z+" is not a domain name")
	}
	if cf.QuickTunnel && cf.Enabled() {
		errs = append(errs, "cloudflare.quickTunnel and cloudflare.accountId/zoneId are alternatives: set one, not both")
	}
	for _, m := range c.Docker.RegistryMirrors {
		if u, err := url.Parse(m); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
			errs = append(errs, "docker.registryMirrors: "+m+" is not a registry's address, such as http://192.168.1.50:5000")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Storage.Shares)) {
		if p := c.Storage.Shares[name].Path; !strings.HasPrefix(p, "/") || p == "/" || strings.ContainsAny(p, ", \t") {
			errs = append(errs, "storage.shares."+name+".path: "+p+" is not a folder on the Proxmox node")
		}
	}
	if t := c.Observability.Alerts.Telegram; t != nil && !telegramChat.MatchString(t.ChatID) {
		errs = append(errs, "observability.alerts.telegram.chatId: "+t.ChatID+" is not a Telegram chat id (a number, negative for a group) or @channel")
	}
	bc := c.Komodo.BuildCache
	if bc.KeepStorage != "" && !storageSize.MatchString(bc.KeepStorage) {
		errs = append(errs, "komodo.buildCache.keepStorage: "+bc.KeepStorage+" is not a size such as 3GB or 500MB")
	}
	for field, v := range map[string]string{"keepFor": bc.KeepFor, "every": bc.Every} {
		if d, err := time.ParseDuration(v); v != "" && (err != nil || d < time.Hour) {
			errs = append(errs, "komodo.buildCache."+field+": "+v+" is not a duration of an hour or more, such as 24h")
		}
	}
	errs = append(errs, c.validateResources()...)
	if c.Timezone != "" && !ValidTimezone(c.Timezone) {
		errs = append(errs, "timezone: "+c.Timezone+" is not an IANA time zone, such as Europe/Rome or Etc/UTC")
	}
	errs = append(errs, c.validateBackups()...)

	return errs
}

// validateBackups checks backups.
func (c *Config) validateBackups() []string {
	var errs []string
	b := c.Backups
	if b.Schedule != "" && !dailyTime.MatchString(b.Schedule) {
		errs = append(errs, "backups.schedule: "+b.Schedule+" is not a time of day such as 03:00")
	}
	if b.Timezone != "" && !timezone.MatchString(b.Timezone) {
		errs = append(errs, "backups.timezone: "+b.Timezone+" is not a time zone such as Europe/Rome or Etc/UTC")
	}
	p := b.Proxmox
	if p.Enabled() && c.Proxmox.Pool == "" {
		errs = append(errs, "backups.proxmox.storage needs proxmox.pool: only the pool's machines are backed up, never another guest of the node")
	}
	if strings.ContainsAny(p.Storage, " ,/:=\t") {
		errs = append(errs, "backups.proxmox.storage: "+p.Storage+" is not a Proxmox storage's name")
	}
	for _, m := range p.Machines {
		if m != BackupPlatform && m != BackupProjects {
			errs = append(errs, "backups.proxmox.machines: "+m+" is not platform or projects")
		}
	}
	if p.Mode != "" && !slices.Contains(backupModes, p.Mode) {
		errs = append(errs, "backups.proxmox.mode: "+p.Mode+" is not snapshot, suspend or stop")
	}
	for _, host := range slices.Sorted(maps.Keys(p.Modes)) {
		if !slices.Contains(backupModes, p.Modes[host]) {
			errs = append(errs, "backups.proxmox.modes."+host+": "+p.Modes[host]+" is not snapshot, suspend or stop")
		}
	}
	for field, n := range map[string]int{"daily": p.Keep.Daily, "weekly": p.Keep.Weekly, "monthly": p.Keep.Monthly} {
		if n < 0 {
			errs = append(errs, fmt.Sprintf("backups.proxmox.keep.%s: %d is not a number of backups", field, n))
		}
	}
	errs = append(errs, c.validateFilesBackups()...)
	slices.Sort(errs)
	return errs
}

// validateFilesBackups checks backups.files.
func (c *Config) validateFilesBackups() []string {
	var errs []string
	f := c.Backups.Files
	switch {
	case !f.Enabled():
	case f.S3():
		u, err := url.Parse(strings.TrimPrefix(f.Target, FilesS3Prefix))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
			errs = append(errs, "backups.files.target: "+f.Target+" is not a bucket such as s3:https://s3.eu-central-003.backblazeb2.com/my-bucket/urbex")
		}
	default:
		name, folder := f.Share()
		if !strings.HasPrefix(f.Target, FilesSharePrefix) {
			errs = append(errs, "backups.files.target: "+f.Target+" is neither s3:https://<endpoint>/<bucket> nor share:<name>[/<folder>]")
			break
		}
		if _, ok := c.Storage.Shares[name]; !ok {
			errs = append(errs, "backups.files.target: "+f.Target+" names no share of storage.shares")
		}
		if slices.Contains(strings.Split(folder, "/"), "..") || strings.ContainsAny(folder, ", \t") {
			errs = append(errs, "backups.files.target: "+folder+" is not a folder inside the share")
		}
	}
	for field, n := range map[string]int{"daily": f.Keep.Daily, "weekly": f.Keep.Weekly, "monthly": f.Keep.Monthly} {
		if n < 0 {
			errs = append(errs, fmt.Sprintf("backups.files.keep.%s: %d is not a number of snapshots", field, n))
		}
	}
	return errs
}

// dailyTime is a time of day, HH:MM.
var dailyTime = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// timezone is an IANA time zone's name.
var timezone = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

// telegramChat is a Telegram chat id: a number (negative for a group) or
// a public channel's @name.
var telegramChat = regexp.MustCompile(`^(-?[0-9]+|@[A-Za-z][A-Za-z0-9_]{4,})$`)

// storageSize is a size docker understands: a number and a unit.
var storageSize = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(B|KB|MB|GB|TB)$`)
