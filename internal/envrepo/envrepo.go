// Package envrepo reads and writes the environments/ tree of the GitOps
// repo, which holds - one folder per environment - how each service
// runs, its configuration, its secrets, and the version to deploy:
//
//	environments/<env>/<project>/<service>/
//	    compose.yaml        generated from urbex.yaml; owned by urbex
//	    version.env         VERSION=1.4.2 (a release) or VERSION=a1b2c3d (a
//	                        commit of main); TRACK=main if it follows main;
//	                        VERSION=17.6@sha256:... (a published image's
//	                        tag and the digest it resolved to)
//	    config.env          non-secret configuration
//	    secrets.sops.env    secrets, SOPS-encrypted once there are any
//
// Komodo deploys each of these folders as a Stack. An environment that
// follows main (staging, by default) gets its VERSION rewritten by Komodo
// after every build of main. See
// docs/decisions/0020-trunk-releases-gitops-environments.md and
// docs/decisions/0021-staging-follows-main.md in urbforge/urbex.
package envrepo

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/secrets"
	"github.com/urbforge/urbex-cli/internal/sizeparse"
)

// Names of the files in a service's folder.
const (
	ComposeFile = "compose.yaml"
	VersionFile = "version.env"
	ConfigFile  = "config.env"
	SecretsFile = secrets.FileName

	// GeneratedFile and GeneratedSecretsFile are what urbex generates for
	// an application that provides or uses something (ADR-0028,
	// Generated variables); they are loaded after the user's files.
	GeneratedFile        = "urbex.env"
	GeneratedSecretsFile = secrets.GeneratedFileName

	// DefaultsFile holds the defaults urbex sets for an application (see
	// Defaults); it is loaded before the user's files, so a value there
	// overrides it.
	DefaultsFile = "urbex.defaults.env"

	// SecretsEnvVar names the variable through which the compose file
	// finds the decrypted secrets at deploy time: Komodo runs `docker
	// compose up` through a wrapper that has sops decrypt them to a
	// temporary file and passes its path here. GeneratedSecretsEnvVar
	// does the same for the generated ones.
	SecretsEnvVar          = "URBEX_SECRETS_FILE"
	GeneratedSecretsEnvVar = "URBEX_GENERATED_SECRETS_FILE"
	// The secrets with several lines, which the raw format can't hold,
	// are in files of their own (secrets.QuotedPrefix), read in the
	// default one.
	SecretLinesEnvVar          = "URBEX_SECRETS_LINES_FILE"
	GeneratedSecretLinesEnvVar = "URBEX_GENERATED_SECRETS_LINES_FILE"

	// WaitImage runs a Stack's wait for what its application uses: it has
	// pg_isready and a busybox with wget.
	WaitImage = "docker.io/library/postgres:17-alpine"
)

// The wait's probing of a provider (urbforge/urbex-cli#43).
const (
	// WaitProbeInterval is the time between two probes of a provider
	// that answers, while the wait watches it for
	// manifest.ReadyStableSeconds (a sleep argument): short enough to
	// see a restart that lasts less than a second.
	WaitProbeInterval = "0.25"
	// WaitMaxBackoffSeconds caps the doubling wait between the probes of
	// a provider that doesn't answer (plus up to as much again of jitter).
	WaitMaxBackoffSeconds = 8
)

// Root is the environments tree, relative to the GitOps repo root.
const Root = "environments"

// ServiceDir is a service's folder relative to the GitOps repo root, with
// forward slashes - as Komodo wants its Stack run directory.
func ServiceDir(env, project, service string) string {
	return path.Join(Root, env, project, service)
}

// ProjectDir is a project's folder in an environment, relative to the
// GitOps repo root.
func ProjectDir(env, project string) string {
	return path.Join(Root, env, project)
}

// Repo is a working copy of the GitOps repo.
type Repo struct {
	Path string
	// KeepVariables leaves the services' variables as the last apply left
	// them: WriteService doesn't bring the changes of urbex.yaml's env. For
	// urbex deploy, so that a rollback changes the version alone.
	KeepVariables bool
	// Timezone is the platform's time zone, which the services get as TZ;
	// "" leaves them their image's, UTC.
	Timezone string
}

func (r Repo) file(env, project, service, name string) string {
	return filepath.Join(r.Path, filepath.FromSlash(ServiceDir(env, project, service)), name)
}

// GeneratedSecretsPath is the path of a service's encrypted generated
// file.
func (r Repo) GeneratedSecretsPath(env, project, service string) string {
	return r.file(env, project, service, GeneratedSecretsFile)
}

// GeneratedKeys are the variables urbex generates for a service in env,
// plain and encrypted: the ones its user can't set (ADR-0030).
func (r Repo) GeneratedKeys(env, project, service string) ([]string, error) {
	plain, err := secrets.Keys(r.file(env, project, service, GeneratedFile))
	if err != nil {
		return nil, err
	}
	kept, err := secrets.Keys(r.GeneratedSecretsPath(env, project, service))
	if err != nil {
		return nil, err
	}
	return append(plain, kept...), nil
}

// SecretsPath is the path of a service's encrypted secrets file.
func (r Repo) SecretsPath(env, project, service string) string {
	return r.file(env, project, service, SecretsFile)
}

// Exists reports whether a project has a folder in env, i.e. has been
// applied there.
func (r Repo) Exists(env, project string) bool {
	info, err := os.Stat(filepath.Join(r.Path, filepath.FromSlash(ProjectDir(env, project))))
	return err == nil && info.IsDir()
}

// WriteService writes what urbex owns in a service's folder: it always
// regenerates compose.yaml from the manifest, brings the manifest's env
// block to config.env, except what was edited there by hand (see
// EnvChange), and creates an empty secrets file and - if followMain - a
// version file that follows main, only if they don't exist yet.
func (r Repo) WriteService(env, project string, svc manifest.Service, image string, followMain bool, links *Links) error {
	dir := filepath.Join(r.Path, filepath.FromSlash(ServiceDir(env, project, svc.Name)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// First: it reads the generated files as the last apply left them.
	_, err := os.Stat(filepath.Join(dir, ConfigFile))
	if !r.KeepVariables || os.IsNotExist(err) {
		if err := r.writeEnv(env, project, svc); err != nil {
			return err
		}
	}
	// A deploy leaves the values as the last apply left them, and with
	// them the format the secrets are read in.
	raw := !r.KeepVariables
	if !raw {
		if raw, err = r.LiteralSecrets(env, project, svc.Name); err != nil {
			return err
		}
	}
	defaultsPath := filepath.Join(dir, DefaultsFile)
	defaults, err := r.defaults(env, project, svc)
	if err != nil {
		return err
	}
	if defaults != nil {
		if err := os.WriteFile(defaultsPath, []byte(renderDefaults(defaults)), 0o644); err != nil {
			return err
		}
	} else if err := os.Remove(defaultsPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ComposeFile), []byte(renderCompose(env, project, svc, image, links, defaults != nil, raw)), 0o644); err != nil {
		return err
	}
	if links != nil {
		if err := os.WriteFile(filepath.Join(dir, GeneratedFile), []byte(renderGenerated(links.Env, raw)), 0o644); err != nil {
			return err
		}
		if err := ensureGeneratedSecrets(filepath.Join(dir, GeneratedSecretsFile)); err != nil {
			return err
		}
	}
	if err := secrets.EnsureFile(filepath.Join(dir, SecretsFile)); err != nil {
		return err
	}
	versionPath := filepath.Join(dir, VersionFile)
	if _, err := os.Stat(versionPath); os.IsNotExist(err) && followMain {
		return writeVersionFile(versionPath, VersionFileState{Track: true})
	}
	return nil
}

// LiteralSecrets reports whether the service gets its secrets as they are:
// true once an apply with this version, or a newer one, has written its
// compose file, and for a service that has none yet.
func (r Repo) LiteralSecrets(env, project, service string) (bool, error) {
	data, err := os.ReadFile(r.file(env, project, service, ComposeFile))
	if os.IsNotExist(err) {
		return true, nil
	}
	return strings.Contains(string(data), rawFormat), err
}

// VersionFileState is what a service's version.env says.
type VersionFileState struct {
	// Version is what to run: a release ("1.4.2") or the short hash of a
	// commit of main ("a1b2c3d"); for an application from a published
	// image, its tag and digest ("17.6@sha256:..."). "" if nothing is set
	// yet.
	Version string
	// Track is whether the environment follows main: Komodo then sets
	// Version to every new build of main.
	Track bool
}

// Version returns what a service's version.env says in env; the zero
// value if it has none.
func (r Repo) Version(env, project, service string) (VersionFileState, error) {
	data, err := os.ReadFile(r.file(env, project, service, VersionFile))
	if os.IsNotExist(err) {
		return VersionFileState{}, nil
	}
	if err != nil {
		return VersionFileState{}, err
	}
	var st VersionFileState
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "VERSION="); ok {
			st.Version = v
		}
		if line == "TRACK=main" {
			st.Track = true
		}
	}
	return st, nil
}

// SetVersion sets what a service runs in env. The service's folder must
// already exist (urbex apply creates it).
func (r Repo) SetVersion(env, project, service string, st VersionFileState) error {
	p := r.file(env, project, service, VersionFile)
	if _, err := os.Stat(filepath.Dir(p)); err != nil {
		return fmt.Errorf("%s/%s has no folder in environment %s - run 'urbex apply %s' first", project, service, env, env)
	}
	return writeVersionFile(p, st)
}

func writeVersionFile(path string, st VersionFileState) error {
	var b strings.Builder
	if strings.Contains(st.Version, "@") {
		b.WriteString("# What this application runs here: its image's tag and the digest it\n")
		b.WriteString("# resolved to, kept until changed even if the tag moves. Change it - urbex\n")
		b.WriteString("# deploy --update or --version, urbex promote, or by hand - and push:\n")
		b.WriteString("# Komodo deploys it.\n")
	} else {
		b.WriteString("# What this service runs here: a release (VERSION=1.4.2) or a commit of\n")
		b.WriteString("# main (VERSION=a1b2c3d). Change it - urbex deploy, urbex promote, or by\n")
		b.WriteString("# hand - and push: Komodo deploys it.\n")
	}
	if st.Track {
		b.WriteString("#\n# TRACK=main: Komodo sets VERSION to every new build of main. Remove the\n")
		b.WriteString("# line (urbex deploy --version does) to stay on a version.\n")
	}
	if st.Version != "" {
		b.WriteString("VERSION=" + st.Version + "\n")
	}
	if st.Track {
		b.WriteString("TRACK=main\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// RemoveProject deletes a project's folder in env.
func (r Repo) RemoveProject(env, project string) error {
	return os.RemoveAll(filepath.Join(r.Path, filepath.FromSlash(ProjectDir(env, project))))
}

// Services lists the services of project that urbex has written a folder
// for in env, sorted: those of the last apply, whether urbex.yaml still
// declares them or not. A folder without a compose.yaml of urbex's is
// someone else's, and left out.
func (r Repo) Services(env, project string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(r.Path, filepath.FromSlash(ProjectDir(env, project))))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var services []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(r.file(env, project, e.Name(), ComposeFile))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if strings.HasPrefix(string(data), generatedMark) {
			services = append(services, e.Name())
		}
	}
	return services, nil
}

// generatedMark starts every compose.yaml urbex writes.
const generatedMark = "# Generated by urbex "

// RemoveService deletes a service's folder in env.
func (r Repo) RemoveService(env, project, service string) error {
	return os.RemoveAll(filepath.Join(r.Path, filepath.FromSlash(ServiceDir(env, project, service))))
}

// Environments lists the environments in which project has a folder.
func (r Repo) Environments(project string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(r.Path, Root))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var envs []string
	for _, e := range entries {
		if e.IsDir() && r.Exists(e.Name(), project) {
			envs = append(envs, e.Name())
		}
	}
	return envs, nil
}

// JavaOptionsVar is the variable the java launcher reads its options
// from, before the jar's: Urbex gives a `runtime: java` application its
// heap limit there, and leaves JAVA_TOOL_OPTIONS to the application.
const JavaOptionsVar = "JDK_JAVA_OPTIONS"

// javaMemoryMargin is the memory, in MiB, of a `runtime: java`
// application's share of its machine that its JVM is not told about:
// the LXC's system, Docker, and what the JVM uses beyond its own
// accounting.
const javaMemoryMargin = 256

// Defaults are the variables urbex gives an application in DefaultsFile,
// which the user's files override; nil for none. A `runtime: java`
// application gets its JVM sized on its own memory
// (urbforge/urbex-cli#202): in Docker on an LXC the JVM sees no memory
// limit - the container's cgroup has none, and the LXC's is above the
// cgroup namespace's root - so it sizes its heap on the Proxmox node's
// memory, and can grow far past its LXC's, then swap or be OOM-killed.
// -XX:MaxRAM tells it what it has: the application's memory
// (resources.memory, its share of the machine) less javaMemoryMargin,
// at least half of it; the JVM's default percentages apply to that.
//
// timezone, if set, is TZ (urbforge/urbex-cli#227), but not for a
// database, which stays in UTC: its zone decides what it stores.
func Defaults(svc manifest.Service, timezone string) map[string]string {
	vars := javaDefaults(svc)
	if timezone != "" && !svc.IsWeb() && !isDatabase(svc) {
		if vars == nil {
			vars = map[string]string{}
		}
		vars[TimezoneVar] = timezone
	}
	return vars
}

func javaDefaults(svc manifest.Service) map[string]string {
	if svc.Runtime != "java" || svc.FromImage() {
		return nil
	}
	mb, err := sizeparse.MB(svc.ResourcesOrDefault().Memory)
	if err != nil || mb <= 0 {
		return nil
	}
	return map[string]string{JavaOptionsVar: fmt.Sprintf("-XX:MaxRAM=%dm", JavaMaxRAM(mb))}
}

// JavaMaxRAM is the memory, in MiB, the JVM of an application with mb
// MiB is told it has.
func JavaMaxRAM(mb int) int {
	return max(mb-javaMemoryMargin, mb/2)
}

// renderCompose is a service's compose file. The image tag and the
// secrets are left to deploy time: VERSION comes from version.env, which
// Komodo passes to compose as an --env-file, and the decrypted secrets
// file from SecretsEnvVar (absent, and then skipped, without secrets).
func renderCompose(env, project string, svc manifest.Service, image string, links *Links, defaults, raw bool) string {
	if svc.IsWeb() {
		return renderWebCompose(env, project, image)
	}
	var b strings.Builder
	b.WriteString("# Generated by urbex apply from the project's urbex.yaml - do not edit:\n")
	b.WriteString("# changes are overwritten. The version lives in " + VersionFile + ", configuration\n")
	b.WriteString("# in " + ConfigFile + ", secrets in " + SecretsFile + ".\n")
	b.WriteString("services:\n")
	b.WriteString("  app:\n")
	b.WriteString("    image: " + image + ":${VERSION}\n")
	b.WriteString("    restart: unless-stopped\n")
	writeKindLabels(&b, svc.Name, project, env)
	if links != nil && len(links.Waits) > 0 {
		b.WriteString("    depends_on:\n")
		b.WriteString("      wait:\n")
		b.WriteString("        condition: service_completed_successfully\n")
	}
	writeEnvFiles(&b, links != nil, defaults, raw)
	// An application from a published image reads its own variables: it
	// gets no PORT, and publishes its port only if it declares one.
	vars := map[string]string{}
	if !svc.FromImage() {
		vars["PORT"] = fmt.Sprint(svc.Port)
	}
	for k, v := range svc.Extra {
		vars[k] = v
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		b.WriteString("    environment:\n")
	}
	for _, k := range keys {
		fmt.Fprintf(&b, "      %s: %q\n", k, vars[k])
	}
	// A network others join belongs to the net service of the
	// application they join, which publishes every port on it: the
	// application and the ones that join it have none of their own, and
	// the application can be recreated without the others losing it.
	switch {
	case svc.Network != "":
		fmt.Fprintf(&b, "    network_mode: \"container:%s\"\n", NetContainer(project, svc.Network, env))
	case len(svc.Joiners) > 0:
		b.WriteString("    network_mode: \"service:net\"\n")
	case svc.Port != 0:
		b.WriteString("    ports:\n")
		fmt.Fprintf(&b, "      - \"%d:%d\"\n", svc.Port, svc.Port)
	}
	if len(svc.Capabilities) > 0 {
		b.WriteString("    cap_add:\n")
		for _, c := range svc.Capabilities {
			fmt.Fprintf(&b, "      - %s\n", c)
		}
	}
	if svc.Provides == manifest.InterfacePostgres {
		b.WriteString("    ports:\n")
		b.WriteString("      - \"5432:5432\"\n")
	}
	// A named volume is a Docker named volume on the folder its mount
	// point of the LXC is (ADR-0028). Docker fills it, the first time,
	// with what the image keeps at path and its owners, so an image that
	// doesn't run as root can write to it. A container doesn't start
	// when the folder isn't there, so it can't write to the LXC's own
	// disk. A share is a folder of the node, bound as it is.
	if len(svc.Volumes) > 0 {
		b.WriteString("    volumes:\n")
	}
	for _, v := range svc.Volumes {
		switch {
		case v.Share != "":
			ro := ""
			if v.ReadOnly {
				ro = ":ro"
			}
			fmt.Fprintf(&b, "      - %s:%s%s\n", svc.LXCPath(v), v.Path, ro)
		default:
			fmt.Fprintf(&b, "      - %s:%s\n", v.Name, v.Path)
		}
	}
	// A device file of the machine, passed as it is: on an LXC, once the
	// operator has bound it from the node.
	if len(svc.Devices) > 0 {
		b.WriteString("    devices:\n")
	}
	for _, d := range svc.Devices {
		fmt.Fprintf(&b, "      - %s:%s\n", d, d)
	}
	if svc.Healthcheck != "" && svc.Port != 0 {
		b.WriteString("    healthcheck:\n")
		probe := HealthProbe(fmt.Sprintf("http://localhost:%d%s", svc.Port, svc.Healthcheck))
		if svc.Healthcheck == manifest.HealthcheckTCP {
			probe = strings.ReplaceAll(TCPProbe(svc.Port), "$", "$$")
		}
		fmt.Fprintf(&b, "      test: [\"CMD-SHELL\", %q]\n", probe)
		b.WriteString("      interval: 30s\n")
		b.WriteString("      timeout: 5s\n")
		b.WriteString("      retries: 3\n")
	}
	if svc.Provides == manifest.InterfacePostgres {
		// The official image has no healthcheck, and a running container
		// would let the applications that use it start while initdb runs
		// (ADR-0030): it is healthy when the server takes connections.
		b.WriteString("    healthcheck:\n")
		b.WriteString("      test: [\"CMD-SHELL\", \"pg_isready -h 127.0.0.1 -U $$POSTGRES_USER -d $$POSTGRES_DB\"]\n")
		b.WriteString("      interval: 5s\n")
		b.WriteString("      timeout: 5s\n")
		b.WriteString("      retries: 30\n")
	}
	if links != nil && len(links.Waits) > 0 {
		writeWait(&b, links, raw)
	}
	if len(svc.Joiners) > 0 {
		writeNet(&b, project, env, svc)
	}
	if named := svc.NamedVolumes(); len(named) > 0 {
		b.WriteString("volumes:\n")
		for _, v := range named {
			fmt.Fprintf(&b, "  %s:\n", v.Name)
			b.WriteString("    driver: local\n")
			b.WriteString("    driver_opts:\n")
			b.WriteString("      type: none\n")
			b.WriteString("      o: bind\n")
			fmt.Fprintf(&b, "      device: %s\n", svc.LXCPath(v))
		}
	}
	return b.String()
}

// AppContainer is the name Docker gives an application's container: its
// Stack's compose project (the Stack's name), service app.
func AppContainer(project, service, env string) string {
	return project + "-" + service + "-" + env + "-app-1"
}

// NetContainer is the container that holds the network of an application
// others join: its Stack's net service.
func NetContainer(project, service, env string) string {
	return project + "-" + service + "-" + env + "-net-1"
}

// NetImage holds the network: it only sleeps. RejoinImage runs the
// rejoin service: the Docker CLI.
const (
	NetImage    = "docker.io/library/busybox:1.37.0"
	RejoinImage = "docker.io/library/docker:28.5.1-cli"
)

// rejoinScript is what the rejoin service runs, with NET and MEMBERS
// set: once when it starts, and each time the net container starts, a
// member that is stopped, or started before the net container's last
// start, is restarted and joins the network anew. One started after it
// is left alone. A member joined the net container by its ID, which
// stays across a restart of the machine: they come back in any order,
// and this puts them on the network again.
const rejoinScript = `started() { docker inspect -f '{{.State.StartedAt}}' "$$1" 2>/dev/null | cut -c1-19; }
before() { [ "$$1" != "$$2" ] && [ "$$(printf '%s\n%s\n' "$$1" "$$2" | sort | head -n 1)" = "$$1" ]; }
rejoin() {
  [ "$$(docker inspect -f '{{.State.Running}}' "$$NET" 2>/dev/null)" = true ] || return 0
  since=$$(started "$$NET")
  for m in $$MEMBERS; do
    docker inspect "$$m" >/dev/null 2>&1 || continue
    if [ "$$(docker inspect -f '{{.State.Running}}' "$$m")" != true ] || before "$$(started "$$m")" "$$since"; then
      echo "$$m: joining $$NET's network again"
      docker restart "$$m" >/dev/null || echo "$$m: could not restart it"
    fi
  done
}
rejoin
docker events --filter "container=$$NET" --filter event=start --format '{{.Status}}' |
  while read -r status; do rejoin; done
`

// writeNet adds the services of an application others join
// (urbforge/urbex-cli#139): net holds the network they all share and
// publishes every port on it - the application's and theirs - so that
// the application can be recreated, with a new version, without the
// others losing the network; rejoin restarts them all onto it when net
// itself has started again.
func writeNet(b *strings.Builder, project, env string, svc manifest.Service) {
	var ports []int
	if svc.Port != 0 {
		ports = append(ports, svc.Port)
	}
	members := []string{AppContainer(project, svc.Name, env)}
	for _, j := range svc.Joiners {
		if j.Port != 0 {
			ports = append(ports, j.Port)
		}
		members = append(members, AppContainer(project, j.Name, env))
	}
	b.WriteString("\n  # Holds the network app and the applications that join it share.\n")
	b.WriteString("  net:\n")
	b.WriteString("    image: " + NetImage + "\n")
	b.WriteString("    restart: unless-stopped\n")
	writeKindLabels(b, svc.Name+"-net", project, env)
	b.WriteString("    command: [\"sleep\", \"infinity\"]\n")
	if len(ports) > 0 {
		b.WriteString("    ports:\n")
	}
	for _, p := range ports {
		fmt.Fprintf(b, "      - \"%d:%d\"\n", p, p)
	}
	b.WriteString("\n  # Puts app and the applications that join it back on net's network\n")
	b.WriteString("  # when net has started again (a restart of the machine).\n")
	b.WriteString("  rejoin:\n")
	b.WriteString("    image: " + RejoinImage + "\n")
	b.WriteString("    restart: unless-stopped\n")
	writeKindLabels(b, svc.Name+"-rejoin", project, env)
	b.WriteString("    environment:\n")
	fmt.Fprintf(b, "      NET: %q\n", NetContainer(project, svc.Name, env))
	fmt.Fprintf(b, "      MEMBERS: %q\n", strings.Join(members, " "))
	b.WriteString("    volumes:\n")
	b.WriteString("      - /var/run/docker.sock:/var/run/docker.sock\n")
	b.WriteString("    command:\n")
	b.WriteString("      - sh\n")
	b.WriteString("      - -c\n")
	b.WriteString("      - |\n")
	for _, line := range strings.Split(strings.TrimSuffix(rejoinScript, "\n"), "\n") {
		b.WriteString("        " + line + "\n")
	}
}

// HealthProbe is the shell command an application's healthcheck runs:
// a GET of url with wget, or with curl when the image has no wget (as
// Vaultwarden's, Jellyfin's and nginx's don't), and a failure that says
// so when it has neither. An image without a shell (distroless) can't
// run it: Docker reports that /bin/sh is missing.
//
// A GET, not wget --spider: GNU wget's spider sends HEAD, which some
// health endpoints refuse (Gluetun's control server answers 405), while
// busybox's sends GET - the same image would pass or fail by its wget.
func HealthProbe(url string) string {
	u := shellQuote(url)
	return "if command -v wget >/dev/null 2>&1; then wget -q -O /dev/null " + u +
		"; elif command -v curl >/dev/null 2>&1; then curl -fsS -o /dev/null " + u +
		"; else echo 'urbex healthcheck: the image has neither wget nor curl' >&2; exit 1; fi"
}

// TCPProbe is the shell command of a tcp healthcheck: whether something
// listens on port, from the kernel's table of sockets (state 0A), IPv4's
// or IPv6's. It needs a shell and no other program, so it works in
// images with neither wget, curl nor nc, and it opens no connection that
// the application would log.
func TCPProbe(port int) string {
	return "for f in /proc/net/tcp /proc/net/tcp6; do [ -r $f ] || continue; " +
		fmt.Sprintf("while read -r _ local _ state _; do case $local/$state in *:%04X/0A) exit 0;; esac; done < $f; done; ", port) +
		fmt.Sprintf("echo 'urbex healthcheck: nothing listens on port %d' >&2; exit 1", port)
}

// shellQuote is s as one word for sh, in single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// configHeader is the first line of every config.env urbex creates, in
// every version.
const configHeader = "# Non-secret configuration of this service in this environment, as\n"

func renderConfig(vars map[string]string) string {
	var b strings.Builder
	b.WriteString(configHeader)
	b.WriteString("# KEY=value lines. urbex apply brings the changes of env in urbex.yaml\n")
	b.WriteString("# here; a value edited here is kept instead. Push: Komodo redeploys.\n")
	b.WriteString("# To write a value with $ or \" #\" here, put it in single quotes.\n")
	b.WriteString("# Secrets go in " + SecretsFile + " (urbex secret set).\n")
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

// renderWebCompose is the compose file of a web frontend: its image
// uploads the site to the environment's Cloudflare Worker (named, with
// the credentials, by the Stack's environment) and stays up, healthy once
// the upload worked.
func renderWebCompose(env, project, image string) string {
	var b strings.Builder
	b.WriteString("# Generated by urbex apply from the project's urbex.yaml - do not edit:\n")
	b.WriteString("# changes are overwritten. The version lives in " + VersionFile + ". This\n")
	b.WriteString("# deploys the web frontend to a Cloudflare Worker (ADR-0022).\n")
	b.WriteString("services:\n")
	b.WriteString("  deploy:\n")
	b.WriteString("    image: " + image + ":${VERSION}\n")
	b.WriteString("    restart: unless-stopped\n")
	writeKindLabels(&b, manifest.WebService, project, env)
	b.WriteString("    environment:\n")
	for _, v := range []string{"WORKER_NAME", "WORKER_HOSTNAME", "CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID"} {
		b.WriteString("      " + v + ": ${" + v + "}\n")
	}
	b.WriteString("    healthcheck:\n")
	b.WriteString("      test: [\"CMD\", \"test\", \"-f\", \"/tmp/deployed\"]\n")
	b.WriteString("      interval: 10s\n")
	b.WriteString("      start_period: 5m\n")
	b.WriteString("      retries: 3\n")
	return b.String()
}

// writeKindLabels writes the Docker labels the telemetry agent labels a
// project container's logs and metrics with (ADR-0027): an application's,
// even when it runs on a platform LXC, as the web frontends' deploy
// container does on the builder.
func writeKindLabels(b *strings.Builder, service, project, env string) {
	b.WriteString("    labels:\n")
	fmt.Fprintf(b, "      urbex.kind: %q\n", "app")
	fmt.Fprintf(b, "      urbex.service: %q\n", service)
	fmt.Fprintf(b, "      urbex.project: %q\n", project)
	fmt.Fprintf(b, "      urbex.env: %q\n", env)
}

// Deployment is a project's environment in the GitOps repo, with the
// services that have a folder there.
type Deployment struct {
	Env, Project string
	Services     []string
}

// Deployments lists every project environment in the repo, sorted by
// environment, then project.
func (r Repo) Deployments() ([]Deployment, error) {
	var out []Deployment
	envs, err := os.ReadDir(filepath.Join(r.Path, "environments"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, env := range envs {
		if !env.IsDir() {
			continue
		}
		projects, err := os.ReadDir(filepath.Join(r.Path, "environments", env.Name()))
		if err != nil {
			return nil, err
		}
		for _, p := range projects {
			if !p.IsDir() {
				continue
			}
			services, err := os.ReadDir(filepath.Join(r.Path, "environments", env.Name(), p.Name()))
			if err != nil {
				return nil, err
			}
			d := Deployment{Env: env.Name(), Project: p.Name()}
			for _, s := range services {
				if s.IsDir() {
					d.Services = append(d.Services, s.Name())
				}
			}
			out = append(out, d)
		}
	}
	return out, nil
}

// Port returns the port a service's compose file publishes, or 0.
func (r Repo) Port(env, project, service string) int {
	data, err := os.ReadFile(r.file(env, project, service, ComposeFile))
	if err != nil {
		return 0
	}
	m := publishedPort.FindSubmatch(data)
	if m == nil {
		return 0
	}
	port, _ := strconv.Atoi(string(m[1]))
	return port
}

var publishedPort = regexp.MustCompile(`(?m)^\s+- "(\d+):\d+"`)

// WebFrontend reports whether a service's compose file is a web
// frontend's, which deploys to a Cloudflare Worker (renderWebCompose),
// rather than a container's. The name alone can't tell: a container may
// be called web too (urbforge/urbex-cli#66).
func (r Repo) WebFrontend(env, project, service string) bool {
	data, err := os.ReadFile(r.file(env, project, service, ComposeFile))
	return err == nil && webFrontendCompose.Match(data)
}

var webFrontendCompose = regexp.MustCompile(`(?m)^\s+WORKER_NAME: \$\{WORKER_NAME\}$`)

// Links is what an application that provides or uses something gets in
// its folder besides the user's files (ADR-0028): the variables urbex
// generates for it, and what its Stack waits for before the application
// starts.
type Links struct {
	// Env are the generated variables that hold no password, written to
	// urbex.env. The ones that do are encrypted into urbex.sops.env by
	// whoever keeps the secrets.
	Env map[string]string
	// Waits are the applications this one uses, one probe each.
	Waits []Wait
	// WaitSeconds is how long the wait tries before giving up: the
	// application's depth in the graph times the budget.
	WaitSeconds int
}

// Wait is an application another one uses, as the wait probes it: for
// a postgres provider, that it takes connections; for any other, its
// healthcheck, which the manifest requires of it (a port answers before
// the application can take calls, unless the manifest says tcp).
type Wait struct {
	Name      string
	Interface string
	Host      string
	Port      int
	// Healthcheck is the provider's: an HTTP path or
	// manifest.HealthcheckTCP, "" for none.
	Healthcheck string
	// User and Database are, for a postgres provider, the application's
	// role and the database: its wait logs in with them, and the
	// password in the variable PasswordVar of its generated secrets.
	User, Database, PasswordVar string
}

// writeEnvFiles lists the files compose loads, later ones winning: urbex's
// defaults, the user's, then the generated ones.
// raw is how the secrets are read: see LiteralSecrets.
func writeEnvFiles(b *strings.Builder, generated, defaults, raw bool) {
	secretFiles := func(variable, file, linesVariable, linesFile string) {
		b.WriteString("      - path: ${" + variable + ":-" + file + "}\n")
		b.WriteString("        required: false\n")
		if raw {
			b.WriteString(rawFormat)
			b.WriteString("      - path: ${" + linesVariable + ":-" + linesFile + "}\n")
			b.WriteString("        required: false\n")
		}
	}
	b.WriteString("    env_file:\n")
	if defaults {
		b.WriteString("      - " + DefaultsFile + "\n")
	}
	b.WriteString("      - " + ConfigFile + "\n")
	secretFiles(SecretsEnvVar, "secrets.env", SecretLinesEnvVar, "secrets.lines.env")
	if generated {
		b.WriteString("      - " + GeneratedFile + "\n")
		secretFiles(GeneratedSecretsEnvVar, "urbex.secrets.env", GeneratedSecretLinesEnvVar, "urbex.secrets.lines.env")
	}
}

// writeWait writes the service that holds the application back until
// what it uses answers. It exits once they do (or gives up and fails the
// start), and the Stack ignores it once done (ignore_services). It lives
// in the Stack, so it holds for every way the Stack is deployed, the
// push of the GitOps repo included.
func writeWait(b *strings.Builder, l *Links, raw bool) {
	b.WriteString("\n  # Holds the application back until what it uses answers; see\n")
	b.WriteString("  # docs/decisions/0028-application-model.md (Order between stacks).\n")
	b.WriteString("  wait:\n")
	b.WriteString("    image: " + WaitImage + "\n")
	b.WriteString("    restart: \"no\"\n")
	for _, w := range l.Waits {
		if w.PasswordVar != "" {
			// The password it logs in with.
			writeEnvFiles(b, true, false, raw)
			break
		}
	}
	b.WriteString("    command:\n")
	b.WriteString("      - sh\n")
	b.WriteString("      - -c\n")
	b.WriteString("      - |\n")
	fmt.Fprintf(b, "        end=$$(( $$(date +%%s) + %d ))\n", l.WaitSeconds)
	// Ready once the provider has answered every probe, a quarter of a
	// second apart, for manifest.ReadyStableSeconds: a failed answer
	// starts the window over, so a provider in a crash loop shorter than
	// the window never passes. Every failure counts, a DNS hiccup too:
	// asking again would step over a restart as short as the time between
	// the two. The address is looked up when a window starts and probed
	// as is through it, so that a probe is quick and the probes close
	// together. While the provider doesn't answer, the probes back off
	// exponentially, with jitter, so that the consumers of a provider
	// that comes back don't all probe it at once. Each provider's probe
	// is the function probe, given the address.
	b.WriteString("        wait_for() {\n")
	b.WriteString("          since= delay=1\n")
	b.WriteString("          while :; do\n")
	b.WriteString("            now=$$(date +%s)\n")
	b.WriteString("            [ -z \"$$since\" ] && ip=$$(getent hosts \"$$host\" | awk '{ print $$1; exit }')\n")
	b.WriteString("            if [ -n \"$$ip\" ] && probe \"$$ip\"; then\n")
	b.WriteString("              [ -z \"$$since\" ] && since=$$now\n")
	fmt.Fprintf(b, "              [ $$((now - since)) -ge %d ] && break\n", manifest.ReadyStableSeconds)
	b.WriteString("              delay=1\n")
	b.WriteString("            else\n")
	b.WriteString("              since=\n")
	b.WriteString("            fi\n")
	b.WriteString("            [ $$(date +%s) -ge $$end ] && { echo \"wait: gave up waiting for $$name\"; return 1; }\n")
	fmt.Fprintf(b, "            if [ -n \"$$since\" ]; then sleep %s; continue; fi\n", WaitProbeInterval)
	// $RANDOM isn't POSIX: busybox's sh (the wait image's) has it, dash
	// hasn't; without it the probes back off with no jitter.
	b.WriteString("            sleep $$((delay + $${RANDOM:-0} % (delay + 1)))\n")
	fmt.Fprintf(b, "            [ $$delay -lt %d ] && delay=$$((delay * 2))\n", WaitMaxBackoffSeconds)
	b.WriteString("          done\n")
	b.WriteString("          echo \"wait: $$name is ready\"\n")
	b.WriteString("        }\n")
	for _, w := range l.Waits {
		if w.Interface == manifest.InterfacePostgres && w.PasswordVar != "" {
			// Ready once the application's own role logs in: the server
			// takes connections, and apply has made its role.
			fmt.Fprintf(b, "        name=%s host=%s; probe() { PGPASSWORD=\"$$%s\" PGCONNECT_TIMEOUT=2 psql -X -w -q -A -t -h \"$$1\" -p %d -U %s -d %s -c 'select 1' >/dev/null 2>&1; }; wait_for || exit 1\n",
				w.Name, w.Host, w.PasswordVar, w.Port, w.User, w.Database)
			continue
		}
		if w.Interface == manifest.InterfacePostgres {
			fmt.Fprintf(b, "        name=%s host=%s; probe() { pg_isready -q -t 2 -h \"$$1\" -p %d; }; wait_for || exit 1\n", w.Name, w.Host, w.Port)
			continue
		}
		if w.Healthcheck == manifest.HealthcheckTCP {
			// The wait has a network of its own, so a port nothing
			// listens on is refused here, although Docker's proxy would
			// accept the connection on the provider's machine itself.
			fmt.Fprintf(b, "        name=%s host=%s; probe() { nc -z -w 2 \"$$1\" %d; }; wait_for || exit 1\n", w.Name, w.Host, w.Port)
			continue
		}
		// To the address, as the provider's name; a GET, as HealthProbe's.
		fmt.Fprintf(b, "        name=%s host=%s; probe() { wget -q -O /dev/null -T 2 --header \"Host: %s:%d\" \"http://$$1:%d%s\"; }; wait_for || exit 1\n",
			w.Name, w.Host, w.Host, w.Port, w.Port, w.Healthcheck)
	}
}

// configVars are the variables of env that go to config.env: the ones
// with a reference to something urbex generates are resolved at apply and
// kept in the generated files.
func configVars(vars map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range vars {
		if len(manifest.References(v)) == 0 {
			out[k] = v
		}
	}
	return out
}

func renderGenerated(vars map[string]string, quote bool) string {
	var b strings.Builder
	b.WriteString("# Generated by urbex apply - do not edit: it is rewritten by every apply.\n")
	b.WriteString("# It holds what urbex works out for this application (connection\n")
	b.WriteString("# variables, a provider's settings). Passwords are in " + GeneratedSecretsFile + ".\n")
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := vars[k]
		if quote {
			v = envValue(v)
		}
		b.WriteString(k + "=" + v + "\n")
	}
	return b.String()
}

// renderDefaults is DefaultsFile, from Defaults.
func renderDefaults(vars map[string]string) string {
	var b strings.Builder
	b.WriteString("# Generated by urbex apply - do not edit: it is rewritten by every apply.\n")
	b.WriteString("# Defaults urbex sets for this application (e.g. a runtime: java app's\n")
	b.WriteString("# JVM memory). To change one, set the variable in " + ConfigFile + ": it wins.\n")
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

// ensureGeneratedSecrets creates the encrypted generated file, empty, if
// it doesn't exist: Komodo tracks it and refuses to deploy a Stack with a
// tracked file missing.
func ensureGeneratedSecrets(path string) error {
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(path, []byte(secrets.GeneratedPlaceholder), 0o644)
}
