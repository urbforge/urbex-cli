package envrepo

import (
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/secrets"
)

// AppliedFile records the variables urbex last took from urbex.yaml for a
// service (urbforge/urbex-cli#230). Comparing it with config.env tells
// urbex's values, which follow urbex.yaml, from those edited by hand,
// which are kept. Neither compose nor Komodo reads it: writing it
// redeploys nothing.
const AppliedFile = "urbex.applied.env"

// EnvChange is what an apply does to the variables of a service in an
// environment, by name.
type EnvChange struct {
	Service string
	// New: the service has no config.env yet; Added are all its variables.
	New bool
	// Added, Changed and Removed follow urbex.yaml. The service restarts
	// if there are any.
	Added, Changed, Removed []string
	// Unsure are the Added ones that may have been deleted by hand: there
	// is no record, and no history, to tell.
	Unsure []string
	// Kept have a value edited by hand that differs from urbex.yaml's;
	// Deleted were deleted by hand; OnlyHere are in config.env and not,
	// or no longer, in urbex.yaml (named only when urbex starts keeping
	// them, not at every apply).
	Kept, Deleted, OnlyHere []string
	// Secret are in urbex.yaml and also secrets of the service, which win.
	Secret []string
	// Literal are the Changed ones whose value is the same in urbex.yaml:
	// an older urbex wrote it so that Compose expanded or cut it, and now
	// it arrives as it is (urbforge/urbex-cli#244).
	Literal []string
	// Expanded are written by hand in config.env so that Compose expands
	// or cuts them.
	Expanded []string
	// LiteralSecrets are the secrets that Compose expanded or cut until
	// now and that this apply passes as they are; SecretsUnread says that
	// they could not be read, to tell. Filled by the caller, who can
	// decrypt them.
	LiteralSecrets []string
	SecretsUnread  error

	// Timezone and OldTimezone are the TZ the service gets from the
	// platform's time zone and the one it has; "" is none, UTC. They are
	// the same if the service sets its own TZ, which wins.
	Timezone, OldTimezone string

	config  string            // the config.env to write
	applied map[string]string // the record to write
}

// Restarts reports whether the change restarts a running service.
func (c EnvChange) Restarts() bool {
	return !c.New && (c.ChangesTimezone() || len(c.Added)+len(c.Changed)+len(c.Removed)+len(c.LiteralSecrets) > 0)
}

// ChangesTimezone reports whether an existing service changes time zone.
func (c EnvChange) ChangesTimezone() bool {
	return !c.New && c.Timezone != c.OldTimezone
}

// EnvChange works out what WriteService does to the variables of svc in
// env; it writes nothing.
func (r Repo) EnvChange(env, project string, svc manifest.Service) (EnvChange, error) {
	c := EnvChange{Service: svc.Name, applied: map[string]string{}}
	for k, v := range svc.EnvFor(env) {
		c.applied[k] = recordValue(v)
	}
	want := map[string]string{} // what belongs in config.env
	for k, v := range configVars(svc.EnvFor(env)) {
		want[k] = envValue(v)
	}

	secretKeys, err := secrets.Keys(r.file(env, project, svc.Name, SecretsFile))
	if err != nil {
		return c, err
	}
	for _, k := range secretKeys {
		if _, ok := c.applied[k]; ok {
			c.Secret = append(c.Secret, k)
		}
	}

	data, err := os.ReadFile(r.file(env, project, svc.Name, ConfigFile))
	if os.IsNotExist(err) {
		c.New = true
		c.Added = slices.Sorted(maps.Keys(c.applied))
		c.config = renderConfig(want)
		return c, nil
	}
	if err != nil {
		return c, err
	}
	have, repeated := parseEnv(string(data))

	// base is what urbex took from urbex.yaml the last time. Before the
	// first record it is the config.env urbex created, from the history;
	// that one has no variables with references.
	base, recorded, err := r.applied(env, project, svc.Name)
	if err != nil {
		return c, err
	}
	known := recorded
	if !recorded {
		base, known = r.seededConfig(env, project, svc.Name)
	}
	generated, err := r.generatedKeys(env, project, svc.Name)
	if err != nil {
		return c, err
	}

	set, unset := map[string]string{}, map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(c.applied)) {
		v, inConfig := want[k]
		current, exists := have[k]
		last, wasApplied := base[k]
		urbexs := known && wasApplied && exists && current == last && !repeated[k]
		if !inConfig {
			// A reference: its value is in the generated files, which win
			// over config.env.
			switch {
			case urbexs:
				unset[k] = true
				c.Changed = append(c.Changed, k)
			case recorded && !wasApplied, !recorded && !generated[k]:
				c.Added = append(c.Added, k)
			case recorded && last != c.applied[k]:
				c.Changed = append(c.Changed, k)
			}
			continue
		}
		wasReference := wasApplied && len(manifest.References(last)) > 0
		switch {
		case exists && current == v:
		case exists && current == svc.EnvFor(env)[k] && !repeated[k]:
			set[k] = v
			c.Changed = append(c.Changed, k)
			c.Literal = append(c.Literal, k)
		case urbexs:
			set[k] = v
			c.Changed = append(c.Changed, k)
		case exists:
			c.Kept = append(c.Kept, k)
		case wasReference || !recorded && generated[k]:
			set[k] = v
			c.Changed = append(c.Changed, k)
		case known && wasApplied:
			c.Deleted = append(c.Deleted, k)
		default:
			set[k] = v
			c.Added = append(c.Added, k)
			if !known {
				c.Unsure = append(c.Unsure, k)
			}
		}
	}
	// The variables urbex.yaml no longer has.
	for _, k := range slices.Sorted(maps.Keys(base)) {
		if _, ok := c.applied[k]; ok {
			continue
		}
		current, exists := have[k]
		switch {
		case exists && current == base[k] && !repeated[k]:
			unset[k] = true
			c.Removed = append(c.Removed, k)
		case exists:
			c.OnlyHere = append(c.OnlyHere, k)
		case len(manifest.References(base[k])) > 0:
			c.Removed = append(c.Removed, k)
		}
	}
	if !known {
		for _, k := range slices.Sorted(maps.Keys(have)) {
			if _, ok := c.applied[k]; !ok {
				c.OnlyHere = append(c.OnlyHere, k)
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(have)) {
		if _, written := set[k]; !written && !unset[k] && expandedByHand(have[k]) {
			c.Expanded = append(c.Expanded, k)
		}
	}
	c.config = editEnv(string(data), set, unset)

	own, _ := parseEnv(c.config)
	if _, ok := own[TimezoneVar]; !ok && !slices.Contains(secretKeys, TimezoneVar) && !generated[TimezoneVar] {
		if c.OldTimezone, err = r.writtenTimezone(env, project, svc.Name); err != nil {
			return c, err
		}
		c.Timezone = Defaults(svc, r.Timezone)[TimezoneVar]
	}
	return c, nil
}

// writeEnv writes config.env, if it changes, and the record.
func (r Repo) writeEnv(env, project string, svc manifest.Service) error {
	c, err := r.EnvChange(env, project, svc)
	if err != nil {
		return err
	}
	if c.New || len(c.Added)+len(c.Changed)+len(c.Removed) > 0 {
		if err := os.WriteFile(r.file(env, project, svc.Name, ConfigFile), []byte(c.config), 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(r.file(env, project, svc.Name, AppliedFile), []byte(renderApplied(c.applied)), 0o644)
}

// AppliedReferences are the variables of svc in env that reference
// another application (${db.url}) as the last apply left them, not as
// urbex.yaml has them now. Their values are generated at every deploy, so
// KeepVariables alone doesn't keep them. Without a record they are the
// ones of urbex.yaml that have a value already.
func (r Repo) AppliedReferences(env, project string, svc manifest.Service) (map[string]string, error) {
	base, recorded, err := r.applied(env, project, svc.Name)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if recorded {
		for k, v := range base {
			if len(manifest.References(v)) > 0 {
				out[k] = plainValue(v)
			}
		}
		return out, nil
	}
	generated, err := r.generatedKeys(env, project, svc.Name)
	if err != nil {
		return nil, err
	}
	for k, v := range svc.EnvFor(env) {
		if generated[k] && len(manifest.References(v)) > 0 {
			out[k] = v
		}
	}
	return out, nil
}

// TimezoneVar is the variable a service reads its time zone from.
const TimezoneVar = "TZ"

// databaseImages are the names of the well-known databases' images.
var databaseImages = []string{"postgres", "postgresql", "postgis", "pgvector", "timescaledb", "timescaledb-ha",
	"mariadb", "mysql", "mysql-server", "percona", "percona-server", "mongo", "mongodb", "influxdb", "clickhouse", "clickhouse-server",
	"cockroach", "cassandra", "couchdb"}

func isDatabase(svc manifest.Service) bool {
	return svc.Provides == manifest.InterfacePostgres || svc.FromImage() && slices.Contains(databaseImages, path.Base(svc.Image))
}

// writtenTimezone is the TZ in the service's DefaultsFile, "" for none.
func (r Repo) writtenTimezone(env, project, service string) (string, error) {
	data, err := os.ReadFile(r.file(env, project, service, DefaultsFile))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	vars, _ := parseEnv(string(data))
	return vars[TimezoneVar], nil
}

// defaults are Defaults with the platform's time zone or, with
// KeepVariables, the one the service has.
func (r Repo) defaults(env, project string, svc manifest.Service) (map[string]string, error) {
	timezone := r.Timezone
	if _, err := os.Stat(r.file(env, project, svc.Name, ComposeFile)); r.KeepVariables && err == nil {
		if timezone, err = r.writtenTimezone(env, project, svc.Name); err != nil {
			return nil, err
		}
	}
	return Defaults(svc, timezone), nil
}

// applied reads the record; false if there is none yet.
func (r Repo) applied(env, project, service string) (map[string]string, bool, error) {
	data, err := os.ReadFile(r.file(env, project, service, AppliedFile))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	vars, _ := parseEnv(string(data))
	return vars, true, nil
}

// seededConfig is config.env as urbex apply created it, from the GitOps
// repo's history: what an environment applied by an urbex without the
// record has instead. false if the history can't tell: not a git
// repository, a shallow clone, or a file that came with another commit
// than the environment's apply (e.g. a repo copied without its history),
// which may hold values edited by hand.
func (r Repo) seededConfig(env, project, service string) (map[string]string, bool) {
	git := func(args ...string) (string, bool) {
		out, err := exec.Command("git", append([]string{"-C", r.Path}, args...)...).Output()
		return string(out), err == nil
	}
	if shallow, ok := git("rev-parse", "--is-shallow-repository"); !ok || strings.TrimSpace(shallow) != "false" {
		return nil, false
	}
	file := path.Join(ServiceDir(env, project, service), ConfigFile)
	// The last time it was created: an environment can be destroyed and
	// applied again.
	created, ok := git("log", "-1", "--no-renames", "--diff-filter=A", "--format=%H %s", "--", file)
	if !ok {
		return nil, false
	}
	commit, subject, _ := strings.Cut(strings.TrimSpace(created), " ")
	if subject != "urbex apply "+project+" "+env {
		return nil, false
	}
	data, ok := git("show", commit+":./"+file)
	if !ok || !strings.HasPrefix(data, configHeader) {
		return nil, false
	}
	vars, _ := parseEnv(data)
	return vars, true
}

// generatedKeys are the variables in the service's generated files.
func (r Repo) generatedKeys(env, project, service string) (map[string]bool, error) {
	keys := map[string]bool{}
	data, err := os.ReadFile(r.file(env, project, service, GeneratedFile))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	vars, _ := parseEnv(string(data))
	for k := range vars {
		keys[k] = true
	}
	names, err := secrets.Keys(filepath.Join(r.Path, filepath.FromSlash(ServiceDir(env, project, service)), GeneratedSecretsFile))
	if err != nil {
		return nil, err
	}
	for _, k := range names {
		keys[k] = true
	}
	return keys, nil
}

// envLine splits a KEY=value line; false for comments and the rest.
func envLine(line string) (key, value string, ok bool) {
	line = strings.TrimSuffix(line, "\r")
	key, value, ok = strings.Cut(line, "=")
	key = strings.TrimSpace(key)
	return key, value, ok && key != "" && !strings.HasPrefix(key, "#")
}

// parseEnv reads KEY=value lines, values as written; the last one of a
// key wins, as in compose. repeated are the keys with more than one.
func parseEnv(data string) (vars map[string]string, repeated map[string]bool) {
	vars, repeated = map[string]string{}, map[string]bool{}
	for _, line := range strings.Split(data, "\n") {
		if k, v, ok := envLine(line); ok {
			if _, again := vars[k]; again {
				repeated[k] = true
			}
			vars[k] = v
		}
	}
	return vars, repeated
}

// editEnv sets and removes variables of an env file and leaves every
// other line, comments included, as it is.
func editEnv(data string, set map[string]string, unset map[string]bool) string {
	var lines []string
	done := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(data, "\n"), "\n") {
		k, _, ok := envLine(line)
		if ok && unset[k] {
			continue
		}
		if v, change := set[k]; ok && change {
			line = k + "=" + v
			done[k] = true
		}
		lines = append(lines, line)
	}
	for _, k := range slices.Sorted(maps.Keys(set)) {
		if !done[k] {
			lines = append(lines, k+"="+set[k])
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// recordValue is a variable's value in the record: as config.env has it,
// or, for one with a reference, as it is in urbex.yaml, on one line.
func recordValue(v string) string {
	if len(manifest.References(v)) == 0 {
		return envValue(v)
	}
	if !strings.ContainsAny(v, "\r\n") {
		return v
	}
	return `"` + envEscaper.Replace(v) + `"`
}

// plainValue undoes recordValue, for a value with a reference.
func plainValue(v string) string {
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return v
	}
	plain := strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\$`, `$`, `\r`, "\r", `\n`, "\n").Replace(v[1 : len(v)-1])
	if recordValue(plain) != v {
		return v // written like this in urbex.yaml
	}
	return plain
}

func renderApplied(vars map[string]string) string {
	var b strings.Builder
	b.WriteString("# Generated by urbex apply - do not edit: the variables it last took from\n")
	b.WriteString("# urbex.yaml, to tell its own values in " + ConfigFile + " from those edited by\n")
	b.WriteString("# hand. No container reads it.\n")
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		b.WriteString(k + "=" + vars[k] + "\n")
	}
	return b.String()
}
