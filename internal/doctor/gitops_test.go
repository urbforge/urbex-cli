package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeProcedure struct {
	webhook, schedule bool
	err               error
	// old: a platform without the deploy Action.
	old bool
}

func (f fakeProcedure) ActionState(ctx context.Context, name string) (bool, bool, error) {
	return !f.old && name == "urbex-deploy", false, f.err
}

func (f fakeProcedure) ActionTriggers(ctx context.Context, name string) (bool, bool, error) {
	if f.old || name != "urbex-deploy" {
		return false, false, errors.New("unexpected action " + name)
	}
	return f.webhook, f.schedule, nil
}

func (f fakeProcedure) ProcedureTriggers(ctx context.Context, name string) (bool, bool, error) {
	if !f.old || name != "urbex-gitops" {
		return false, false, errors.New("unexpected procedure " + name)
	}
	return f.webhook, f.schedule, nil
}

// urbforge/urbex-cli#201: an apply killed outright leaves the GitOps
// Procedure paused; doctor says so, and how to turn it back on.
func TestGitOpsChecks(t *testing.T) {
	for _, c := range []struct {
		name   string
		p      GitOpsReader
		status string
		detail string
	}{
		{"running", fakeProcedure{webhook: true, schedule: true}, OK, "every push"},
		{"running, older platform", fakeProcedure{webhook: true, schedule: true, old: true}, OK, "every push"},
		{"paused, older platform", fakeProcedure{old: true}, Warn, "its webhook and its schedule off"},
		{"paused", fakeProcedure{}, Warn, "its webhook and its schedule off"},
		{"no schedule", fakeProcedure{webhook: true}, Warn, "(its schedule off)"},
		{"komodo down", fakeProcedure{err: errors.New("connection refused")}, Warn, "connection refused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &Report{}
			GitOpsChecks(context.Background(), c.p, r)
			if len(r.Checks) != 1 || r.Checks[0].Status != c.status || !strings.Contains(r.Checks[0].Detail, c.detail) {
				t.Fatalf("checks = %+v, want one %s mentioning %q", r.Checks, c.status, c.detail)
			}
			if c.status == Warn && c.name == "paused" && !strings.Contains(r.Checks[0].Fix, "urbex bootstrap") {
				t.Errorf("the fix should name urbex bootstrap: %q", r.Checks[0].Fix)
			}
		})
	}
	r := &Report{}
	GitOpsChecks(context.Background(), nil, r)
	if len(r.Checks) != 0 {
		t.Errorf("without Komodo's keys there is nothing to check: %+v", r.Checks)
	}
}
