package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urbforge/urbex-cli/internal/allocation"
	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/envrepo"
	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/rollout"
)

// removedService is a service an earlier apply created in the environment
// and urbex.yaml no longer declares (urbforge/urbex-cli#248).
type removedService struct {
	svc manifest.Service // its name, and whether it is a web frontend
	// volumes are its named volumes on a machine that stays, its LXC
	// group's: the others go with their machine, and
	// refuseReplacingVolumes is about them.
	volumes []removedVolume
}

type removedVolume struct{ host, name, path string }

// removedServices are the services of the environment that urbex.yaml no
// longer declares. The proof that urbex created one, for this project and
// environment, is its folder in the GitOps repo: it goes last, so that an
// apply that stops halfway finds the service again.
func (o *Orchestrator) removedServices(ctx context.Context, env string, repo envrepo.Repo, allocations map[string]allocation.Entry, existing map[int]bool) ([]removedService, error) {
	names, err := repo.Services(env, o.Manifest.Project)
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	for _, svc := range o.Manifest.Deployables() {
		declared[svc.Name] = true
	}
	var removed []removedService
	for _, name := range names {
		if declared[name] {
			continue
		}
		svc := manifest.Service{Name: name}
		if repo.WebFrontend(env, o.Manifest.Project, name) {
			svc.Runtime = manifest.WebRuntime
		}
		removed = append(removed, removedService{svc: svc})
	}
	if len(removed) == 0 || o.Volumes == nil {
		return removed, nil
	}
	for _, g := range o.Manifest.Groups() {
		host := Hostname(o.Manifest.Project, g.Name, env)
		vmid := allocations[host].VMID
		if g.IsVM() || !existing[vmid] {
			continue
		}
		mps, err := o.Volumes.MountPoints(ctx, o.Config.Proxmox.Node, vmid)
		if err != nil {
			return nil, fmt.Errorf("reading the mount points of %s: %w", host, err)
		}
		for _, mp := range mps {
			// A share is a folder of the node, bound: never touched.
			rest, ok := strings.CutPrefix(mp.Path, manifest.VolumesRoot+"/")
			if !ok || strings.HasPrefix(mp.Volume, "/") {
				continue
			}
			app, volume, _ := strings.Cut(rest, "/")
			for i := range removed {
				if removed[i].svc.Name == app && volume != "" {
					removed[i].volumes = append(removed[i].volumes, removedVolume{host: host, name: volume, path: mp.Path})
				}
			}
		}
	}
	return removed, nil
}

// removedNames are the names of the services.
func removedNames(removed []removedService) []string {
	names := make([]string, len(removed))
	for i, r := range removed {
		names[i] = r.svc.Name
	}
	return names
}

// removedVolumeNames are their volumes that stay with their machine, as
// <application>/<volume> (on <machine>).
func removedVolumeNames(removed []removedService) []string {
	var names []string
	for _, r := range removed {
		for _, v := range r.volumes {
			names = append(names, fmt.Sprintf("%s/%s (on %s)", r.svc.Name, v.name, v.host))
		}
	}
	return names
}

// refuseRemovedVolumes refuses to remove an application whose named
// volumes are on a machine that stays, without deleteData.
func refuseRemovedVolumes(env string, removed []removedService, deleteData bool) error {
	volumes := removedVolumeNames(removed)
	if len(volumes) == 0 || deleteData {
		return nil
	}
	return fmt.Errorf("urbex.yaml no longer has an application with named volumes: %s. Put it back, or run 'urbex apply %s --delete-data' to delete it with their data", strings.Join(volumes, ", "), env)
}

// printRemoved names the removed services and what goes with each.
func (o *Orchestrator) printRemoved(env string, removed []removedService, planned, deleteData bool) {
	for _, r := range removed {
		what := []string{
			"its container and Komodo Stack " + Hostname(o.Manifest.Project, r.svc.Name, env),
			"its folder " + envrepo.ServiceDir(env, o.Manifest.Project, r.svc.Name) + " in the GitOps repo, with its configuration and secrets",
		}
		if host := o.PublicHostname(env, r.svc); host != "" {
			what = append(what, "its public address, if it has one ("+host+")")
		}
		if !r.svc.IsWeb() {
			what = append(what, "its internal name "+o.InternalHostname(env, r.svc))
		}
		if len(r.volumes) > 0 && deleteData {
			what = append(what, "the data of its volumes "+strings.Join(removedVolumeNames([]removedService{r}), ", "))
		}
		verb := "deleting"
		if planned {
			verb = "apply deletes"
		}
		fmt.Fprintf(o.Out, "%s is no longer in urbex.yaml: %s %s.\n", r.svc.Name, verb, strings.Join(what, "; "))
		if planned && len(r.volumes) > 0 {
			fmt.Fprintf(o.Out, "  %s has named volumes: apply refuses to delete it without --delete-data, which deletes their data: %s.\n", r.svc.Name, strings.Join(removedVolumeNames([]removedService{r}), ", "))
		}
	}
}

// removedVolumesVar is the extra variable the project playbook empties
// the removed applications' volumes by: their folders, by host. It is not
// in the inventory, which stays in the GitOps repo: it holds for one run.
func removedVolumesVar(removed []removedService) (string, error) {
	paths := map[string][]string{}
	for _, r := range removed {
		for _, v := range r.volumes {
			paths[v.host] = append(paths[v.host], v.path)
		}
	}
	if len(paths) == 0 {
		return "", nil
	}
	data, err := json.Marshal(map[string]any{"urbex_removed_volume_paths": paths})
	return string(data), err
}

// unlinkRemoved removes the services' public addresses and internal DNS
// records, but for a name another service of the platform has: with flat
// names, my-app's "x-api" and my-app-x's "api" have the same.
func (o *Orchestrator) unlinkRemoved(ctx context.Context, env string, repo envrepo.Repo, removed []removedService) error {
	if len(removed) == 0 {
		return nil
	}
	taken, err := o.takenNames(env, repo, removed)
	if err != nil {
		return err
	}
	var services []manifest.Service
	for _, r := range removed {
		host := o.PublicHostname(env, r.svc)
		if host == "" || taken[host] {
			continue
		}
		if !r.svc.IsWeb() {
			services = append(services, r.svc)
			continue
		}
		if o.Cloudflare == nil {
			return fmt.Errorf("urbex.platform.yaml sets cloudflare.accountId but there is no Cloudflare token (URBEX_CLOUDFLARE_TOKEN)")
		}
		if err := o.Cloudflare.DeleteWorker(ctx, rollout.WorkerName(o.Manifest.Project, env), host); err != nil {
			return err
		}
	}
	if len(services) > 0 {
		if err := o.unpublish(ctx, env, services); err != nil {
			return err
		}
	}
	if o.Technitium == nil {
		return nil
	}
	for _, r := range removed {
		name := o.InternalHostname(env, r.svc)
		if r.svc.IsWeb() || taken[name] {
			continue
		}
		// By the record, not the ledger: its machine's entry may be gone.
		ips, err := o.Technitium.GetRecords(ctx, o.Config.InternalZone(), name)
		if err != nil {
			return err
		}
		for _, ip := range ips {
			if err := o.Technitium.DeleteRecord(ctx, o.Config.InternalZone(), name, ip); err != nil {
				return err
			}
		}
	}
	return nil
}

// takenNames are the public and internal names of every service of the
// GitOps repo but the removed ones.
func (o *Orchestrator) takenNames(env string, repo envrepo.Repo, removed []removedService) (map[string]bool, error) {
	deployments, err := repo.Deployments()
	if err != nil {
		return nil, err
	}
	gone := removedNames(removed)
	taken := map[string]bool{}
	for _, d := range deployments {
		other := *o
		other.Manifest = &manifest.Manifest{Project: d.Project}
		for _, name := range d.Services {
			if d.Env == env && d.Project == o.Manifest.Project && slices.Contains(gone, name) {
				continue
			}
			svc := manifest.Service{Name: name}
			if repo.WebFrontend(d.Env, d.Project, name) {
				svc.Runtime = manifest.WebRuntime
			} else {
				taken[other.InternalHostname(d.Env, svc)] = true
			}
			if host := other.PublicHostname(d.Env, svc); host != "" {
				taken[host] = true
			}
		}
	}
	return taken, nil
}

// goneHosts are the environment's machines that are neither declared nor
// in its Terraform state any more, and have a telemetry agent in the
// GitOps repo still.
func (o *Orchestrator) goneHosts(env string, repo envrepo.Repo) ([]string, error) {
	hosts, err := bootstrap.ProjectTelemetryHosts(repo.Path, o.Manifest.Project, env)
	if err != nil {
		return nil, err
	}
	stay, err := stateHostnames(filepath.Join(repo.Path, "terraform", "projects", o.Manifest.Project, env))
	if err != nil {
		return nil, fmt.Errorf("reading terraform state: %w", err)
	}
	for _, svc := range o.Manifest.Services {
		stay[MachineHostname(o.Manifest.Project, svc, env)] = true
	}
	return slices.DeleteFunc(hosts, func(h string) bool { return stay[h] }), nil
}

// finishRemoval deletes what is left of the removed services once their
// Stacks are down: their addresses, what Komodo keeps of the machines
// that went, their Builds if no environment has them any more, and last
// their folders in the GitOps repo, which the caller pushes.
func (o *Orchestrator) finishRemoval(ctx context.Context, env string, repo envrepo.Repo, removed []removedService) error {
	if err := o.unlinkRemoved(ctx, env, repo, removed); err != nil {
		return fmt.Errorf("removing the addresses of %s: %w", strings.Join(removedNames(removed), ", "), err)
	}
	hosts, err := o.goneHosts(env, repo)
	if err != nil {
		return err
	}
	if err := o.Rollout.RemoveHosts(ctx, hosts, repo); err != nil {
		return err
	}
	unbuilt, err := o.unbuilt(env, repo, removed)
	if err != nil {
		return err
	}
	if err := o.Rollout.RemoveBuilds(ctx, o.Manifest.Project, unbuilt); err != nil {
		return err
	}
	for _, r := range removed {
		if err := repo.RemoveService(env, o.Manifest.Project, r.svc.Name); err != nil {
			return err
		}
	}
	return nil
}

// unbuilt are the removed services whose Build goes: no other environment
// has them, and no other project a service whose Build has the same name.
func (o *Orchestrator) unbuilt(env string, repo envrepo.Repo, removed []removedService) ([]string, error) {
	deployments, err := repo.Deployments()
	if err != nil {
		return nil, err
	}
	needed := map[string]bool{}
	for _, d := range deployments {
		if d.Env == env && d.Project == o.Manifest.Project {
			continue
		}
		for _, name := range d.Services {
			needed[rollout.BuildName(d.Project, name)] = true
		}
	}
	return slices.DeleteFunc(removedNames(removed), func(name string) bool {
		return needed[rollout.BuildName(o.Manifest.Project, name)]
	}), nil
}
