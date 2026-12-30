package rollout

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/envrepo"
)

// RemoveServices takes down and deletes the Stacks of services of project
// that env no longer has (urbforge/urbex-cli#248). On a machine that stays
// - one of staying, or the builder, for a web frontend - the containers
// must be down before their Stack goes, or nothing would show that they
// still run; one that goes, or is gone, takes them with it.
//
// A Stack of the same name that runs another folder of the GitOps repo is
// another project's: my-app's "x-api" and my-app-x's "api" have the same.
func (r *Rollout) RemoveServices(ctx context.Context, project, env string, services []string, staying map[string]bool) error {
	if len(services) == 0 {
		return nil
	}
	// First, or the reconciler would start again what goes down.
	if err := r.dropFromGraph(ctx, project, env, services); err != nil {
		return err
	}
	for _, service := range services {
		name := ResourceName(project, service, env)
		place, ok, err := r.Komodo.StackPlace(ctx, name)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if place.RunDirectory != envrepo.ServiceDir(env, project, service) {
			fmt.Fprintf(r.Out, "Komodo's Stack %s runs %s, not this service: left alone.\n", name, place.RunDirectory)
			continue
		}
		if staying[place.Server] || place.Server == bootstrap.KomodoServerName {
			if err := r.Komodo.TakeDownStack(ctx, name); err != nil {
				return fmt.Errorf("%s is no longer in urbex.yaml, but its containers on %s can't be taken down: %w", service, place.Server, err)
			}
		} else if err := r.Komodo.DestroyStack(ctx, name); err != nil {
			return err
		}
		if err := r.Komodo.DeleteResource(ctx, "Stack", name); err != nil {
			return err
		}
	}
	return nil
}

// dropFromGraph takes services out of the environment's graph of links.
func (r *Rollout) dropFromGraph(ctx context.Context, project, env string, services []string) error {
	variable := bootstrap.GraphVariable(project, env)
	text, ok, err := r.Komodo.Variable(ctx, variable)
	if err != nil || !ok {
		return err
	}
	var graph Graph
	if err := json.Unmarshal([]byte(text), &graph); err != nil {
		return fmt.Errorf("reading %s: %w", variable, err)
	}
	gone := map[string]bool{}
	for _, service := range services {
		gone[ResourceName(project, service, env)] = true
	}
	changed := false
	for name, stack := range graph.Stacks {
		if gone[name] {
			delete(graph.Stacks, name)
			changed = true
			continue
		}
		uses := slices.DeleteFunc(slices.Clone(stack.Uses), func(used string) bool { return gone[used] })
		if len(uses) != len(stack.Uses) {
			stack.Uses = uses
			graph.Stacks[name] = stack
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if len(graph.Stacks) == 0 {
		return r.Komodo.DeleteVariable(ctx, variable)
	}
	data, err := json.Marshal(graph)
	if err != nil {
		return err
	}
	return r.Komodo.EnsureVariable(ctx, variable, string(data), false)
}

// RemoveHosts deletes what Komodo and the GitOps repo keep of machines
// that no longer exist: the Stacks of their telemetry agent and of their
// backup, which went with them, and their Server.
func (r *Rollout) RemoveHosts(ctx context.Context, hosts []string, repo envrepo.Repo) error {
	for _, host := range hosts {
		for _, stack := range []string{bootstrap.TelemetryStackName(host), bootstrap.ProjectBackupStackName(host)} {
			if err := r.Komodo.DeleteResource(ctx, "Stack", stack); err != nil {
				return err
			}
		}
		if err := r.Komodo.DeleteResource(ctx, "Server", host); err != nil {
			return err
		}
		if err := bootstrap.RemoveTelemetryAgent(repo.Path, host); err != nil {
			return err
		}
		if err := bootstrap.RemoveProjectBackup(repo.Path, host); err != nil {
			return err
		}
	}
	return nil
}

// RemoveBuilds deletes the Builds of services no environment has any
// more. The images stay on Forgejo.
func (r *Rollout) RemoveBuilds(ctx context.Context, project string, services []string) error {
	if len(services) == 0 {
		return nil
	}
	builds := make([]string, len(services))
	for i, service := range services {
		builds[i] = BuildName(project, service)
	}
	if err := r.Komodo.WaitIdle(ctx, builds, bootstrap.ReleaseAction, r.timeout()); err != nil {
		return err
	}
	for _, build := range builds {
		if err := r.Komodo.DeleteResource(ctx, "Build", build); err != nil {
			return err
		}
	}
	return nil
}
