package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/urbforge/urbex-cli/internal/allocation"
	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/proxmoxapi"
	"github.com/urbforge/urbex-cli/internal/runner"
	"github.com/urbforge/urbex-cli/internal/sizeparse"
)

// VolumeAPI is the subset of proxmoxapi.Client that gives the
// applications' LXCs their volumes (ADR-0028). Urbex adds and grows them
// through the API rather than Terraform: the provider replaces an LXC on
// any change to its mount points, and Proxmox deletes the volumes with
// it.
type VolumeAPI interface {
	MountPoints(ctx context.Context, node string, vmid int) ([]proxmoxapi.MountPoint, error)
	AddVolume(ctx context.Context, node string, vmid int, key, storage string, sizeGB int, path string) error
	ResizeVolume(ctx context.Context, node string, vmid int, key string, sizeGB int) error
	Pending(ctx context.Context, node string, vmid int) ([]string, error)
	RebootContainer(ctx context.Context, node string, vmid int) error
}

// DeviceAPI is the subset of proxmoxapi.Client that reads the device
// files of the node passed to an LXC: the operator adds them, with
// root@pam, and urbex waits for them, as for a share.
type DeviceAPI interface {
	Devices(ctx context.Context, node string, vmid int) ([]proxmoxapi.Device, error)
}

// maxDevices is how many device files an LXC can have: dev0 to dev255.
const maxDevices = 256

// maxMountPoints is how many mount points an LXC can have: mp0 to mp255.
const maxMountPoints = 256

// VMVolumeAPI is the subset of proxmoxapi.Client that gives the
// applications' VMs their named volumes, as disks (ADR-0033). Like an
// LXC's mount points, urbex adds and grows them through the API, and
// Terraform leaves them alone.
type VMVolumeAPI interface {
	VM(ctx context.Context, node string, vmid int) (*proxmoxapi.ContainerInfo, error)
	VMDisks(ctx context.Context, node string, vmid int) ([]proxmoxapi.VMDisk, error)
	AddVMDisk(ctx context.Context, node string, vmid int, key, storage string, sizeGB int, serial string) error
	ResizeVMDisk(ctx context.Context, node string, vmid int, disk string, sizeGB int) error
}

// maxSCSIDisks is how many SCSI disks a VM can have: scsi0 (its root) to
// scsi30.
const maxSCSIDisks = 31

// vmVolumes is o.Volumes as a VMVolumeAPI, if it is one.
func (o *Orchestrator) vmVolumes() (VMVolumeAPI, bool) {
	v, ok := o.Volumes.(VMVolumeAPI)
	return v, ok
}

// vmVolumeNames returns the named volumes a VM's disks hold, by their
// serials: those of svc's declared volumes by name, any other by its
// serial without the application's prefix. nil when vmid isn't a VM -
// an application just switched from an LXC still has one.
func (o *Orchestrator) vmVolumeNames(ctx context.Context, svc manifest.Service, vmid int) ([]string, error) {
	vv, ok := o.vmVolumes()
	if !ok {
		return nil, nil
	}
	node := o.Config.Proxmox.Node
	if info, err := vv.VM(ctx, node, vmid); err != nil || info == nil {
		return nil, err
	}
	disks, err := vv.VMDisks(ctx, node, vmid)
	if err != nil {
		return nil, err
	}
	declared := map[string]string{}
	for _, v := range svc.NamedVolumes() {
		declared[svc.DiskSerial(v)] = v.Name
	}
	var names []string
	for _, d := range disks {
		if d.Key == "scsi0" || d.Serial == "" {
			continue
		}
		name, ok := declared[d.Serial]
		if !ok {
			name = strings.TrimPrefix(d.Serial, svc.Name+"-")
		}
		names = append(names, name)
	}
	return names, nil
}

// checkVolumes refuses a share the platform doesn't declare.
func (o *Orchestrator) checkVolumes() error {
	var errs []string
	for _, svc := range o.Manifest.Services {
		for _, v := range svc.Shares() {
			if _, ok := o.Config.Storage.Shares[v.Share]; !ok {
				errs = append(errs, fmt.Sprintf("services %s: share %s is not in storage.shares of urbex.platform.yaml", svc.Name, v.Share))
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// namedVolumes returns, by hostname, the names of the named volumes of
// the services' LXCs in env: those urbex.yaml declares, and those an
// existing LXC still has, which urbex.yaml may no longer declare.
//
// On a machine of an LXC group (ADR-0037), several applications' volumes
// are named <application>/<volume>.
func (o *Orchestrator) namedVolumes(ctx context.Context, env string, services []manifest.Service, allocations map[string]allocation.Entry, existing map[int]bool) (map[string][]string, error) {
	out := map[string][]string{}
	for _, svc := range services {
		names := map[string]bool{}
		for _, n := range out[MachineHostname(o.Manifest.Project, svc, env)] {
			names[n] = true
		}
		label := func(name string) string { return name }
		if svc.LXC != "" {
			label = func(name string) string { return svc.Name + "/" + name }
		}
		for _, v := range svc.NamedVolumes() {
			names[label(v.Name)] = true
		}
		hostname := MachineHostname(o.Manifest.Project, svc, env)
		vmid := allocations[hostname].VMID
		if svc.IsVM() && o.Volumes != nil && existing[vmid] {
			// A VM's volumes are disks; an application that has just
			// switched still has an LXC, which the plan reads.
			vmNames, err := o.vmVolumeNames(ctx, svc, vmid)
			if err != nil {
				return nil, fmt.Errorf("reading the disks of %s: %w", hostname, err)
			}
			for _, n := range vmNames {
				names[label(n)] = true
			}
		} else if o.Volumes != nil && existing[vmid] {
			mps, err := o.Volumes.MountPoints(ctx, o.Config.Proxmox.Node, vmid)
			if err != nil {
				return nil, fmt.Errorf("reading the mount points of %s: %w", hostname, err)
			}
			for _, mp := range mps {
				if name, ok := strings.CutPrefix(mp.Path, manifest.VolumesRoot+"/"+svc.Name+"/"); ok {
					names[label(name)] = true
				}
			}
		}
		if len(names) > 0 {
			out[hostname] = slices.Sorted(maps.Keys(names))
		}
	}
	return out, nil
}

// refuseReplacingVolumes runs terraform plan and refuses a plan that
// would delete an LXC with named volumes, replacing it or not (an
// application removed from urbex.yaml leaves the plan as a plain
// delete): Proxmox deletes the volumes with their LXC. The LXC's volumes
// are read from the plan's before, by its VMID, so it covers
// applications urbex.yaml no longer declares. A plain delete goes ahead
// with deleteData (urbex apply --delete-data), naming what it deletes;
// a replacement never does. The plan is kept out of the GitOps repo - it
// holds the variables, the API token among them - and removed
// afterwards.
func (o *Orchestrator) refuseReplacingVolumes(ctx context.Context, tfDir string, tfEnv []string, env string, volumes map[string][]string, deleteData bool) error {
	if o.Volumes == nil {
		return nil
	}
	tmp, err := os.MkdirTemp("", "urbex-plan-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	plan := filepath.Join(tmp, "volumes.tfplan")
	if err := o.Runner.Run(ctx, runner.Command{Dir: tfDir, Name: "terraform", Args: []string{"plan", "-input=false", "-out=" + plan}, Env: tfEnv}); err != nil {
		return fmt.Errorf("terraform plan: %w", err)
	}
	var shown bytes.Buffer
	if err := o.Runner.Run(ctx, runner.Command{Dir: tfDir, Name: "terraform", Args: []string{"show", "-json", plan}, Env: tfEnv, Stdout: &shown}); err != nil {
		return fmt.Errorf("terraform show: %w", err)
	}
	deleted, err := deletedContainers(shown.Bytes())
	if err != nil {
		return err
	}
	var replaced, removed []string
	for _, d := range deleted {
		names := volumes[d.hostname]
		if len(names) == 0 && d.vmid > 0 && d.module == "module.vm[" {
			svc := manifest.Service{Name: strings.TrimSuffix(strings.TrimPrefix(d.hostname, o.Manifest.Project+"-"), "-"+env)}
			if names, err = o.vmVolumeNames(ctx, svc, d.vmid); err != nil {
				return fmt.Errorf("reading the disks of %s: %w", d.hostname, err)
			}
		}
		if len(names) == 0 && d.vmid > 0 && d.module == "module.service[" {
			mps, err := o.Volumes.MountPoints(ctx, o.Config.Proxmox.Node, d.vmid)
			if err != nil {
				return fmt.Errorf("reading the mount points of %s: %w", d.hostname, err)
			}
			for _, mp := range mps {
				if name, ok := strings.CutPrefix(mp.Path, manifest.VolumesRoot+"/"); ok {
					names = append(names, name)
				}
			}
		}
		if len(names) == 0 {
			continue
		}
		if d.replaced {
			replaced = append(replaced, fmt.Sprintf("%s (volumes %s; changed: %s)", d.hostname, strings.Join(names, ", "), d.because))
		} else {
			removed = append(removed, fmt.Sprintf("%s (volumes %s)", d.hostname, strings.Join(names, ", ")))
		}
	}
	if len(replaced) > 0 {
		return fmt.Errorf("the change would replace %s, and Proxmox deletes an LXC's volumes with it: revert the change, or move the data out first (see known limitations)", strings.Join(replaced, "; "))
	}
	if len(removed) > 0 {
		if !deleteData {
			return fmt.Errorf("the change would delete %s, and Proxmox deletes an LXC's volumes with it: put the application back in urbex.yaml, or run 'urbex apply %s --delete-data' to delete it with its volumes", strings.Join(removed, "; "), env)
		}
		fmt.Fprintf(o.Out, "Deleting %s with their machines.\n", strings.Join(removed, "; "))
	}
	return nil
}

// deletion is an LXC a plan deletes: replaced when it creates it again.
type deletion struct {
	hostname string
	module   string // module.service[ or module.vm[
	vmid     int    // from the plan's before; 0 if it has none
	replaced bool
	because  string // the attributes that replace it
}

// deletedContainers reads, in terraform show -json of a plan, the LXCs
// and VMs the plan would delete, by hostname, replaced or not, with the
// attributes that make it replace them. The hostname is the key of the
// module instance (module.service["<hostname>"] for an LXC,
// module.vm["<hostname>"] for a VM): the machine itself has no key. A
// machine the plan creates again under the other module - an
// application switched between machine: lxc and vm - is replaced too.
func deletedContainers(plan []byte) ([]deletion, error) {
	if len(bytes.TrimSpace(plan)) == 0 {
		return nil, nil
	}
	var p struct {
		ResourceChanges []struct {
			Type          string `json:"type"`
			ModuleAddress string `json:"module_address"`
			Change        struct {
				Actions      []string `json:"actions"`
				ReplacePaths [][]any  `json:"replace_paths"`
				Before       struct {
					VMID int `json:"vm_id"`
				} `json:"before"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(plan, &p); err != nil {
		return nil, fmt.Errorf("reading terraform plan: %w", err)
	}
	machines := map[string]string{
		"proxmox_virtual_environment_container": "module.service[",
		"proxmox_virtual_environment_vm":        "module.vm[",
	}
	var out []deletion
	created := map[string]string{} // hostname => the module that creates it
	for _, rc := range p.ResourceChanges {
		prefix, ok := machines[rc.Type]
		if !ok {
			continue
		}
		key, ok := strings.CutPrefix(rc.ModuleAddress, prefix)
		if !ok {
			continue
		}
		host, err := strconv.Unquote(strings.TrimSuffix(key, "]"))
		if err != nil {
			continue
		}
		if slices.Contains(rc.Change.Actions, "create") {
			created[host] = prefix
		}
		if !slices.Contains(rc.Change.Actions, "delete") {
			continue
		}
		var paths []string
		for _, path := range rc.Change.ReplacePaths {
			var parts []string
			for _, step := range path {
				if s, ok := step.(string); ok {
					parts = append(parts, s)
				}
			}
			paths = append(paths, strings.Join(parts, "."))
		}
		because := strings.Join(paths, ", ")
		if because == "" {
			because = "see terraform plan"
		}
		out = append(out, deletion{hostname: host, module: prefix, vmid: rc.Change.Before.VMID, replaced: slices.Contains(rc.Change.Actions, "create"), because: because})
	}
	for i, d := range out {
		if module, ok := created[d.hostname]; ok && module != d.module {
			out[i].replaced, out[i].because = true, "machine"
		}
	}
	return out, nil
}

// notReady is an application apply leaves out because its LXC doesn't
// have everything it keeps yet: a share the operator hasn't bound, with
// the command that does it, or named volumes that stay unmounted.
type notReady struct {
	service string
	command string // the operator's pct set, for a share or a device
	device  bool   // the command binds a device
	volumes string // the named volumes still unmounted
	waitsOn string // the not-ready application it uses or joins
}

// withDependents adds to missing the applications that use one apply
// leaves out - directly, or through another left out for that reason -
// such as one that joins its network (network: implies uses:): started
// now, they would wait for it in vain and fail the apply.
func withDependents(services []manifest.Service, missing []notReady) []notReady {
	skipped := map[string]bool{}
	for _, m := range missing {
		skipped[m.service] = true
	}
	for changed := true; changed; {
		changed = false
		for _, svc := range services {
			if skipped[svc.Name] {
				continue
			}
			for _, dep := range svc.Uses {
				if skipped[dep] {
					skipped[svc.Name], changed = true, true
					missing = append(missing, notReady{service: svc.Name, waitsOn: dep})
					break
				}
			}
		}
	}
	return missing
}

// mountVolumes gives each application's LXC the volumes urbex.yaml
// declares: a named volume it doesn't have yet becomes a new mount
// point, one smaller than declared grows; a running LXC that can't take
// a new mount point at once restarts. An application whose volumes are
// still not mounted after that is not ready, and neither is one with a
// share or a device the operator hasn't bound: it returns them, with the
// pct command for each.
func (o *Orchestrator) mountVolumes(ctx context.Context, env string, allocations map[string]allocation.Entry) ([]notReady, error) {
	node := o.Config.Proxmox.Node
	var missing []notReady
	// The applications of a group share their LXC (lxc:): a share is one
	// mount point of it, read-only only if every application that names
	// it reads only (each container still binds it as it asks), and the
	// keys the operator's commands take are planned per machine.
	readOnly := map[string]map[string]bool{}
	for _, svc := range o.Manifest.Services {
		host := MachineHostname(o.Manifest.Project, svc, env)
		for _, v := range svc.Shares() {
			if readOnly[host] == nil {
				readOnly[host] = map[string]bool{}
			}
			ro, seen := readOnly[host][v.Share]
			readOnly[host][v.Share] = v.ReadOnly && (ro || !seen)
		}
	}
	// The shares' mount points and the devices asked for each machine so
	// far, by path: the applications of a group share their LXC, and its
	// keys. Two maps: a share's key is mp<n>, a device's dev<n>.
	plannedShares := map[int]map[string]string{}
	planned := map[int]map[string]string{}
	// The backups' share (backups.files.target share:<name>), bound into
	// each LXC with data the file layer copies, as the platform's
	// (urbforge/urbex-cli#123).
	backupShare := o.backupSharePath()
	o.backupShareWaiting = map[string]string{}
	for _, svc := range o.Manifest.Services {
		if len(svc.Volumes) == 0 && len(svc.Devices) == 0 {
			continue
		}
		hostname := MachineHostname(o.Manifest.Project, svc, env)
		vmid := allocations[hostname].VMID
		if svc.IsVM() {
			if err := o.attachVMDisks(ctx, svc, hostname, vmid); err != nil {
				return nil, err
			}
			continue
		}
		mps, err := o.Volumes.MountPoints(ctx, node, vmid)
		if err != nil {
			return nil, fmt.Errorf("reading the mount points of %s: %w", hostname, err)
		}
		at := map[string]proxmoxapi.MountPoint{}
		taken := map[int]bool{}
		for _, mp := range mps {
			at[mp.Path] = mp
			taken[mp.Index()] = true
		}
		if plannedShares[vmid] == nil {
			plannedShares[vmid] = map[string]string{}
		}
		for _, key := range plannedShares[vmid] {
			taken[proxmoxapi.MountPoint{Key: key}.Index()] = true
		}
		free := func() (string, error) {
			for i := 0; i < maxMountPoints; i++ {
				if !taken[i] {
					taken[i] = true
					return fmt.Sprintf("mp%d", i), nil
				}
			}
			return "", fmt.Errorf("%s has no free mount point left", hostname)
		}

		// mounted are the keys this LXC must have mounted for the
		// application to start: its named volumes, and its shares once
		// the operator has bound them.
		var mounted []string
		for _, v := range svc.NamedVolumes() {
			want, err := sizeparse.GB(v.SizeOrDefault())
			if err != nil {
				return nil, fmt.Errorf("services %s: volume %s: %w", svc.Name, v.Name, err)
			}
			mp, ok := at[svc.LXCPath(v)]
			switch {
			case !ok:
				key, err := free()
				if err != nil {
					return nil, err
				}
				if err := o.Volumes.AddVolume(ctx, node, vmid, key, o.Config.Proxmox.StoragePool, want, svc.LXCPath(v)); err != nil {
					return nil, fmt.Errorf("adding volume %s to %s: %w", v.Name, hostname, err)
				}
				mounted = append(mounted, key)
				fmt.Fprintf(o.Out, "%s: volume %s, %d GB, mounted at %s (%s).\n", svc.Name, v.Name, want, v.Path, key)
			case mp.SizeGB < want:
				if err := o.Volumes.ResizeVolume(ctx, node, vmid, mp.Key, want); err != nil {
					return nil, fmt.Errorf("growing volume %s of %s: %w", v.Name, hostname, err)
				}
				fmt.Fprintf(o.Out, "%s: volume %s grown from %d to %d GB.\n", svc.Name, v.Name, mp.SizeGB, want)
				mounted = append(mounted, mp.Key)
			case mp.SizeGB > want:
				return nil, fmt.Errorf("services %s: volume %s is %d GB and urbex.yaml asks for %d: Proxmox can't shrink a volume, set its size to %dGi or more", svc.Name, v.Name, mp.SizeGB, want, mp.SizeGB)
			default:
				mounted = append(mounted, mp.Key)
			}
		}
		for _, v := range svc.Shares() {
			source := o.Config.Storage.Shares[v.Share].Path
			ro := readOnly[hostname][v.Share]
			mp, ok := at[svc.LXCPath(v)]
			if ok && path.Clean(mp.Volume) == path.Clean(source) && mp.ReadOnly == ro {
				mounted = append(mounted, mp.Key)
				continue
			}
			key, isPlanned := plannedShares[vmid][svc.LXCPath(v)]
			switch {
			case isPlanned:
			case ok:
				key = mp.Key
			default:
				if key, err = free(); err != nil {
					return nil, err
				}
			}
			plannedShares[vmid][svc.LXCPath(v)] = key
			command := fmt.Sprintf("pct set %d -%s %s,mp=%s", vmid, key, source, svc.LXCPath(v))
			if ro {
				command += ",ro=1"
			}
			missing = append(missing, notReady{service: svc.Name, command: command})
		}
		if backupShare != "" && len(svc.BackedUpVolumes()) > 0 {
			// Not the application's to wait for: only its backup Stack
			// waits. Bound but not mounted yet, it is mounted with the
			// volumes below - an unmounted folder would get the copies.
			target := bootstrap.BackupShareMount
			mp, ok := at[target]
			if ok && path.Clean(mp.Volume) == path.Clean(backupShare) {
				if !slices.Contains(mounted, mp.Key) {
					mounted = append(mounted, mp.Key)
				}
			} else {
				key, isPlanned := plannedShares[vmid][target]
				switch {
				case isPlanned:
				case ok:
					key = mp.Key
				default:
					if key, err = free(); err != nil {
						return nil, err
					}
				}
				plannedShares[vmid][target] = key
				o.backupShareWaiting[hostname] = fmt.Sprintf("pct set %d -%s %s,mp=%s", vmid, key, backupShare, target)
			}
		}
		if planned[vmid] == nil {
			planned[vmid] = map[string]string{}
		}
		bound, unbound, err := o.devices(ctx, svc, hostname, vmid, planned[vmid])
		if err != nil {
			return nil, err
		}
		mounted = append(mounted, bound...)
		missing = append(missing, unbound...)
		if len(mounted) == 0 {
			continue
		}
		// A mount point Proxmox applies only when the LXC restarts is not
		// mounted yet. This apply may have added it, or an earlier one
		// that was interrupted before the restart. The application must
		// not start before it is mounted.
		unmounted := func() ([]string, error) {
			pending, err := o.Volumes.Pending(ctx, node, vmid)
			if err != nil {
				return nil, fmt.Errorf("reading the pending changes of %s: %w", hostname, err)
			}
			return slices.DeleteFunc(slices.Clone(mounted), func(k string) bool { return !slices.Contains(pending, k) }), nil
		}
		keys, err := unmounted()
		if err != nil {
			return nil, err
		}
		if len(keys) > 0 {
			fmt.Fprintf(o.Out, "Restarting %s: Proxmox mounts %s only when its LXC restarts.\n", hostname, strings.Join(keys, ", "))
			if err := o.Volumes.RebootContainer(ctx, node, vmid); err != nil {
				return nil, fmt.Errorf("restarting %s: %w", hostname, err)
			}
			if keys, err = unmounted(); err != nil {
				return nil, err
			}
		}
		if len(keys) > 0 {
			missing = append(missing, notReady{service: svc.Name, volumes: strings.Join(keys, ", ")})
		}
	}
	return missing, nil
}

// devices returns the keys of the device files svc's LXC has of those
// it declares, and one notReady for each it doesn't have yet, with the
// operator's pct set.
func (o *Orchestrator) devices(ctx context.Context, svc manifest.Service, hostname string, vmid int, planned map[string]string) ([]string, []notReady, error) {
	if len(svc.Devices) == 0 {
		return nil, nil, nil
	}
	da, ok := o.Volumes.(DeviceAPI)
	if !ok {
		return nil, nil, fmt.Errorf("%s: devices need the Proxmox API", svc.Name)
	}
	have, err := da.Devices(ctx, o.Config.Proxmox.Node, vmid)
	if err != nil {
		return nil, nil, fmt.Errorf("reading the devices of %s: %w", hostname, err)
	}
	at := map[string]string{}
	taken := map[int]bool{}
	for _, d := range have {
		at[path.Clean(d.Path)] = d.Key
		taken[d.Index()] = true
	}
	for _, key := range planned {
		taken[proxmoxapi.Device{Key: key}.Index()] = true
	}
	var bound []string
	var missing []notReady
	for _, dev := range svc.Devices {
		if key, ok := at[dev]; ok {
			bound = append(bound, key)
			continue
		}
		// Another application of the group asked for it already: the
		// same command, printed once.
		key, ok := planned[dev]
		for i := 0; !ok && i < maxDevices; i++ {
			if !taken[i] {
				taken[i], key, ok = true, fmt.Sprintf("dev%d", i), true
			}
		}
		if !ok {
			return nil, nil, fmt.Errorf("%s has no free device key left", hostname)
		}
		planned[dev] = key
		missing = append(missing, notReady{service: svc.Name, command: fmt.Sprintf("pct set %d -%s %s", vmid, key, dev), device: true})
	}
	return bound, missing, nil
}

// attachVMDisks gives an application's VM a disk per named volume, with
// the volume's serial: a new one is plugged in at once, a smaller one
// grows (ADR-0033). Ansible then formats a new disk, mounts it where an
// LXC mounts the volume, and grows its filesystem.
func (o *Orchestrator) attachVMDisks(ctx context.Context, svc manifest.Service, hostname string, vmid int) error {
	if len(svc.NamedVolumes()) == 0 {
		return nil
	}
	vv, ok := o.vmVolumes()
	if !ok {
		return fmt.Errorf("%s: named volumes in a VM need the Proxmox API", svc.Name)
	}
	node := o.Config.Proxmox.Node
	disks, err := vv.VMDisks(ctx, node, vmid)
	if err != nil {
		return fmt.Errorf("reading the disks of %s: %w", hostname, err)
	}
	bySerial := map[string]proxmoxapi.VMDisk{}
	taken := map[int]bool{0: true}
	for _, d := range disks {
		bySerial[d.Serial] = d
		taken[d.Index()] = true
	}
	for _, v := range svc.NamedVolumes() {
		want, err := sizeparse.GB(v.SizeOrDefault())
		if err != nil {
			return fmt.Errorf("services %s: volume %s: %w", svc.Name, v.Name, err)
		}
		serial := svc.DiskSerial(v)
		d, ok := bySerial[serial]
		switch {
		case !ok:
			key := ""
			for i := 1; i < maxSCSIDisks; i++ {
				if !taken[i] {
					taken[i], key = true, fmt.Sprintf("scsi%d", i)
					break
				}
			}
			if key == "" {
				return fmt.Errorf("%s has no free SCSI disk left", hostname)
			}
			if err := vv.AddVMDisk(ctx, node, vmid, key, o.Config.Proxmox.StoragePool, want, serial); err != nil {
				return fmt.Errorf("adding volume %s to %s: %w", v.Name, hostname, err)
			}
			fmt.Fprintf(o.Out, "%s: volume %s, %d GB, a disk of its VM (%s, serial %s), mounted at %s.\n", svc.Name, v.Name, want, key, serial, v.Path)
		case d.SizeGB < want:
			if err := vv.ResizeVMDisk(ctx, node, vmid, d.Key, want); err != nil {
				return fmt.Errorf("growing volume %s of %s: %w", v.Name, hostname, err)
			}
			fmt.Fprintf(o.Out, "%s: volume %s grown from %d to %d GB.\n", svc.Name, v.Name, d.SizeGB, want)
		case d.SizeGB > want:
			return fmt.Errorf("services %s: volume %s is %d GB and urbex.yaml asks for %d: Proxmox can't shrink a volume, set its size to %dGi or more", svc.Name, v.Name, d.SizeGB, want, d.SizeGB)
		}
	}
	return nil
}

// reportNotReady names the applications apply skipped, with the
// operator's commands for their shares, and fails: the environment isn't
// complete. An application never starts without what it keeps.
func (o *Orchestrator) reportNotReady(env string, missing []notReady) error {
	devices := o.printNotReady(env, missing)
	services := map[string]bool{}
	for _, m := range missing {
		services[m.service] = true
	}
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	sort.Strings(names)
	if devices {
		return fmt.Errorf("not deployed until their LXC has what they keep and the devices they need: %s", strings.Join(names, ", "))
	}
	return fmt.Errorf("not deployed until what they keep is mounted: %s", strings.Join(names, ", "))
}

// printNotReady prints why each application apply skipped waits, with
// the operator's commands, and says whether one of them binds a device.
// Apply prints it also when a later step fails, so the commands are
// never hidden by that failure.
func (o *Orchestrator) printNotReady(env string, missing []notReady) bool {
	first, devices := true, false
	printed := map[string]bool{}
	var waiting []notReady
	for _, m := range missing {
		if m.waitsOn != "" {
			waiting = append(waiting, m)
			continue
		}
		if m.command == "" {
			fmt.Fprintf(o.Out, "%s: the volumes %s of its LXC are not mounted yet, and a container started now would write to the LXC's own disk.\n", m.service, m.volumes)
			continue
		}
		if first {
			fmt.Fprintf(o.Out, "Some applications need shares or devices their LXC doesn't have yet. Binding a folder or a device of the Proxmox node to an LXC needs root@pam: on the node, as root, run\n")
			first = false
		}
		if !printed[m.command] {
			fmt.Fprintf(o.Out, "  %s\n", m.command)
			printed[m.command] = true
		}
		devices = devices || m.device
	}
	if devices {
		fmt.Fprintf(o.Out, "An application in a VM (machine: vm) needs no command for /dev/net/tun: the VM has its own.\n")
	}
	for _, m := range waiting {
		fmt.Fprintf(o.Out, "%s: not deployed until %s is - it uses it, and started now it would wait for it in vain.\n", m.service, m.waitsOn)
	}
	fmt.Fprintf(o.Out, "Then run 'urbex apply %s' again.\n", env)
	return devices
}

// checkDeleteData refuses to destroy LXCs with named volumes unless
// opts.DeleteData says to: their volumes go with them. Shares are never
// touched.
func (o *Orchestrator) checkDeleteData(ctx context.Context, opts Options, services []manifest.Service, allocations map[string]allocation.Entry, removed []removedService) error {
	existing, err := o.existingContainers(ctx)
	if err != nil {
		return err
	}
	volumes, err := o.namedVolumes(ctx, opts.Env, services, allocations, existing)
	if err != nil {
		return err
	}
	var keeping []string
	seen := map[string]bool{}
	for _, svc := range services {
		hostname := MachineHostname(o.Manifest.Project, svc, opts.Env)
		if seen[hostname] {
			continue
		}
		seen[hostname] = true
		for _, name := range volumes[hostname] {
			if svc.LXC == "" {
				name = svc.Name + "/" + name
			}
			keeping = append(keeping, name)
		}
	}
	for _, r := range removed {
		for _, v := range r.volumes {
			keeping = append(keeping, r.svc.Name+"/"+v.name)
		}
	}
	if len(keeping) == 0 {
		return nil
	}
	if !opts.DeleteData {
		return fmt.Errorf("%s (%s) has named volumes: %s. Destroying it deletes them with their machines: run 'urbex destroy %s --delete-data' to do so", o.Manifest.Project, opts.Env, strings.Join(keeping, ", "), opts.Env)
	}
	fmt.Fprintf(o.Out, "Deleting the named volumes of %s (%s) with their machines: %s.\n", o.Manifest.Project, opts.Env, strings.Join(keeping, ", "))
	return nil
}

// refuseMovedVolumes refuses to move an application with named volumes
// away from a machine that stays - out of an LXC group, into another, or
// into one from a group (ADR-0037): it would start with empty volumes on
// its new machine while its data stays on the old one. Moving it off a
// machine that goes is refuseReplacingVolumes' case. With deleteData it
// goes ahead, saying that the old volumes stay where they are until their
// machine is destroyed. Those of an application that runs on its new
// machine already, by machines, were left by an earlier apply.
func (o *Orchestrator) refuseMovedVolumes(ctx context.Context, env string, machines map[string]string, allocations map[string]allocation.Entry, existing map[int]bool, deleteData bool) error {
	if o.Volumes == nil {
		return nil
	}
	machineOf := map[string]string{}
	for _, svc := range o.Manifest.Services {
		machineOf[svc.Name] = MachineHostname(o.Manifest.Project, svc, env)
	}
	var moved []string
	for _, hostname := range slices.Sorted(maps.Keys(allocations)) {
		vmid := allocations[hostname].VMID
		if !existing[vmid] {
			continue
		}
		mps, err := o.Volumes.MountPoints(ctx, o.Config.Proxmox.Node, vmid)
		if err != nil {
			return fmt.Errorf("reading the mount points of %s: %w", hostname, err)
		}
		for _, mp := range mps {
			rest, ok := strings.CutPrefix(mp.Path, manifest.VolumesRoot+"/")
			if !ok {
				continue
			}
			app, volume, _ := strings.Cut(rest, "/")
			if now, declared := machineOf[app]; declared && now != hostname && machines[app] != now {
				moved = append(moved, fmt.Sprintf("%s/%s (on %s, the application now on %s)", app, volume, hostname, now))
			}
		}
	}
	if len(moved) == 0 {
		return nil
	}
	if !deleteData {
		return fmt.Errorf("moving an application to another machine leaves its named volumes behind: %s. Move the data first (back it up, apply, restore), or run 'urbex apply %s --delete-data' to start it with empty volumes", strings.Join(moved, "; "), env)
	}
	fmt.Fprintf(o.Out, "Starting moved applications with empty volumes; the old ones stay on their machine until it is destroyed: %s.\n", strings.Join(moved, "; "))
	return nil
}
