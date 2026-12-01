package provision

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/allocation"
	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/manifest"
)

func TestWriteInventory_PublicServiceGroup(t *testing.T) {
	repoPath := t.TempDir()
	ansibleDir := filepath.Join(repoPath, "ansible", "projects", "my-app", "staging")
	services := []manifest.Service{
		{Name: "api", Runtime: "go", Port: 8080, Public: true},
		{Name: "worker", Runtime: "go", Port: 9090},
	}
	allocations := map[string]allocation.Entry{
		Hostname("my-app", "api", "staging"):    {IP: "192.168.1.210", VMID: 9100},
		Hostname("my-app", "worker", "staging"): {IP: "192.168.1.211", VMID: 9101},
	}

	if err := writeInventory(repoPath, ansibleDir, "my-app", "staging", services, allocations, bootstrap.Endpoints{}, nil, true, true); err != nil {
		t.Fatalf("writeInventory: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(ansibleDir, "inventory.yml"))
	if err != nil {
		t.Fatal(err)
	}
	inventory := string(data)

	if !strings.Contains(inventory, "public_service:") {
		t.Errorf("expected a public_service group:\n%s", inventory)
	}
	if !strings.Contains(inventory, "my-app-api-staging") {
		t.Errorf("expected the public service's host in the inventory:\n%s", inventory)
	}
	if !strings.Contains(inventory, "urbex_app_port: \"8080\"") {
		t.Errorf("expected the public service's port:\n%s", inventory)
	}
	if strings.Contains(inventory, "urbex_app_port: \"9090\"") {
		t.Errorf("a non-public service must not get a port:\n%s", inventory)
	}
}

func TestWriteInventory_NoQuickTunnelNoPublicGroup(t *testing.T) {
	repoPath := t.TempDir()
	ansibleDir := filepath.Join(repoPath, "ansible", "projects", "my-app", "staging")
	services := []manifest.Service{{Name: "api", Runtime: "go", Port: 8080, Public: true}}
	allocations := map[string]allocation.Entry{
		Hostname("my-app", "api", "staging"): {IP: "192.168.1.210", VMID: 9100},
	}

	// quickTunnel: false - e.g. Cloudflare is configured, or
	// cloudflare.quickTunnel isn't set - must leave the group out
	// entirely: an empty group still makes Ansible warn about an
	// unmatched host pattern.
	if err := writeInventory(repoPath, ansibleDir, "my-app", "staging", services, allocations, bootstrap.Endpoints{}, nil, true, false); err != nil {
		t.Fatalf("writeInventory: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(ansibleDir, "inventory.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "public_service") {
		t.Errorf("expected no public_service group without quickTunnel:\n%s", data)
	}
}

// The playbook makes each named volume's folder ready for Docker; a
// share isn't one.
func TestWriteInventory_VolumePaths(t *testing.T) {
	repoPath, ansibleDir := t.TempDir(), t.TempDir()
	services := []manifest.Service{{Name: "db", Image: "postgres", Version: "17", Volumes: []manifest.Volume{
		{Name: "data", Path: "/var/lib/postgresql"},
		{Share: "media", Path: "/media"},
	}}, {Name: "web", Image: "nginx", Version: "1"}}
	allocations := map[string]allocation.Entry{
		"my-app-db-prod":  {IP: "10.0.0.10"},
		"my-app-web-prod": {IP: "10.0.0.11"},
	}
	if err := writeInventory(repoPath, ansibleDir, "my-app", "prod", services, allocations, bootstrap.Endpoints{}, nil, true, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(ansibleDir, "inventory.yml"))
	if err != nil {
		t.Fatal(err)
	}
	inv := string(data)
	if !strings.Contains(inv, "urbex_volume_paths:\n") || !strings.Contains(inv, "- /srv/volumes/db/data\n") {
		t.Errorf("expected the named volume's folder for db:\n%s", inv)
	}
	if strings.Contains(inv, "/srv/shares/media") {
		t.Errorf("a share is not made ready for Docker:\n%s", inv)
	}
	if strings.Count(inv, "urbex_volume_paths") != 1 {
		t.Errorf("only the host with a named volume has the variable:\n%s", inv)
	}
}

// An LXC group is one host, named and labelled after the group, with
// every application's volume folders (ADR-0037).
func TestWriteInventory_GroupIsOneHost(t *testing.T) {
	repoPath, ansibleDir := t.TempDir(), t.TempDir()
	services := []manifest.Service{
		{Name: "sonarr", Image: "sonarr", Version: "4", LXC: "arr", Volumes: []manifest.Volume{{Name: "config", Path: "/config"}}},
		{Name: "radarr", Image: "radarr", Version: "5", LXC: "arr", Volumes: []manifest.Volume{{Name: "config", Path: "/config"}}},
		{Name: "jellyfin", Image: "jellyfin", Version: "10"},
	}
	allocations := map[string]allocation.Entry{
		"media-arr-prod":      {IP: "10.0.0.10"},
		"media-jellyfin-prod": {IP: "10.0.0.11"},
	}
	if err := writeInventory(repoPath, ansibleDir, "media", "prod", services, allocations, bootstrap.Endpoints{}, nil, true, false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(ansibleDir, "inventory.yml"))
	inv := string(data)
	for _, want := range []string{"media-arr-prod:", "media-jellyfin-prod:", "urbex_service: arr", "- /srv/volumes/sonarr/config\n", "- /srv/volumes/radarr/config\n"} {
		if !strings.Contains(inv, want) {
			t.Errorf("inventory lacks %q:\n%s", want, inv)
		}
	}
	if strings.Contains(inv, "media-sonarr-prod") || strings.Count(inv, "ansible_host:") != 2 {
		t.Errorf("want two hosts, the group and jellyfin:\n%s", inv)
	}

	// A Quick Tunnel publishes one application per machine.
	services[0].Public, services[0].Port = true, 8989
	services[1].Public, services[1].Port = true, 7878
	if err := writeInventory(repoPath, ansibleDir, "media", "prod", services, allocations, bootstrap.Endpoints{}, nil, true, true); err == nil || !strings.Contains(err.Error(), "radarr") {
		t.Errorf("two public applications on one Quick Tunnel machine: %v", err)
	}
}

// The platform's Docker Hub mirrors reach the machines' daemon.json
// through the inventory (urbforge/urbex-cli#150).
func TestWriteInventory_RegistryMirrors(t *testing.T) {
	repoPath, ansibleDir := t.TempDir(), t.TempDir()
	services := []manifest.Service{{Name: "web", Image: "nginx", Version: "1"}}
	allocations := map[string]allocation.Entry{"my-app-web-prod": {IP: "10.0.0.10"}}
	ep := bootstrap.Endpoints{RegistryMirrors: []string{"http://10.0.0.5:5000", "https://mirror.example.com"}}
	if err := writeInventory(repoPath, ansibleDir, "my-app", "prod", services, allocations, ep, []string{"192.168.1.202"}, true, false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(ansibleDir, "inventory.yml"))
	if !strings.Contains(string(data), "docker_registry_mirrors: http://10.0.0.5:5000,https://mirror.example.com") {
		t.Errorf("no mirrors in the inventory:\n%s", data)
	}
}

// The machines' nameservers reach the common role, which writes them to
// a running LXC's /etc/resolv.conf (urbforge/urbex-cli#182).
func TestWriteInventory_Nameservers(t *testing.T) {
	repoPath, ansibleDir := t.TempDir(), t.TempDir()
	services := []manifest.Service{{Name: "web", Image: "nginx", Version: "1"}}
	allocations := map[string]allocation.Entry{"my-app-web-prod": {IP: "10.0.0.10"}}
	if err := writeInventory(repoPath, ansibleDir, "my-app", "prod", services, allocations, bootstrap.Endpoints{}, []string{"192.168.1.202"}, true, false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(ansibleDir, "inventory.yml"))
	if !strings.Contains(string(data), "urbex_nameservers: 192.168.1.202\n") {
		t.Errorf("no urbex_nameservers in the inventory:\n%s", data)
	}
}
