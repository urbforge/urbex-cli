package provision

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/urbforge/urbex-cli/internal/allocation"
	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/sizeparse"
	"github.com/urbforge/urbex-cli/internal/tfstate"
)

// RootDiskAPI is the subset of proxmoxapi.Client that reads the size of a
// machine's root disk.
type RootDiskAPI interface {
	RootDiskGB(ctx context.Context, node string, vmid int, vm bool) (int, error)
}

// keptDisk is a machine whose disk is larger than urbex.yaml asks for.
type keptDisk struct {
	Hostname           string
	CurrentGB, WantsGB int
}

// groupDiskGB is the disk urbex.yaml asks for a machine: its applications'
// added up.
func groupDiskGB(g manifest.Group) (int, error) {
	total := 0
	for _, svc := range g.Services {
		gb, err := sizeparse.GB(svc.ResourcesOrDefault().Disk)
		if err != nil {
			return 0, err
		}
		total += gb
	}
	return total, nil
}

// keptDisks are the machines that keep a disk larger than urbex.yaml asks
// for (urbforge/urbex-cli#245): a disk only grows, and Terraform stops on
// a smaller size. That happens when an application leaves an LXC group,
// or resources.disk is lowered. The current size is the machine's own, or
// the Terraform state's without a Proxmox client. A machine that isn't in
// the state, or changes between LXC and VM, is created anew.
func (o *Orchestrator) keptDisks(ctx context.Context, tfDir, env string, allocations map[string]allocation.Entry) ([]keptDisk, error) {
	state, err := os.ReadFile(filepath.Join(tfDir, "terraform.tfstate"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	machines, err := tfstate.Containers(state)
	if err != nil {
		return nil, err
	}
	existing, err := o.existingContainers(ctx)
	if err != nil {
		return nil, err
	}
	var kept []keptDisk
	for _, g := range o.Manifest.Groups() {
		hostname := Hostname(o.Manifest.Project, g.Name, env)
		wants, err := groupDiskGB(g)
		if err != nil {
			return nil, err
		}
		for _, m := range machines {
			if m.VMID != allocations[hostname].VMID || m.VM != g.IsVM() || existing != nil && !existing[m.VMID] {
				continue
			}
			current := m.DiskGB
			if api, ok := o.Volumes.(RootDiskAPI); ok {
				if current, err = api.RootDiskGB(ctx, o.Config.Proxmox.Node, m.VMID, m.VM); err != nil {
					return nil, fmt.Errorf("reading the disk of %s: %w", hostname, err)
				}
			}
			if current > wants {
				kept = append(kept, keptDisk{Hostname: hostname, CurrentGB: current, WantsGB: wants})
			}
		}
	}
	return kept, nil
}

// printKeptDisks says which machines keep a disk larger than urbex.yaml
// asks for.
func (o *Orchestrator) printKeptDisks() {
	for _, d := range o.kept {
		fmt.Fprintf(o.Out, "%s keeps its disk of %d GB: urbex.yaml asks for %d GB, and a disk only grows.\n", d.Hostname, d.CurrentGB, d.WantsGB)
	}
}
