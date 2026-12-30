package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/manifest"
)

// diskVolumes is a Proxmox whose machines have root disks.
type diskVolumes struct {
	*fakeVolumes
	disks map[int]int
}

func (d diskVolumes) RootDiskGB(_ context.Context, _ string, vmid int, _ bool) (int, error) {
	gb, ok := d.disks[vmid]
	if !ok {
		return 0, fmt.Errorf("no machine %d", vmid)
	}
	return gb, nil
}

// A machine's disk never shrinks: without an application of its group, or
// with less resources.disk, it keeps the size it has, and plan and apply
// say so (urbforge/urbex-cli#245).
func TestPlanAndApply_ADiskOnlyGrows(t *testing.T) {
	app := func(name, disk string) manifest.Service {
		return manifest.Service{Name: name, Runtime: "docker", Port: 8080 + int(name[0]), LXC: "tools", Resources: &manifest.Resources{Disk: disk}}
	}
	for name, c := range map[string]struct {
		services         []manifest.Service
		machine          int  // what Proxmox says, 0 without a Proxmox client
		vm, gone, absent bool // the state's machine is a VM; it is gone from Proxmox; there is no state
		want             int
		says             string
	}{
		"an application left":      {services: []manifest.Service{app("a", "5Gi"), app("b", "5Gi")}, machine: 15, want: 15, says: "keeps its disk of 15 GB: urbex.yaml asks for 10 GB"},
		"a smaller disk":           {services: []manifest.Service{app("a", "4Gi")}, machine: 15, want: 15, says: "keeps its disk of 15 GB: urbex.yaml asks for 4 GB"},
		"grown by hand":            {services: []manifest.Service{app("a", "15Gi")}, machine: 40, want: 40, says: "keeps its disk of 40 GB: urbex.yaml asks for 15 GB"},
		"added within the size":    {services: []manifest.Service{app("a", "5Gi"), app("b", "5Gi"), app("c", "5Gi")}, machine: 15, want: 15},
		"added over the size":      {services: []manifest.Service{app("a", "10Gi"), app("b", "10Gi")}, machine: 15, want: 20},
		"from the state":           {services: []manifest.Service{app("a", "5Gi")}, want: 15, says: "keeps its disk of 15 GB"},
		"gone from Proxmox":        {services: []manifest.Service{app("a", "5Gi")}, machine: 15, gone: true, want: 5},
		"it was a VM":              {services: []manifest.Service{app("a", "5Gi")}, machine: 15, vm: true, want: 5},
		"a new environment":        {services: []manifest.Service{app("a", "5Gi")}, absent: true, want: 5},
		"new, its number is taken": {services: []manifest.Service{app("a", "5Gi")}, machine: 15, absent: true, want: 5},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			m := validManifest()
			m.Services = c.services
			o, _, _, out, _ := newOrchestrator(m)
			opts := Options{Env: "prod", GitOpsRepoPath: dir}
			// The first plan gives the machine its number.
			if err := o.Plan(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			tfDir := filepath.Join(dir, "terraform", "projects", m.Project, "prod")
			host := Hostname(m.Project, "tools", "prod")
			vars := func() serviceVars {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(tfDir, "terraform.auto.tfvars.json"))
				if err != nil {
					t.Fatal(err)
				}
				var got tfVars
				if err := json.Unmarshal(data, &got); err != nil {
					t.Fatal(err)
				}
				return got.Services[host]
			}
			vmid := vars().VMID
			if !c.absent {
				kind, disk := "container", `{"size":15}`
				if c.vm {
					kind, disk = "vm", `{"interface":"scsi0","size":15}`
				}
				state := fmt.Sprintf(`{"version":4,"resources":[{"module":"module.service[\"%s\"]","mode":"managed","type":"proxmox_virtual_environment_%s","name":"this","instances":[{"attributes":{"vm_id":%d,"disk":[%s]}}]}]}`, host, kind, vmid, disk)
				os.WriteFile(filepath.Join(tfDir, "terraform.tfstate"), []byte(state), 0o644)
			}
			if c.machine > 0 {
				o.Volumes = diskVolumes{newFakeVolumes(), map[int]int{vmid: c.machine}}
				ids := containerList{vmid}
				if c.gone {
					ids = nil
				}
				o.Proxmox = ids
			}
			out.Reset()
			if err := o.Plan(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			if got := vars().DiskGB; got != c.want {
				t.Errorf("Terraform is asked for %d GB, want %d", got, c.want)
			}
			if says := strings.Contains(out.String(), "keeps its disk"); says != (c.says != "") || !strings.Contains(out.String(), c.says) {
				t.Errorf("plan says %q, want %q", out, c.says)
			}
			if c.says != "" {
				out.Reset()
				if err := o.Apply(context.Background(), opts); err != nil {
					t.Fatal(err)
				}
				if vars().DiskGB != c.want || !strings.Contains(out.String(), c.says) {
					t.Errorf("apply asks for %d GB and says %q", vars().DiskGB, out)
				}
			}
		})
	}
}

type containerList []int

func (l containerList) ListContainerIDs(context.Context, string) ([]int, error) { return l, nil }
