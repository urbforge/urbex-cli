package bootstrap

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/urbforge/urbex-cli/internal/platform"
)

// Every LXC resolves through Technitium only; Technitium's own LXC
// through itself, then its forwarders - the configured nameservers, or the gateway
// (ADR-0027, urbforge/urbex-cli#182).
func TestWriteTFVars_DNSServers(t *testing.T) {
	for _, tc := range []struct {
		servers        []string
		want, wantTech string
	}{
		{nil, `["192.168.1.202"]`, `["192.168.1.202","192.168.1.1"]`},
		{[]string{"192.168.1.53", "1.1.1.1"}, `["192.168.1.202"]`, `["192.168.1.202","192.168.1.53","1.1.1.1"]`},
	} {
		dir := t.TempDir()
		cfg := &platform.Config{}
		cfg.Proxmox.Network.Gateway = "192.168.1.1"
		cfg.Proxmox.Network.DNSServers = tc.servers
		if err := writeTFVars(dir, cfg, map[string]string{"urbex-technitium": "192.168.1.202"}, 24, 0); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "terraform.auto.tfvars.json"))
		if err != nil {
			t.Fatal(err)
		}
		var vars map[string]json.RawMessage
		if err := json.Unmarshal(data, &vars); err != nil {
			t.Fatal(err)
		}
		var got, tech bytes.Buffer
		if err := json.Compact(&got, vars["dns_servers"]); err != nil || got.String() != tc.want {
			t.Errorf("dns_servers = %s, want %s (%v)", got.String(), tc.want, err)
		}
		if err := json.Compact(&tech, vars["technitium_dns_servers"]); err != nil || tech.String() != tc.wantTech {
			t.Errorf("technitium_dns_servers = %s, want %s (%v)", tech.String(), tc.wantTech, err)
		}
	}
}

func TestWriteTFVars_KomodoMemory(t *testing.T) {
	dir := t.TempDir()
	cfg := &platform.Config{Resources: map[string]platform.ServiceResources{"komodo": {Memory: "4Gi"}}}
	if err := writeTFVars(dir, cfg, nil, 24, 0); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "terraform.auto.tfvars.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(`"komodo_memory_mb": 4096`)) {
		t.Errorf("no komodo_memory_mb in %s", data)
	}
}
