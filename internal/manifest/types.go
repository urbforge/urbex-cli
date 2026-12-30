package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"strings"

	"github.com/urbforge/urbex-cli/internal/sizeparse"
)

// Manifest is the typed form of a validated urbex.yaml. See
// docs/reference/manifest.md in urbforge/urbex and
// schema/urbex.schema.json for the authoritative shape.
type Manifest struct {
	APIVersion string `yaml:"apiVersion"`
	Project    string `yaml:"project"`
	// Environments is nil when omitted: staging and prod (see
	// EnvironmentList).
	Environments  []string       `yaml:"environments,omitempty"`
	Frontend      *Frontend      `yaml:"frontend,omitempty"`
	Services      []Service      `yaml:"services,omitempty"`
	Domain        *Domain        `yaml:"domain,omitempty"`
	Observability *Observability `yaml:"observability,omitempty"`
	Email         *Email         `yaml:"email,omitempty"`
}

type Frontend struct {
	Type         string `yaml:"type"`
	Provider     string `yaml:"provider"`
	BuildCommand string `yaml:"buildCommand"`
	OutputDir    string `yaml:"outputDir"`
}

type Service struct {
	Name       string `yaml:"name"`
	Runtime    string `yaml:"runtime"`
	Dockerfile string `yaml:"dockerfile,omitempty"`
	// Image and Version, instead of Runtime, make an application from a
	// published image: pulled as it is, pinned by digest in each
	// environment (ADR-0028).
	Image   string `yaml:"image,omitempty"`
	Version string `yaml:"version,omitempty"`
	// Provides is the interface the application implements and Uses the
	// applications of the stack it needs (ADR-0028, ADR-0030).
	Provides string   `yaml:"provides,omitempty"`
	Uses     []string `yaml:"uses,omitempty"`
	// Volumes are what the application keeps: named volumes, mount
	// points of its LXC, and the operator's shares (ADR-0028).
	Volumes []Volume `yaml:"volumes,omitempty"`
	// Devices are device files of the Proxmox node the application's
	// container gets, e.g. /dev/net/tun for a VPN client: an LXC has
	// them once the operator binds them with root@pam, as for a share;
	// a VM has its own.
	Devices []string `yaml:"devices,omitempty"`
	// Backup is how the backups' file layer copies the application's
	// named volumes (ADR-0036).
	Backup *Backup `yaml:"backup,omitempty"`
	Port   int     `yaml:"port"`
	// Healthcheck is an HTTP path, or HealthcheckTCP.
	Healthcheck string `yaml:"healthcheck,omitempty"`
	// ReadyWithin is how long the application may take to be ready after
	// it starts ("90s", "5m"); "" is DefaultReadyWithin. See ReadySeconds.
	ReadyWithin string `yaml:"ready_within,omitempty"`
	// Public publishes the service on the internet, through the
	// platform's Cloudflare Tunnel (ADR-0022).
	Public    bool       `yaml:"public,omitempty"`
	Resources *Resources `yaml:"resources,omitempty"`
	// Machine is what the application runs on: MachineLXC (the default,
	// "") or MachineVM, for what an unprivileged LXC can't do - keyctl,
	// mount, fuse (ADR-0033).
	Machine string `yaml:"machine,omitempty"`
	// LXC is the group the application runs in: the applications of the
	// stack with the same LXC share one machine per environment
	// (ADR-0037). "" is a machine of its own.
	LXC string `yaml:"lxc,omitempty"`
	// Network is the application of the same group whose network this
	// one joins (a VPN client such as Gluetun, urbforge/urbex-cli#139):
	// it has no network of its own, its port is published by the other,
	// and it uses it. Capabilities are the Linux capabilities the
	// container gets beyond Docker's defaults: NET_ADMIN, which a VPN
	// client needs.
	Network      string   `yaml:"network,omitempty"`
	Capabilities []string `yaml:"capabilities,omitempty"`
	// Joiners are the applications whose Network is this one, set by
	// rollout for its compose file; never read from urbex.yaml.
	Joiners []Service                    `yaml:"-"`
	Env     map[string]map[string]string `yaml:"env,omitempty"`
	Auth    *Auth                        `yaml:"auth,omitempty"`
	// Frontend is set on the service Deployables makes of a web
	// frontend; never read from urbex.yaml.
	Frontend *Frontend `yaml:"-"`
	// Extra is environment urbex gives the service in an environment
	// (e.g. its Keycloak realm's issuer); never read from urbex.yaml.
	Extra map[string]string `yaml:"-"`
}

// Default resource sizing applied when a service omits (or partially
// omits) its resources block - mirrors the defaults in
// schema/urbex.schema.json.
const (
	DefaultCPU    = 1
	DefaultMemory = "1Gi"
	DefaultDisk   = "5Gi"
)

// The machines an application runs on (ADR-0033).
const (
	MachineLXC = "lxc"
	MachineVM  = "vm"
	// DefaultVMDisk is a VM's disk when the application declares none:
	// the cloud image's root plus Docker's images. MinVMMemory is the
	// least memory a VM gets.
	DefaultVMDisk = "8Gi"
	MinVMMemory   = "1Gi"
	// MinVMDisk is the VM template's disk: a linked clone can't be
	// smaller.
	MinVMDisk = "5Gi"
)

// Group is the machine the application runs on, within its stack and an
// environment: its LXC group, or its own name (ADR-0037).
func (s Service) Group() string {
	if s.LXC != "" {
		return s.LXC
	}
	return s.Name
}

// Groups returns the stack's machines, in the order of their first
// application, each with its applications in the manifest's order.
func (m *Manifest) Groups() []Group {
	var out []Group
	at := map[string]int{}
	for _, svc := range m.Services {
		g := svc.Group()
		i, ok := at[g]
		if !ok {
			i = len(out)
			at[g] = i
			out = append(out, Group{Name: g})
		}
		out[i].Services = append(out[i].Services, svc)
	}
	return out
}

// Group is one machine of a stack and the applications on it.
type Group struct {
	Name     string
	Services []Service
}

// IsVM reports whether the group's machine is a VM: its applications
// share one machine type.
func (g Group) IsVM() bool { return len(g.Services) > 0 && g.Services[0].IsVM() }

// IsVM reports whether the application runs in a VM rather than an LXC.
func (s Service) IsVM() bool { return s.Machine == MachineVM }

// MachineKind is "VM" or "LXC", for messages.
func (s Service) MachineKind() string {
	if s.IsVM() {
		return "VM"
	}
	return "LXC"
}

// ResourcesOrDefault returns s.Resources with defaults filled in for any
// zero-value field, without mutating s. A VM's disk defaults to
// DefaultVMDisk.
func (s Service) ResourcesOrDefault() Resources {
	r := Resources{CPU: DefaultCPU, Memory: DefaultMemory, Disk: DefaultDisk}
	if s.IsVM() {
		r.Disk = DefaultVMDisk
	}
	if s.Resources == nil {
		return r
	}
	if s.Resources.CPU != 0 {
		r.CPU = s.Resources.CPU
	}
	if s.Resources.Memory != "" {
		r.Memory = s.Resources.Memory
	}
	if s.Resources.Disk != "" {
		r.Disk = s.Resources.Disk
	}
	return r
}

// EnvFor returns the non-secret environment variables declared for env
// ("staging" or "prod"), or nil if none are declared.
func (s Service) EnvFor(env string) map[string]string {
	if s.Env == nil {
		return nil
	}
	return s.Env[env]
}

// Volume is what an application keeps across redeploys: a named volume
// (Name, Size), or a share of the platform (Share, ReadOnly), mounted in
// the container at Path.
type Volume struct {
	Name     string `yaml:"name,omitempty"`
	Share    string `yaml:"share,omitempty"`
	Path     string `yaml:"path"`
	Size     string `yaml:"size,omitempty"`
	ReadOnly bool   `yaml:"readOnly,omitempty"`
	// Backup false keeps a named volume out of the backups' file layer,
	// e.g. a cache; nil or true copies it.
	Backup *bool `yaml:"backup,omitempty"`
}

// Backup is an application's backup settings (ADR-0036).
type Backup struct {
	// Before runs in the application's container before its volumes are
	// copied, e.g. a flush to disk.
	Before string `yaml:"before,omitempty"`
}

// BackedUp reports whether the backups' file layer copies the volume: a
// named volume unless it says backup: false; never a share.
func (v Volume) BackedUp() bool {
	return v.Share == "" && (v.Backup == nil || *v.Backup)
}

// BackupBefore is the command run before the application's volumes are
// copied, or "".
func (s Service) BackupBefore() string {
	if s.Backup == nil {
		return ""
	}
	return s.Backup.Before
}

// BackedUpVolumes are the named volumes the backups' file layer copies.
func (s Service) BackedUpVolumes() []Volume {
	var out []Volume
	for _, v := range s.Volumes {
		if v.BackedUp() {
			out = append(out, v)
		}
	}
	return out
}

// DefaultVolumeSize is a named volume's size when it declares none, as
// in schema/urbex.schema.json.
const DefaultVolumeSize = "10Gi"

// VolumesRoot and SharesRoot are where an application's LXC mounts its
// named volumes and shares: a named volume in a folder of its
// application and its name, a share in a folder of its name. The
// container gets a named volume as a Docker volume on its folder, and a
// share bound as it is. The application is in the path so
// that applications sharing an LXC (placement: stack) can each have a
// volume of the same name.
const (
	VolumesRoot = "/srv/volumes"
	SharesRoot  = "/srv/shares"
)

// LXCPath is where the volume v of the service is mounted on its LXC.
func (s Service) LXCPath(v Volume) string {
	if v.Share != "" {
		return SharesRoot + "/" + v.Share
	}
	return VolumesRoot + "/" + s.Name + "/" + v.Name
}

// MaxDiskSerial is the longest serial a Proxmox disk can have.
const MaxDiskSerial = 20

// DiskSerial is the serial of the disk a named volume is in a VM:
// <application>-<name>, which the VM finds it by whatever its order
// (ADR-0033). One longer than a serial may be keeps its first 11
// characters and a hash of the whole: still the same for the same
// volume, and unlike any other's.
func (s Service) DiskSerial(v Volume) string {
	serial := s.Name + "-" + v.Name
	if len(serial) <= MaxDiskSerial {
		return serial
	}
	sum := sha256.Sum256([]byte(serial))
	return serial[:11] + "-" + hex.EncodeToString(sum[:4])
}

// SizeOrDefault is a named volume's size.
func (v Volume) SizeOrDefault() string {
	if v.Size == "" {
		return DefaultVolumeSize
	}
	return v.Size
}

// NamedVolumes returns the service's named volumes, without its shares.
func (s Service) NamedVolumes() []Volume {
	var out []Volume
	for _, v := range s.Volumes {
		if v.Share == "" {
			out = append(out, v)
		}
	}
	return out
}

// Shares returns the service's shares, without its named volumes.
func (s Service) Shares() []Volume {
	var out []Volume
	for _, v := range s.Volumes {
		if v.Share != "" {
			out = append(out, v)
		}
	}
	return out
}

type Resources struct {
	CPU    int    `yaml:"cpu"`
	Memory string `yaml:"memory"`
	Disk   string `yaml:"disk"`
}

type Auth struct {
	Keycloak bool     `yaml:"keycloak"`
	Roles    []string `yaml:"roles"`
}

type Domain struct {
	Subdomain string `yaml:"subdomain"`
}

type Observability struct {
	Metrics bool `yaml:"metrics"`
	// Logs is nil when omitted: logs are shipped unless set to false.
	Logs *bool `yaml:"logs"`
}

// ShipsLogs reports whether the project's services send their logs to
// the platform's observability stack: yes, unless observability.logs is
// false.
func (m *Manifest) ShipsLogs() bool {
	return m.Observability == nil || m.Observability.Logs == nil || *m.Observability.Logs
}

type Email struct {
	Provider    string `yaml:"provider"`
	FromAddress string `yaml:"fromAddress"`
	FromName    string `yaml:"fromName,omitempty"`
}

// WebService is the name, and WebRuntime the runtime, of the service a
// web frontend is deployed as: built like the others, deployed to a
// Cloudflare Worker instead of an LXC (ADR-0022).
const (
	WebService = "web"
	WebRuntime = "web"
)

// IsWeb reports whether s is a web frontend.
func (s Service) IsWeb() bool { return s.Runtime == WebRuntime }

// FromImage reports whether s is an application from a published image,
// which urbex pulls rather than builds.
func (s Service) FromImage() bool { return s.Image != "" }

// Built returns the deployables built from the project's repository: a
// Komodo Build each, released and promoted by commit and release.
func Built(services []Service) []Service {
	var out []Service
	for _, svc := range services {
		if !svc.FromImage() {
			out = append(out, svc)
		}
	}
	return out
}

// FromImages returns the deployables from published images.
func FromImages(services []Service) []Service {
	var out []Service
	for _, svc := range services {
		if svc.FromImage() {
			out = append(out, svc)
		}
	}
	return out
}

// Service returns the deployable named name.
func (m *Manifest) Service(name string) (Service, bool) {
	for _, svc := range m.Deployables() {
		if svc.Name == name {
			return svc, true
		}
	}
	return Service{}, false
}

// EnvironmentList returns the stack's environments: what the manifest
// says, staging and prod by default.
func (m *Manifest) EnvironmentList() []string {
	if len(m.Environments) == 0 {
		return []string{"staging", "prod"}
	}
	return m.Environments
}

// HasEnvironment reports whether the stack has env.
func (m *Manifest) HasEnvironment(env string) bool {
	for _, e := range m.EnvironmentList() {
		if e == env {
			return true
		}
	}
	return false
}

// LeadingEnvironment is the environment a change goes to first, and the
// one urbex.yaml follows: staging, or prod for a stack that has only
// production.
func (m *Manifest) LeadingEnvironment() string {
	if m.HasEnvironment("staging") {
		return "staging"
	}
	return "prod"
}

// SingleEnvironment reports whether the stack has only production:
// release and promote don't apply to it.
func (m *Manifest) SingleEnvironment() bool { return !m.HasEnvironment("staging") }

// Unsupported returns what the manifest declares that the schema accepts
// but urbex doesn't act on yet - refused rather than ignored - what the
// links between applications get wrong, names used twice, what an
// application from an image can't do without a port, and volumes that
// would be mounted twice.
func (m *Manifest) Unsupported() []string {
	var out []string
	for _, svc := range m.Services {
		names, paths := map[string]bool{}, map[string]bool{}
		for _, v := range svc.Volumes {
			key := "volume " + v.Name
			if v.Share != "" {
				key = "share " + v.Share
			}
			if names[key] {
				out = append(out, fmt.Sprintf("services %s: %s is declared twice", svc.Name, key))
			}
			if paths[v.Path] {
				out = append(out, fmt.Sprintf("services %s: two volumes are mounted at %s", svc.Name, v.Path))
			}
			names[key], paths[v.Path] = true, true
		}
		out = append(out, svc.deviceErrors()...)
		if svc.Port == 0 && svc.Public {
			out = append(out, fmt.Sprintf("services %s: public needs a port", svc.Name))
		}
		if svc.Port == 0 && svc.Healthcheck != "" {
			out = append(out, fmt.Sprintf("services %s: healthcheck needs a port", svc.Name))
		}
		if svc.IsVM() {
			out = append(out, svc.vmErrors()...)
		}
	}
	out = append(out, m.nameErrors()...)
	out = append(out, m.groupErrors()...)
	out = append(out, m.networkErrors()...)
	return append(out, m.linkErrors()...)
}

// nameErrors are the names more than one application has: its machine,
// folder, image and Stack are named after it, so one would take the
// other's place. A web frontend is deployed as the service "web".
func (m *Manifest) nameErrors() []string {
	var out []string
	count := map[string]int{}
	for _, svc := range m.Services {
		count[svc.Name]++
		if count[svc.Name] == 2 {
			out = append(out, fmt.Sprintf("services %s: the name is used more than once: give each service its own", svc.Name))
		}
	}
	if m.Frontend != nil && m.Frontend.Type == "web" && count[WebService] > 0 {
		out = append(out, fmt.Sprintf("services %s: the web frontend is deployed under this name: rename the service", WebService))
	}
	return out
}

// Deployables returns what an environment of the project runs: its
// services and, if it has one, its web frontend.
func (m *Manifest) Deployables() []Service {
	out := append([]Service{}, m.Services...)
	if m.Frontend != nil && m.Frontend.Type == "web" {
		out = append(out, Service{Name: WebService, Runtime: WebRuntime, Frontend: m.Frontend})
	}
	return out
}

// deviceErrors is what's wrong with the service's devices: each a file
// under /dev, named once.
func (s Service) deviceErrors() []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range s.Devices {
		if !strings.HasPrefix(d, "/dev/") || path.Clean(d) != d || strings.ContainsAny(d, ", \t=") {
			out = append(out, fmt.Sprintf("services %s: device %s is not a file under /dev", s.Name, d))
		}
		if seen[d] {
			out = append(out, fmt.Sprintf("services %s: device %s is declared twice", s.Name, d))
		}
		seen[d] = true
	}
	return out
}

// vmErrors is what an application in a VM declares that a VM can't
// have, or doesn't have yet.
func (s Service) vmErrors() []string {
	var out []string
	if s.Resources != nil && s.Resources.Memory != "" {
		mb, err := sizeparse.MB(s.Resources.Memory)
		if minMB, _ := sizeparse.MB(MinVMMemory); err == nil && mb < minMB {
			out = append(out, fmt.Sprintf("services %s: a VM needs at least %s of memory, not %s", s.Name, MinVMMemory, s.Resources.Memory))
		}
	}
	if s.Resources != nil && s.Resources.Disk != "" {
		gb, err := sizeparse.GB(s.Resources.Disk)
		if minGB, _ := sizeparse.GB(MinVMDisk); err == nil && gb < minGB {
			out = append(out, fmt.Sprintf("services %s: a VM needs a disk of at least %s, not %s", s.Name, MinVMDisk, s.Resources.Disk))
		}
	}
	if len(s.Shares()) > 0 {
		// The VM mounts a share itself, over NFS or SMB: urbforge/urbex-cli#83.
		out = append(out, fmt.Sprintf("services %s: shares are not available in a VM yet (urbforge/urbex-cli#83): use machine: lxc", s.Name))
	}
	return out
}

// groupErrors are what ADR-0037 refuses of the LXC groups: a group named
// after an application that isn't in it (their internal names would
// collide), LXCs and VMs in one group, and two applications of a group
// publishing the same port.
// networkErrors is what's wrong with the applications that join
// another's network: the other must be an application of the same group
// - one machine - that joins none itself, and one that joins can't be a
// provider of an interface, which publishes its own port.
func (m *Manifest) networkErrors() []string {
	var out []string
	for _, svc := range m.Services {
		if svc.Network == "" {
			continue
		}
		other, ok := m.service(svc.Network)
		switch {
		case svc.Network == svc.Name:
			out = append(out, fmt.Sprintf("services %s: network is itself", svc.Name))
		case !ok:
			out = append(out, fmt.Sprintf("services %s: network %s, which urbex.yaml does not declare", svc.Name, svc.Network))
		case svc.LXC == "" || other.LXC != svc.LXC:
			out = append(out, fmt.Sprintf("services %s: joins the network of %s, which must be in the same group: give both the same lxc", svc.Name, svc.Network))
		case other.Network != "":
			out = append(out, fmt.Sprintf("services %s: joins the network of %s, which joins %s's itself: join %s directly", svc.Name, svc.Network, other.Network, other.Network))
		}
		if svc.Provides != "" {
			out = append(out, fmt.Sprintf("services %s: provides %s, which needs a network of its own: it can't join %s's", svc.Name, svc.Provides, svc.Network))
		}
	}
	return out
}

func (m *Manifest) groupErrors() []string {
	var out []string
	names := map[string]bool{}
	for _, svc := range m.Services {
		names[svc.Name] = true
	}
	for _, g := range m.Groups() {
		if len(g.Services) == 1 && g.Services[0].LXC == "" {
			continue
		}
		if names[g.Name] {
			in := false
			for _, svc := range g.Services {
				in = in || svc.Name == g.Name
			}
			if !in {
				out = append(out, fmt.Sprintf("lxc %s: is the name of application %s, which isn't in it", g.Name, g.Name))
			}
		}
		ports := map[int]string{}
		for _, svc := range g.Services {
			if svc.IsVM() != g.IsVM() {
				out = append(out, fmt.Sprintf("lxc %s: %s and %s run on different machines (lxc, vm); a group is one machine", g.Name, g.Services[0].Name, svc.Name))
			}
			if svc.Port == 0 {
				continue
			}
			if other, ok := ports[svc.Port]; ok && other != svc.Name {
				out = append(out, fmt.Sprintf("lxc %s: %s and %s both publish port %d on the same machine", g.Name, other, svc.Name, svc.Port))
			}
			ports[svc.Port] = svc.Name
		}
	}
	return out
}
