package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/proxmoxapi"
)

// templateProxmox is a fake Proxmox that can build templates: cts holds
// the LXCs of the template range by VMID; inUse are templates with
// clones, which Proxmox won't delete.
type templateProxmox struct {
	fakeProxmox
	cts     map[int]*proxmoxapi.ContainerInfo
	inUse   map[int]bool
	calls   []string
	failing string // the call that fails, if any
}

func (p *templateProxmox) step(name string, vmid int) error {
	p.calls = append(p.calls, fmt.Sprintf("%s %d", name, vmid))
	if name == p.failing {
		return errors.New("403 Forbidden")
	}
	return nil
}
func (p *templateProxmox) Templates(ctx context.Context, node string, from, to int) ([]int, error) {
	var ids []int
	for id := from; id <= to; id++ {
		if c := p.cts[id]; c != nil && c.Template {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
func (p *templateProxmox) Container(ctx context.Context, node string, vmid int) (*proxmoxapi.ContainerInfo, error) {
	return p.cts[vmid], nil
}
func (p *templateProxmox) CreateContainer(ctx context.Context, node string, spec proxmoxapi.ContainerSpec) error {
	if spec.Hostname != TemplateHostname || spec.Pool != "urbex" || !strings.HasPrefix(spec.IPCIDR, "192.168.1.209/") {
		return errors.New("unexpected spec")
	}
	if err := p.step("create", spec.VMID); err != nil {
		return err
	}
	if p.cts == nil {
		p.cts = map[int]*proxmoxapi.ContainerInfo{}
	}
	p.cts[spec.VMID] = &proxmoxapi.ContainerInfo{}
	return nil
}
func (p *templateProxmox) StartContainer(ctx context.Context, node string, vmid int) error {
	return p.step("start", vmid)
}
func (p *templateProxmox) StopContainer(ctx context.Context, node string, vmid int) error {
	return p.step("stop", vmid)
}
func (p *templateProxmox) ConvertToTemplate(ctx context.Context, node string, vmid int) error {
	p.cts[vmid].Template = true
	return p.step("template", vmid)
}
func (p *templateProxmox) SetDescription(ctx context.Context, node string, vmid int, d string) error {
	p.cts[vmid].Description = d
	return p.step("describe", vmid)
}
func (p *templateProxmox) DeleteContainer(ctx context.Context, node string, vmid int) error {
	if p.inUse[vmid] {
		return errors.New("can't remove template with linked clones")
	}
	delete(p.cts, vmid)
	return p.step("delete", vmid)
}

// terraformApplies counts the `terraform apply` runs.
func terraformApplies(calls []Command) int {
	n := 0
	for _, c := range calls {
		if c.Name == "terraform" && len(c.Args) > 0 && c.Args[0] == "apply" {
			n++
		}
	}
	return n
}

func cloneVMIDOf(t *testing.T, dir string) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(dir, "terraform", "base", "terraform.auto.tfvars.json"))
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, `"clone_vm_id"`) {
			return strings.Trim(strings.TrimSpace(strings.SplitN(line, ":", 2)[1]), ",")
		}
	}
	return ""
}

// The platform phase builds the template when it's missing, before the
// LXCs, which are then cloned from it (redemptor#18).
func TestRun_BuildsTheTemplateAndClonesFromIt(t *testing.T) {
	dir := t.TempDir()
	p := &templateProxmox{}
	o, runner, _ := newRunOrchestrator(t, &p.fakeProxmox)
	o.Proxmox = p
	o.Config.Proxmox.Pool = "urbex"
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := strings.Join(p.calls, ","); got != "create 9090,start 9090,stop 9090,template 9090,describe 9090" {
		t.Errorf("proxmox calls = %s", got)
	}
	if first := runner.calls[0]; first.Name != "ansible-playbook" || first.Args[len(first.Args)-1] != "template-playbook.yml" {
		t.Errorf("the template must be prepared first, got %+v", first)
	}
	if v := cloneVMIDOf(t, dir); v != "9090" {
		t.Errorf("clone_vm_id = %q, want 9090", v)
	}
	// A clone gets the template's disk; a second apply grows it to disk_gb.
	if n := terraformApplies(runner.calls); n != 2 {
		t.Errorf("terraform apply ran %d times, want 2", n)
	}
	if !strings.Contains(p.cts[9090].Description, "version "+TemplateVersion(o.Config)) {
		t.Errorf("description %q lacks the version", p.cts[9090].Description)
	}
	inv, _ := os.ReadFile(filepath.Join(dir, "ansible", templateInventory))
	if !strings.Contains(string(inv), "192.168.1.209") || !strings.Contains(string(inv), "alloy_image: docker.io/grafana/alloy:") {
		t.Errorf("template inventory:\n%s", inv)
	}
}

// A current template is reused. A new version is built at another VMID:
// the older template, still the source of linked clones, can't go yet;
// one no LXC uses any more is deleted.
func TestRun_ReusesACurrentTemplateBuildsANewVersionAlongside(t *testing.T) {
	o, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	o.Config.Proxmox.Pool = "urbex"
	current := &templateProxmox{cts: map[int]*proxmoxapi.ContainerInfo{
		9090: {Template: true, Description: templateDescription(TemplateVersion(o.Config))}}}
	o.Proxmox = current
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(current.calls) != 0 {
		t.Errorf("a current template is reused, got calls %v", current.calls)
	}

	dir := t.TempDir()
	o2, _, _ := newRunOrchestrator(t, &fakeProxmox{})
	o2.Config.Proxmox.Pool = "urbex"
	old := &templateProxmox{
		cts: map[int]*proxmoxapi.ContainerInfo{
			9090: {Template: true, Description: templateDescription("000000000000")},
			9091: {Template: true, Description: templateDescription("111111111111")},
			9092: {}, // an interrupted build
		},
		inUse: map[int]bool{9090: true},
	}
	o2.Proxmox = old
	if err := o2.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := "stop 9092,delete 9092,create 9092,start 9092,stop 9092,template 9092,describe 9092,delete 9091"
	if got := strings.Join(old.calls, ","); got != want {
		t.Errorf("calls = %s\nwant    %s", got, want)
	}
	if old.cts[9090] == nil || old.cts[9091] != nil {
		t.Error("the template with clones stays, the unused one goes")
	}
	if v := cloneVMIDOf(t, dir); v != "9092" {
		t.Errorf("clone_vm_id = %q, want the new template 9092", v)
	}
}

// The template only saves time: if Proxmox refuses, LXCs come from the
// Debian template, with a warning, and bootstrap goes on.
func TestRun_WithoutTheTemplateFallsBackToDebian(t *testing.T) {
	dir := t.TempDir()
	o, runner, _ := newRunOrchestrator(t, &fakeProxmox{})
	p := &templateProxmox{failing: "create"}
	o.Proxmox = p
	o.Config.Proxmox.Pool = "urbex"
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v := cloneVMIDOf(t, dir); v != "0" {
		t.Errorf("clone_vm_id = %q, want 0", v)
	}
	if n := terraformApplies(runner.calls); n != 1 {
		t.Errorf("terraform apply ran %d times, want 1", n)
	}
	if !strings.Contains(o.Out.(interface{ String() string }).String(), "couldn't prepare the LXC template") {
		t.Error("expected a warning")
	}
}

// The template's version follows what it is built from.
func TestTemplateVersion(t *testing.T) {
	cfg := validConfig()
	v := TemplateVersion(cfg)
	if len(v) != 12 || v != TemplateVersion(cfg) {
		t.Errorf("version %q: 12 stable hex characters expected", v)
	}
	cfg.Proxmox.LXCTemplate = "local:vztmpl/debian-14.tar.zst"
	if TemplateVersion(cfg) == v {
		t.Error("a new Debian template must change the version")
	}
	v = TemplateVersion(cfg)
	cfg.Proxmox.SSHPublicKey = "ssh-ed25519 AAAAnew urbex"
	if TemplateVersion(cfg) == v {
		t.Error("a new SSH key must change the version: the clones get only the template's")
	}
}

// Keycloak's Stack builds its image: the base image is pulled with the
// database's, before Komodo deploys it.
func TestStackImages_IncludesTheBuiltImagesBase(t *testing.T) {
	images := stackImages("keycloak")
	if !slices.ContainsFunc(images, func(i string) bool { return strings.HasPrefix(i, "quay.io/keycloak/keycloak:") }) || !slices.ContainsFunc(images, func(i string) bool { return strings.Contains(i, "postgres:") }) {
		t.Errorf("stackImages(keycloak) = %v, want Keycloak's base image and PostgreSQL", images)
	}
}

// An environment's LXCs are cloned from the current template, or else
// from the newest outdated one, never from nothing when one is there
// (urbforge/urbex-cli#108).
func TestTemplateToClone(t *testing.T) {
	cfg := validConfig()
	current := "urbex LXC template, version " + TemplateVersion(cfg)
	old := "urbex LXC template, version 0123456789ab"
	tpl := func(desc string) *proxmoxapi.ContainerInfo {
		return &proxmoxapi.ContainerInfo{Template: true, Description: desc}
	}
	for _, tc := range []struct {
		name        string
		cts         map[int]*proxmoxapi.ContainerInfo
		vmid        int
		wantCurrent bool
	}{
		{"current", map[int]*proxmoxapi.ContainerInfo{9090: tpl(old), 9091: tpl(current)}, 9091, true},
		{"outdated: the newest", map[int]*proxmoxapi.ContainerInfo{9090: tpl(old), 9092: tpl(old)}, 9092, false},
		{"none", nil, 0, false},
		{"not urbex's", map[int]*proxmoxapi.ContainerInfo{9090: tpl("someone else's")}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vmid, cur, err := TemplateToClone(context.Background(), &templateProxmox{cts: tc.cts}, cfg)
			if err != nil || vmid != tc.vmid || cur != tc.wantCurrent {
				t.Errorf("got %d, current=%v, %v; want %d, current=%v", vmid, cur, err, tc.vmid, tc.wantCurrent)
			}
		})
	}
}
