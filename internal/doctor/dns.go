package doctor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
)

// NameResolver asks one nameserver for a name's addresses
// (ServerResolver).
type NameResolver interface {
	LookupHost(ctx context.Context, server, name string) ([]string, error)
}

// ServerResolver asks the nameserver given, on port 53, and nothing
// else: not this machine's resolvers, which may not be Technitium.
type ServerResolver struct{ Timeout time.Duration }

// LookupHost resolves name through server.
func (s ServerResolver) LookupHost(ctx context.Context, server, name string) ([]string, error) {
	timeout := s.Timeout
	if timeout == 0 {
		timeout = 3 * time.Second
	}
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
	}}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// A trailing dot: the name as it is, never with this machine's search
	// domains appended.
	ips, err := r.LookupHost(ctx, strings.TrimSuffix(name, ".")+".")
	// Go's error names the nameserver of this machine's resolv.conf, not
	// the one Dial reached: keep the name and the cause.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		cause := dnsErr.Err
		if dnsErr.IsNotFound {
			cause = "no such name"
		}
		return nil, fmt.Errorf("%s: %s", strings.TrimSuffix(name, "."), cause)
	}
	return ips, err
}

// DNSTarget is what the DNS check asks, and whom.
type DNSTarget struct {
	Server     string // Technitium's address: every LXC's only nameserver
	Internal   string // an internal name: the forge's
	InternalIP string // the address it must have
	External   string // a name outside the platform
}

// DNSChecks checks that Technitium answers, as the LXCs ask it: an
// internal name, and one outside the platform that it forwards. Since
// urbforge/urbex-cli#182 it is every LXC's only nameserver, so when it is
// down no machine resolves anything - image pulls, apt, the forge,
// Komodo and the applications all fail at once - and this says why
// (urbforge/urbex-cli#185). res is nil before the platform exists.
func DNSChecks(ctx context.Context, res NameResolver, t DNSTarget, r *Report) {
	if res == nil {
		return
	}
	add := func(name, status, detail, fix string) {
		r.add(Check{Group: "dns", Name: name, Status: status, Detail: detail, Fix: fix})
	}
	internal, internalErr := res.LookupHost(ctx, t.Server, t.Internal)
	_, externalErr := res.LookupHost(ctx, t.Server, t.External)
	if internalErr != nil && externalErr != nil {
		add("technitium", Fail, "doesn't answer at "+t.Server+":53 ("+firstLine(internalErr.Error())+"). It is every LXC's only nameserver: "+
			"until it answers, no machine resolves any name, and image pulls, apt, the forge, Komodo and the applications fail",
			"'urbex status' shows its LXC, urbex-technitium: start it in Proxmox if it is stopped; if it runs, on the LXC as root: "+
				"'cd /opt/urbex && docker compose ps', then 'docker compose up -d'")
		return
	}
	switch {
	case internalErr != nil:
		add("internal names", Fail, t.Internal+" doesn't resolve through Technitium: "+firstLine(internalErr.Error()),
			"'urbex bootstrap' registers the platform's names again; Technitium's console (urbex status) shows its zone")
	case !slices.Contains(internal, t.InternalIP):
		add("internal names", Fail, t.Internal+" resolves to "+strings.Join(internal, ", ")+", not the forge's "+t.InternalIP,
			"'urbex bootstrap' registers the platform's names again")
	default:
		add("internal names", OK, t.Internal+" -> "+t.InternalIP+", through Technitium ("+t.Server+")", "")
	}
	if externalErr != nil {
		add("external names", Fail, t.External+" doesn't resolve through Technitium: "+firstLine(externalErr.Error())+
			". It answers its own zone, but its forwarders don't answer for the rest: no machine pulls images or reaches the internet",
			"check dns.forwarders (or proxmox.network.dnsServers) in urbex.platform.yaml, then 'urbex bootstrap'")
		return
	}
	add("external names", OK, t.External+" resolves through Technitium's forwarders", "")
}
