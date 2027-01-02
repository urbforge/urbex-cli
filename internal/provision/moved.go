package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/urbforge/urbex-cli/internal/rollout"
)

// movedService is a service whose machine is no longer the one its Stack
// runs on: its lxc changed in urbex.yaml (urbforge/urbex-cli#250).
type movedService struct{ name, from, to string }

// machines are the machines the environment's services run on now.
func (o *Orchestrator) machines(ctx context.Context, env string) (map[string]string, error) {
	names := make([]string, len(o.Manifest.Services))
	for i, svc := range o.Manifest.Services {
		names[i] = svc.Name
	}
	return o.Rollout.Machines(ctx, o.Manifest.Project, env, names)
}

// movedServices are the services that run on one of machines and that
// urbex.yaml puts on another.
func (o *Orchestrator) movedServices(env string, machines map[string]string) []movedService {
	var moved []movedService
	for _, svc := range o.Manifest.Services {
		from, to := machines[svc.Name], MachineHostname(o.Manifest.Project, svc, env)
		if from != "" && from != to {
			moved = append(moved, movedService{svc.Name, from, to})
		}
	}
	return moved
}

// takeDownMoved takes the moved services down on the machines that stay:
// one that goes takes them with it. It returns those it couldn't take
// down, for the playbook to do.
func (o *Orchestrator) takeDownMoved(ctx context.Context, env string, moved []movedService, staying map[string]bool) []movedService {
	var left []movedService
	for _, m := range moved {
		fmt.Fprintf(o.Out, "%s moves from %s to %s: it is down until it starts there.\n", m.name, m.from, m.to)
		if !staying[m.from] {
			continue
		}
		if err := o.Rollout.TakeDownMoved(ctx, o.Manifest.Project, env, m.name); err != nil {
			fmt.Fprintf(o.Out, "Komodo can't take %s down on %s - trying again when the machines are configured: %v\n", m.name, m.from, err)
			left = append(left, m)
		}
	}
	return left
}

// printStillRunning names the services whose old copy may still run.
func (o *Orchestrator) printStillRunning(env string, left []movedService) {
	for _, m := range left {
		fmt.Fprintf(o.Out, "%s may still be running on %s, its old machine. Once that machine answers, run 'urbex apply %s' again: it takes it down there and starts it on %s.\n", m.name, m.from, env, m.to)
	}
}

// elsewhereVar is the extra variable by which the project playbook takes
// down what a move left behind: for each machine, the Stacks of the
// environment's services that run on another one, and of the removed
// ones. It finds the copies that Komodo no longer knows of, whose Stack
// points at the new machine - those of a move made with an older urbex.
func (o *Orchestrator) elsewhereVar(env string, removed []removedService) (string, error) {
	elsewhere := map[string][]string{}
	for _, on := range o.Manifest.Services {
		host := MachineHostname(o.Manifest.Project, on, env)
		if elsewhere[host] != nil {
			continue
		}
		for _, r := range removed {
			elsewhere[host] = append(elsewhere[host], rollout.ResourceName(o.Manifest.Project, r.svc.Name, env))
		}
		for _, svc := range o.Manifest.Services {
			if MachineHostname(o.Manifest.Project, svc, env) != host {
				elsewhere[host] = append(elsewhere[host], rollout.ResourceName(o.Manifest.Project, svc.Name, env))
			}
		}
	}
	if len(elsewhere) == 0 {
		return "", nil
	}
	data, err := json.Marshal(map[string]any{"urbex_stacks_elsewhere": elsewhere})
	return string(data), err
}

// printMoves is what plan says of the services that move.
func (o *Orchestrator) printMoves(ctx context.Context, env string) {
	machines, err := o.machines(ctx, env)
	if err != nil {
		// plan needs nothing else from Komodo.
		fmt.Fprintf(o.Out, "Can't tell whether an application moves to another machine: %s.\n", strings.TrimSuffix(err.Error(), "."))
		return
	}
	for _, m := range o.movedServices(env, machines) {
		fmt.Fprintf(o.Out, "%s moves from %s to %s: apply takes it down on the old machine, then starts it on the new one. It is down in between, for some minutes if the new machine has to be created.\n", m.name, m.from, m.to)
	}
}
