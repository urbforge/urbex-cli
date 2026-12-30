package bootstrap

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every LXC gets Technitium as its only nameserver, Technitium's own LXC
// itself, then the forwarders; the common role writes them to /etc/resolv.conf
// (urbforge/urbex-cli#182).
func TestWriteInventory_Nameservers(t *testing.T) {
	repo := t.TempDir()
	ansibleDir := filepath.Join(repo, "ansible")
	if err := os.MkdirAll(ansibleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ips := map[string]string{"urbex-technitium": "192.168.1.202", "urbex-gitea": "192.168.1.200"}
	if err := writeInventory(ansibleDir, "example.com", "Europe/Rome", Endpoints{}, PublicEndpoints{}, ips, []string{"192.168.1.202"}, []string{"192.168.1.202", "192.168.1.53"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(ansibleDir, "inventory.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var inv inventoryRoot
	if err := yaml.Unmarshal(data, &inv); err != nil {
		t.Fatal(err)
	}
	if inv.All.Vars.KomodoTimezone != "Europe/Rome" {
		t.Errorf("komodo_timezone = %q", inv.All.Vars.KomodoTimezone)
	}
	for group, want := range map[string]string{"urbex_technitium": "192.168.1.202,192.168.1.53", "urbex_gitea": "192.168.1.202"} {
		for host, h := range inv.All.Children[group].Hosts {
			if h.Nameservers != want {
				t.Errorf("%s: urbex_nameservers = %q, want %q", host, h.Nameservers, want)
			}
		}
		if len(inv.All.Children[group].Hosts) == 0 {
			t.Errorf("no host in %s:\n%s", group, data)
		}
	}
}
