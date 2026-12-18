package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeDNS answers from a map of names; a name it lacks is an error, and
// down makes every lookup time out.
type fakeDNS struct {
	server string
	names  map[string][]string
	down   bool
}

func (f fakeDNS) LookupHost(ctx context.Context, server, name string) ([]string, error) {
	if server != f.server {
		return nil, errors.New("asked " + server + ", not Technitium")
	}
	if f.down {
		return nil, errors.New("lookup " + name + " on " + server + ":53: i/o timeout")
	}
	if ips, ok := f.names[name]; ok {
		return ips, nil
	}
	return nil, errors.New("lookup " + name + ": no such host")
}

var dnsTarget = DNSTarget{Server: "192.168.1.202", Internal: "git.urbex.example.com", InternalIP: "192.168.1.200", External: "docker.io"}

// urbforge/urbex-cli#185: Technitium is every LXC's only nameserver;
// doctor says when it doesn't answer, and what breaks.
func TestDNSChecks(t *testing.T) {
	up := map[string][]string{"git.urbex.example.com": {"192.168.1.200"}, "docker.io": {"44.219.3.189"}}
	for _, c := range []struct {
		name string
		res  fakeDNS
		want []string // name:status of each check
		say  string   // in a failure's detail
		fix  string   // in a failure's fix
	}{
		{"up", fakeDNS{server: "192.168.1.202", names: up},
			[]string{"internal names:ok", "external names:ok"}, "", ""},
		{"down", fakeDNS{server: "192.168.1.202", down: true},
			[]string{"technitium:fail"}, "only nameserver", "docker compose up -d"},
		{"no internal record", fakeDNS{server: "192.168.1.202", names: map[string][]string{"docker.io": {"44.219.3.189"}}},
			[]string{"internal names:fail", "external names:ok"}, "doesn't resolve", "urbex bootstrap"},
		{"internal name elsewhere", fakeDNS{server: "192.168.1.202", names: map[string][]string{"git.urbex.example.com": {"10.0.0.9"}, "docker.io": {"44.219.3.189"}}},
			[]string{"internal names:fail", "external names:ok"}, "not the forge's 192.168.1.200", "urbex bootstrap"},
		{"forwarders down", fakeDNS{server: "192.168.1.202", names: map[string][]string{"git.urbex.example.com": {"192.168.1.200"}}},
			[]string{"internal names:ok", "external names:fail"}, "forwarders", "dns.forwarders"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &Report{}
			DNSChecks(context.Background(), c.res, dnsTarget, r)
			var got []string
			for _, ch := range r.Checks {
				if ch.Group != "dns" {
					t.Errorf("group = %q, want dns", ch.Group)
				}
				got = append(got, ch.Name+":"+ch.Status)
				if ch.Status == Fail && (!strings.Contains(ch.Detail, c.say) || !strings.Contains(ch.Fix, c.fix)) {
					t.Errorf("%s: detail %q / fix %q, want %q / %q", ch.Name, ch.Detail, ch.Fix, c.say, c.fix)
				}
			}
			if strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Errorf("checks = %v, want %v", got, c.want)
			}
			if r.Failed() != strings.Contains(strings.Join(c.want, " "), "fail") {
				t.Errorf("Failed() = %v", r.Failed())
			}
		})
	}
	r := &Report{}
	DNSChecks(context.Background(), nil, dnsTarget, r)
	if len(r.Checks) != 0 {
		t.Errorf("before the platform exists there is nothing to check: %+v", r.Checks)
	}
}

// ServerResolver asks only the server given: one that doesn't listen
// fails, whatever this machine's own resolvers would answer.
func TestServerResolver_AsksOnlyTheServer(t *testing.T) {
	// 192.0.2.0/24 is TEST-NET-1: nothing answers there.
	_, err := ServerResolver{Timeout: 300 * time.Millisecond}.LookupHost(context.Background(), "192.0.2.1", "github.com")
	if err == nil {
		t.Fatal("a lookup through a server that doesn't answer succeeded: it went to another resolver")
	}
	// The error names the name, not this machine's nameserver (Go's
	// "lookup x on <resolv.conf's server>" would mislead).
	if !strings.HasPrefix(err.Error(), "github.com: ") || strings.Contains(err.Error(), " on ") {
		t.Errorf("error = %q", err)
	}
}
