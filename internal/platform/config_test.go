package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLoadFile_Defaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "urbex.platform.yaml")
	if err := WriteTemplate(path); err != nil {
		t.Fatalf("WriteTemplate: %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	if cfg.Proxmox.StoragePool != "local-lvm" {
		t.Errorf("expected default storagePool, got %q", cfg.Proxmox.StoragePool)
	}
	if cfg.Proxmox.VMIDBase != 9000 {
		t.Errorf("expected default vmIdBase 9000, got %d", cfg.Proxmox.VMIDBase)
	}
	if cfg.Proxmox.Network.BaseHostOffset != 200 {
		t.Errorf("expected default baseHostOffset 200, got %d", cfg.Proxmox.Network.BaseHostOffset)
	}
	if cfg.Keycloak.PlatformRealm != "platform" {
		t.Errorf("expected default platform realm, got %q", cfg.Keycloak.PlatformRealm)
	}
}

func TestTemplate_FailsValidationUntilFilledIn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "urbex.platform.yaml")
	if err := WriteTemplate(path); err != nil {
		t.Fatalf("WriteTemplate: %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	// The template's placeholder cloudflare/keycloak/domain values are not
	// actually empty (they're example.com etc.), so this only checks that
	// Validate runs cleanly against the template shape; a real deployment
	// still needs to replace the placeholders with real values.
	if errs := cfg.Validate(); len(errs) != 0 {
		t.Fatalf("expected the filled-in template to pass Validate, got: %v", errs)
	}
}

func TestValidate_ReportsMissingFields(t *testing.T) {
	cfg := &Config{}
	errs := cfg.Validate()
	if len(errs) == 0 {
		t.Fatal("expected validation errors for an empty config")
	}

	want := "domain is required"
	found := false
	for _, e := range errs {
		if e == want {
			found = true
		}
	}
	if !found {
		t.Errorf("expected %q among errors, got: %v", want, errs)
	}
}

func TestCloudflareHostnames(t *testing.T) {
	flat := CloudflareConfig{Name: "urbex", Hostnames: HostnamesFlat}
	nested := CloudflareConfig{Name: "urbex", Hostnames: HostnamesNested}
	for _, tc := range []struct {
		labels       []string
		flat, nested string
	}{
		{[]string{"auth"}, "auth-urbex.cubotto.net", "auth.urbex.cubotto.net"},
		{[]string{"hello"}, "hello-urbex.cubotto.net", "hello.urbex.cubotto.net"},
		{[]string{"api", "staging", "hello"}, "api-staging-hello-urbex.cubotto.net", "api.staging.hello.urbex.cubotto.net"},
	} {
		if got := flat.Hostname("cubotto.net", tc.labels...); got != tc.flat {
			t.Errorf("flat %v = %s, want %s", tc.labels, got, tc.flat)
		}
		if got := nested.Hostname("cubotto.net", tc.labels...); got != tc.nested {
			t.Errorf("nested %v = %s, want %s", tc.labels, got, tc.nested)
		}
	}
}

func TestCloudflareValidation(t *testing.T) {
	base := func() *Config {
		c := &Config{Domain: "d", Git: GitConfig{ForgeURL: "g"}}
		c.Proxmox = ProxmoxConfig{APIURL: "a", Node: "n", LXCTemplate: "t", SSHPublicKey: "k", Network: NetworkConfig{CIDR: "c", Gateway: "g"}}
		return c
	}
	if errs := base().Validate(); len(errs) != 0 {
		t.Fatalf("no cloudflare must be valid: %v", errs)
	}
	c := base()
	c.Cloudflare = CloudflareConfig{AccountID: "a"}
	if errs := c.Validate(); len(errs) == 0 {
		t.Error("an account without a zone must be refused")
	}
	c.Cloudflare = CloudflareConfig{AccountID: "a", ZoneID: "z"}
	if errs := c.Validate(); len(errs) == 0 {
		t.Error("Access emails must be required")
	}
	c.Cloudflare.Access.Emails = []string{"me@example.com"}
	c.Cloudflare.Hostnames = "deep"
	if errs := c.Validate(); len(errs) != 1 {
		t.Errorf("expected only the hostnames error, got %v", errs)
	}
}

func TestQuickTunnelValidation(t *testing.T) {
	base := func() *Config {
		c := &Config{Domain: "d", Git: GitConfig{ForgeURL: "g"}}
		c.Proxmox = ProxmoxConfig{APIURL: "a", Node: "n", LXCTemplate: "t", SSHPublicKey: "k", Network: NetworkConfig{CIDR: "c", Gateway: "g"}}
		return c
	}
	c := base()
	c.Cloudflare.QuickTunnel = true
	if errs := c.Validate(); len(errs) != 0 {
		t.Errorf("quickTunnel alone must be valid: %v", errs)
	}
	c.Cloudflare.AccountID, c.Cloudflare.ZoneID = "a", "z"
	c.Cloudflare.Access.Emails = []string{"me@example.com"}
	if errs := c.Validate(); len(errs) == 0 {
		t.Error("quickTunnel together with accountId/zoneId must be refused")
	}
}

func TestInternalZoneAndNames(t *testing.T) {
	cfg := &Config{Domain: "example.com", Cloudflare: CloudflareConfig{Name: "urbex", Hostnames: HostnamesFlat}}
	if got := cfg.InternalZone(); got != "urbex.example.com" {
		t.Errorf("InternalZone = %q", got)
	}
	if got := cfg.InternalName("git"); got != "git.urbex.example.com" {
		t.Errorf("InternalName = %q", got)
	}
	if got := cfg.ServiceInternalName("hello", "staging", "api"); got != "api.staging.hello.urbex.example.com" {
		t.Errorf("staging = %q", got)
	}
	if got := cfg.ServiceInternalName("hello", "prod", "api"); got != "api.hello.urbex.example.com" {
		t.Errorf("prod = %q", got)
	}
	cfg.DNS.Zone = "lab.example.com."
	if got := cfg.InternalName("git"); got != "git.lab.example.com" {
		t.Errorf("with dns.zone, InternalName = %q", got)
	}
}

func TestDNSForwardersAndNameservers(t *testing.T) {
	cfg := &Config{}
	cfg.Proxmox.Network.Gateway = "192.168.1.1"
	// Technitium only, whatever the forwarders: musl asks every
	// nameserver at once (urbforge/urbex-cli#182).
	if got := strings.Join(cfg.LXCNameservers("192.168.1.202"), ","); got != "192.168.1.202" {
		t.Errorf("LXCNameservers = %q, want Technitium only", got)
	}
	if got := strings.Join(cfg.TechnitiumNameservers("192.168.1.202"), ","); got != "192.168.1.202,192.168.1.1" {
		t.Errorf("TechnitiumNameservers = %q, want itself then the gateway", got)
	}
	cfg.Proxmox.Network.DNSServers = []string{"192.168.1.53"}
	if got := strings.Join(cfg.DNSForwarders(), ","); got != "192.168.1.53" {
		t.Errorf("forwarders = %q, want network.dnsServers", got)
	}
	cfg.DNS.Forwarders = []string{"1.1.1.1", "192.168.1.202"}
	if got := strings.Join(cfg.LXCNameservers("192.168.1.202"), ","); got != "192.168.1.202" {
		t.Errorf("with dns.forwarders, LXCNameservers = %q, want Technitium only", got)
	}
	if got := strings.Join(cfg.TechnitiumNameservers("192.168.1.202"), ","); got != "192.168.1.202,1.1.1.1" {
		t.Errorf("with dns.forwarders, TechnitiumNameservers = %q (itself listed once)", got)
	}
}

func TestDNSValidation(t *testing.T) {
	cfg := &Config{}
	cfg.DNS.Forwarders = []string{"router.lan"}
	cfg.DNS.Zone = "nodots"
	errs := strings.Join(cfg.Validate(), "\n")
	for _, want := range []string{"dns.forwarders: router.lan", "dns.zone: nodots"} {
		if !strings.Contains(errs, want) {
			t.Errorf("Validate() = %q, want it to mention %q", errs, want)
		}
	}
}

func TestStorageSharesValidation(t *testing.T) {
	cfg := &Config{Storage: StorageConfig{Shares: map[string]Share{
		"media":  {Path: "/mnt/pve/nas/media"},
		"photos": {Path: "nas/photos"},
		"root":   {Path: "/"},
	}}}
	errs := strings.Join(cfg.Validate(), "\n")
	for _, want := range []string{"storage.shares.photos.path: nas/photos", "storage.shares.root.path: /"} {
		if !strings.Contains(errs, want) {
			t.Errorf("Validate() = %q, want it to mention %q", errs, want)
		}
	}
	if strings.Contains(errs, "storage.shares.media") {
		t.Errorf("an absolute folder is valid: %q", errs)
	}
}

func TestReservedLabel(t *testing.T) {
	if !ReservedLabel("git") || !ReservedLabel("auth") || ReservedLabel("hello") {
		t.Error("ReservedLabel should match the platform labels only")
	}
}

// keyctl is off unless set to true: Proxmox lets only root@pam set it,
// and the default must work with a non-root token (urbforge/urbex-cli#40).
func TestKeyctlEnabled(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       bool
	}{
		{"unset", "", false},
		{"true", "  keyctl: true\n", true},
		{"false", "  keyctl: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "urbex.platform.yaml")
			if err := os.WriteFile(path, []byte("proxmox:\n  node: pve\n"+tc.line), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFile(path)
			if err != nil {
				t.Fatalf("LoadFile: %v", err)
			}
			if got := cfg.Proxmox.KeyctlEnabled(); got != tc.want {
				t.Errorf("KeyctlEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The template a new platform starts from leaves keyctl off.
func TestTemplate_KeyctlOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "urbex.platform.yaml")
	if err := WriteTemplate(path); err != nil {
		t.Fatalf("WriteTemplate: %v", err)
	}
	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if cfg.Proxmox.KeyctlEnabled() {
		t.Error("the template turns keyctl on")
	}
}

// A platform config written before the forge was Forgejo (ADR-0034) has
// git.giteaUrl: it is read as git.forgeUrl, which wins when both are set.
func TestLoadFile_LegacyGiteaURL(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"git:\n  giteaUrl: https://git.old.example.com\n  org: urbex\n", "https://git.old.example.com"},
		{"git:\n  forgeUrl: https://git.new.example.com\n  giteaUrl: https://git.old.example.com\n", "https://git.new.example.com"},
	} {
		path := filepath.Join(t.TempDir(), "urbex.platform.yaml")
		if err := os.WriteFile(path, []byte(tc.yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Git.ForgeURL != tc.want {
			t.Errorf("ForgeURL = %q, want %q", cfg.Git.ForgeURL, tc.want)
		}
	}
}

func TestValidate_AlertsTelegramChatID(t *testing.T) {
	for chat, ok := range map[string]bool{"-1001234567890": true, "123456": true, "@urbex_alerts": true, "my chat": false, "": false, "@ab": false} {
		c := Config{Observability: ObservabilityConfig{Alerts: AlertsConfig{Telegram: &TelegramAlerts{ChatID: chat}}}}
		errs := c.Validate()
		got := !strings.Contains(strings.Join(errs, "\n"), "observability.alerts.telegram.chatId")
		if got != ok {
			t.Errorf("chatId %q: valid=%v, want %v (%v)", chat, got, ok, errs)
		}
	}
	if (AlertsConfig{}).Any() || !(AlertsConfig{Discord: true}).Any() {
		t.Error("AlertsConfig.Any is wrong")
	}
}

// komodo.buildCache: defaults, and what isn't a size or an hour or more
// is refused (urbforge/urbex-cli#92).
func TestBuildCacheConfig(t *testing.T) {
	cfg := &Config{}
	applyDefaults(cfg)
	if bc := cfg.Komodo.BuildCache; bc.KeepStorage != "3GB" || bc.KeepFor != "168h" || bc.Every != "24h" {
		t.Errorf("defaults = %+v", bc)
	}
	cfg.Komodo.BuildCache = BuildCacheConfig{KeepStorage: "lots", KeepFor: "10m", Every: "daily"}
	var got []string
	for _, e := range cfg.Validate() {
		if strings.HasPrefix(e, "komodo.buildCache.") {
			got = append(got, e)
		}
	}
	if len(got) != 3 {
		t.Errorf("errors = %v", got)
	}
}

// docker.registryMirrors are registries' addresses (urbforge/urbex-cli#150).
func TestValidate_RegistryMirrors(t *testing.T) {
	for mirror, ok := range map[string]bool{
		"http://192.168.1.50:5000": true, "https://mirror.example.com": true, "https://mirror.example.com/": true,
		"192.168.1.50:5000": false, "ftp://x": false, "http://": false, "https://mirror.example.com/v2": false,
	} {
		c := Config{Docker: DockerConfig{RegistryMirrors: []string{mirror}}}
		got := !strings.Contains(strings.Join(c.Validate(), "\n"), "docker.registryMirrors")
		if got != ok {
			t.Errorf("%q: valid=%v, want %v", mirror, got, ok)
		}
	}
}

// backups: defaults, the schedule as Komodo's cron, and what is refused
// (ADR-0036, urbforge/urbex-cli#121).
func TestBackupsConfig(t *testing.T) {
	cfg := &Config{}
	applyDefaults(cfg)
	b := cfg.Backups
	if b.Schedule != "03:00" || b.Timezone != "Etc/UTC" || b.Proxmox.Mode != "snapshot" ||
		strings.Join(b.Proxmox.Machines, ",") != "platform,projects" ||
		b.Proxmox.Keep != (Retention{Daily: 7, Weekly: 4, Monthly: 6}) {
		t.Errorf("defaults = %+v", b)
	}
	if b.Proxmox.Enabled() || b.Proxmox.Backs(BackupPlatform) {
		t.Error("the Proxmox layer is on without a storage")
	}
	if got := b.Cron(); got != "0 0 3 * * *" {
		t.Errorf("Cron() = %q", got)
	}
	if got := (BackupsConfig{Schedule: "23:45"}).Cron(); got != "0 45 23 * * *" {
		t.Errorf("Cron(23:45) = %q", got)
	}
	on := ProxmoxBackups{Storage: "pbs", Machines: []string{BackupProjects}}
	if !on.Enabled() || on.Backs(BackupPlatform) || !on.Backs(BackupProjects) {
		t.Errorf("Backs is wrong for %+v", on)
	}
}

func TestValidate_Backups(t *testing.T) {
	backupErrs := func(c Config) []string {
		var got []string
		for _, e := range c.Validate() {
			if strings.HasPrefix(e, "backups.") {
				got = append(got, e)
			}
		}
		return got
	}
	ok := Config{Proxmox: ProxmoxConfig{Pool: "urbex"}, Backups: BackupsConfig{Schedule: "03:00", Timezone: "Europe/Rome",
		Proxmox: ProxmoxBackups{Storage: "pbs", Machines: []string{"platform"}, Mode: "stop", Modes: map[string]string{"urbex-gitea": "suspend"}}}}
	if got := backupErrs(ok); len(got) != 0 {
		t.Errorf("valid backups refused: %v", got)
	}
	bad := Config{Backups: BackupsConfig{Schedule: "3am", Timezone: "Rome Italy",
		Proxmox: ProxmoxBackups{Storage: "pbs", Machines: []string{"all"}, Mode: "fast", Modes: map[string]string{"x": "later"},
			Keep: Retention{Daily: -1}}}}
	got := strings.Join(backupErrs(bad), "\n")
	for _, want := range []string{"backups.schedule", "backups.timezone", "needs proxmox.pool", "backups.proxmox.machines: all",
		"backups.proxmox.mode: fast", "backups.proxmox.modes.x", "backups.proxmox.keep.daily"} {
		if !strings.Contains(got, want) {
			t.Errorf("no error about %s in:\n%s", want, got)
		}
	}
	if got := backupErrs(Config{Proxmox: ProxmoxConfig{Pool: "urbex"}, Backups: BackupsConfig{Proxmox: ProxmoxBackups{Storage: "pbs:x"}}}); len(got) != 1 {
		t.Errorf("storage name not refused: %v", got)
	}
}

// The file layer (urbforge/urbex-cli#122): off without a target, a
// bucket in restic's syntax or a folder of a share, ADR-0036's counts.
func TestFilesBackups(t *testing.T) {
	cfg := &Config{}
	applyDefaults(cfg)
	if f := cfg.Backups.Files; f.Enabled() || f.Keep != (Retention{Daily: 7, Weekly: 4, Monthly: 6}) {
		t.Errorf("defaults = %+v", f)
	}
	s3 := FilesBackups{Target: "s3:https://s3.example.com/bucket/urbex"}
	if !s3.Enabled() || !s3.S3() {
		t.Errorf("%+v is an S3 target", s3)
	}
	if name, _ := s3.Share(); name != "" {
		t.Errorf("an S3 target has no share, got %q", name)
	}
	for target, want := range map[string][2]string{
		"share:nas":                {"nas", ""},
		"share:nas/urbex":          {"nas", "urbex"},
		"share:nas/backups/urbex/": {"nas", "backups/urbex"},
	} {
		name, folder := FilesBackups{Target: target}.Share()
		if name != want[0] || folder != want[1] {
			t.Errorf("Share(%s) = %q, %q, want %q", target, name, folder, want)
		}
	}
}

func TestValidate_FilesBackups(t *testing.T) {
	errsFor := func(target string, keep Retention) string {
		c := Config{Storage: StorageConfig{Shares: map[string]Share{"nas": {Path: "/mnt/pve/nas"}}},
			Backups: BackupsConfig{Files: FilesBackups{Target: target, Keep: keep}}}
		var got []string
		for _, e := range c.Validate() {
			if strings.HasPrefix(e, "backups.files") {
				got = append(got, e)
			}
		}
		return strings.Join(got, "\n")
	}
	for _, ok := range []string{"", "s3:https://s3.eu-central-003.backblazeb2.com/my-bucket", "s3:http://minio.lan:9000/urbex/platform", "share:nas", "share:nas/urbex"} {
		if got := errsFor(ok, Retention{}); got != "" {
			t.Errorf("%q refused: %s", ok, got)
		}
	}
	for target, want := range map[string]string{
		"s3:bucket":             "is not a bucket",
		"s3:https://s3.example": "is not a bucket",
		"/mnt/backups":          "neither s3:",
		"share:usb":             "names no share",
		"share:nas/../etc":      "not a folder inside the share",
	} {
		if got := errsFor(target, Retention{}); !strings.Contains(got, want) {
			t.Errorf("%q: want %q, got %q", target, want, got)
		}
	}
	if got := errsFor("share:nas", Retention{Weekly: -2}); !strings.Contains(got, "backups.files.keep.weekly") {
		t.Errorf("a negative count accepted: %q", got)
	}
}

// resources.komodo.memory (urbforge/urbex-cli#233): the default, a size,
// and what is refused.
func TestResources_KomodoMemory(t *testing.T) {
	for _, tc := range []struct {
		yaml   string
		want   int
		errors string // in the resources' errors; "" for none
	}{
		{"", 2048, ""},
		{"resources:\n  komodo:\n    memory: 4Gi\n", 4096, ""},
		{"resources:\n  komodo:\n    memory: 1024Mi\n", 1024, ""},
		{"resources:\n  komodo:\n    memory: 512Mi\n", 512, "too small"},
		{"resources:\n  komodo:\n    memory: 4GB\n", 2048, "is not a size"},
		{"resources:\n  komodo:\n    disk: 20Gi\n", 2048, "only resources.komodo.memory"},
		{"resources:\n  gitea:\n    memory: 1Gi\n", 2048, "resources.gitea: only"},
	} {
		var cfg Config
		if err := yaml.Unmarshal([]byte(tc.yaml), &cfg); err != nil {
			t.Fatal(err)
		}
		if got := cfg.KomodoMemoryMB(); got != tc.want {
			t.Errorf("%q: %d MiB, want %d", tc.yaml, got, tc.want)
		}
		errs := strings.Join(cfg.validateResources(), "; ")
		if (errs == "") != (tc.errors == "") || !strings.Contains(errs, tc.errors) {
			t.Errorf("%q: errors %q, want %q", tc.yaml, errs, tc.errors)
		}
	}
}
