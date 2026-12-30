package rollout

import (
	"context"

	"github.com/urbforge/urbex-cli/internal/envrepo"
)

// Machines returns the machine each of the services runs on, as its Stack
// has it from the last apply. One that has no Stack yet, or whose Stack's
// name another project's service has, is left out.
func (r *Rollout) Machines(ctx context.Context, project, env string, services []string) (map[string]string, error) {
	machines := map[string]string{}
	for _, service := range services {
		place, ok, err := r.Komodo.StackPlace(ctx, ResourceName(project, service, env))
		if err != nil {
			return nil, err
		}
		if ok && place.Server != "" && place.RunDirectory == envrepo.ServiceDir(env, project, service) {
			machines[service] = place.Server
		}
	}
	return machines, nil
}

// TakeDownMoved takes down the containers of a service that moves to
// another machine, while its Stack still points at the old one. SetupEnv
// then points the Stack at the new machine, and puts the service back in
// the graph.
func (r *Rollout) TakeDownMoved(ctx context.Context, project, env, service string) error {
	// First, or the reconciler would start again what goes down.
	if err := r.dropFromGraph(ctx, project, env, []string{service}); err != nil {
		return err
	}
	return r.Komodo.TakeDownStack(ctx, ResourceName(project, service, env))
}
