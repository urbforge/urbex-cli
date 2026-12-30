package provision

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/urbforge/urbex-cli/internal/envrepo"
	"github.com/urbforge/urbex-cli/internal/platform"
	"github.com/urbforge/urbex-cli/internal/secrets"
)

// envChanges is what writing the environment's folder does to the
// variables of each service (urbforge/urbex-cli#230): plan and apply
// both read it, so that plan says what apply does.
func (o *Orchestrator) envChanges(ctx context.Context, env string, repo envrepo.Repo) ([]envrepo.EnvChange, error) {
	repo.Timezone = o.Config.Timezone
	var changes []envrepo.EnvChange
	for _, svc := range o.Manifest.Deployables() {
		c, err := repo.EnvChange(env, o.Manifest.Project, svc)
		if err != nil {
			return nil, fmt.Errorf("comparing the variables of %s with urbex.yaml: %w", svc.Name, err)
		}
		if err := o.literalSecrets(ctx, env, repo, &c); err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, nil
}

// literalSecrets fills in the secrets of c's service that this apply
// changes (urbforge/urbex-cli#244): until its compose file has them read
// as they are, Compose expands or cuts some. A name with a space, which
// only an edit with sops can give, stops: the deploy would fail.
func (o *Orchestrator) literalSecrets(ctx context.Context, env string, repo envrepo.Repo, c *envrepo.EnvChange) error {
	literal, err := repo.LiteralSecrets(env, o.Manifest.Project, c.Service)
	if err != nil || repo.KeepVariables {
		return err
	}
	for _, file := range []string{
		repo.SecretsPath(env, o.Manifest.Project, c.Service),
		repo.GeneratedSecretsPath(env, o.Manifest.Project, c.Service),
	} {
		keys, err := secrets.Keys(file)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if strings.ContainsAny(strings.TrimSpace(k), " \t") || strings.TrimRight(k, " \t") != k {
				return fmt.Errorf("%s has a secret named %q: write its line as KEY=value, with no spaces around the name and no export (sops %s)", file, k, file)
			}
		}
		if literal || len(keys) == 0 {
			continue
		}
		store, err := o.secretStore()
		if err != nil {
			c.SecretsUnread = err
			return nil
		}
		values, err := store.Read(ctx, file)
		if err != nil {
			c.SecretsUnread = err
			return nil
		}
		for _, k := range slices.Sorted(maps.Keys(values)) {
			if envrepo.ComposeChanges(values[k]) {
				c.LiteralSecrets = append(c.LiteralSecrets, k)
			}
		}
	}
	return nil
}

// describe is what changes in the variables that follow urbex.yaml.
func describe(c envrepo.EnvChange) string {
	var parts []string
	for _, p := range []struct {
		what  string
		names []string
	}{{"added", c.Added}, {"changed", c.Changed}, {"removed", c.Removed}, {"secrets that arrive as they are", c.LiteralSecrets}} {
		if len(p.names) > 0 {
			parts = append(parts, p.what+" "+strings.Join(p.names, ", "))
		}
	}
	if c.ChangesTimezone() {
		parts = append(parts, fmt.Sprintf("time zone %s, was %s", orUTC(c.Timezone), orUTC(c.OldTimezone)))
	}
	return strings.Join(parts, "; ")
}

func orUTC(timezone string) string {
	if timezone == "" {
		return "UTC"
	}
	return timezone
}

// printEnvPending names the changes of env in urbex.yaml that a deploy
// leaves out: only apply brings them.
func (o *Orchestrator) printEnvPending(env string, changes []envrepo.EnvChange) {
	printed := false
	for _, c := range changes {
		if !c.Restarts() {
			continue
		}
		if !printed {
			fmt.Fprintf(o.Out, "%s (%s) has changes of its variables not applied yet; deploy leaves them as they are:\n", o.Manifest.Project, env)
			printed = true
		}
		fmt.Fprintf(o.Out, "  %s: %s\n", c.Service, describe(c))
	}
	if printed {
		fmt.Fprintf(o.Out, "To bring them: 'urbex plan %s', then 'urbex apply %s'.\n", env, env)
	}
}

// printEnvChanges prints the changes, names only: values may be private
// even when they are not secrets.
func (o *Orchestrator) printEnvChanges(env string, changes []envrepo.EnvChange, planned bool) {
	title := fmt.Sprintf("Variables of %s (%s):", o.Manifest.Project, env)
	printed := false
	line := func(format string, args ...any) {
		if !printed {
			fmt.Fprintln(o.Out, title)
			printed = true
		}
		fmt.Fprintf(o.Out, "  "+format+"\n", args...)
	}
	for _, c := range changes {
		what := describe(c)
		if c.New {
			if planned && len(c.Added) > 0 {
				line("%s: new, with %s", c.Service, strings.Join(c.Added, ", "))
			}
			continue
		}
		file := path.Join(envrepo.ServiceDir(env, o.Manifest.Project, c.Service), envrepo.ConfigFile)
		if c.Restarts() {
			restarts := "it restarts"
			if planned {
				restarts = "apply restarts it"
			}
			line("%s: %s - %s", c.Service, what, restarts)
		}
		if names := slices.Concat(c.Literal, c.LiteralSecrets); len(names) > 0 {
			line("%s: %s: until now Compose changed the value (it expands $, cuts at \" #\", removes quotes); from this apply the service gets it exactly as it is set. If it was written with quotes, $$ or \\$ to work around that, set it again without", c.Service, strings.Join(names, ", "))
		}
		if c.SecretsUnread != nil {
			line("%s: its secrets can't be read here (%v): one with $, \" #\" or quotes, which Compose changed until now, arrives as it is from this apply", c.Service, c.SecretsUnread)
		}
		if len(c.Expanded) > 0 {
			line("%s: %s: written in %s so that Compose expands or cuts the value ($ or \" #\"). If the service must get it as it is, put it in single quotes there", c.Service, strings.Join(c.Expanded, ", "), file)
		}
		if len(c.Unsure) > 0 {
			line("%s: %s: new in urbex.yaml, or deleted by hand from %s - urbex can't tell, and adds it. To do without it, remove it from urbex.yaml", c.Service, strings.Join(c.Unsure, ", "), file)
		}
		if len(c.Kept) > 0 {
			line("%s: %s: kept as edited by hand in %s, not as in urbex.yaml. To go back, set urbex.yaml's value there", c.Service, strings.Join(c.Kept, ", "), file)
		}
		if len(c.Deleted) > 0 {
			line("%s: %s: in urbex.yaml, but deleted by hand from %s: left out. To go back, add it there with urbex.yaml's value", c.Service, strings.Join(c.Deleted, ", "), file)
		}
		if len(c.OnlyHere) > 0 {
			line("%s: %s: only in %s, not in urbex.yaml: kept. If it isn't needed, delete it there", c.Service, strings.Join(c.OnlyHere, ", "), file)
		}
		if len(c.Secret) > 0 {
			line("%s: %s: also a secret of the service, which wins over urbex.yaml", c.Service, strings.Join(c.Secret, ", "))
		}
	}
	for _, c := range changes {
		if c.ChangesTimezone() && !(platform.IsUTC(c.Timezone) && platform.IsUTC(c.OldTimezone)) {
			line("The time zone is urbex.platform.yaml's: code that stores local times without a zone will mix old and new values. TZ in a service's env keeps another one")
			break
		}
	}
}
