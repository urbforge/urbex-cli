package doctor

import (
	"context"
	"strings"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
)

// GitOpsReader reads whether the deploys of the GitOps repo run on their
// webhook and schedule (komodo.Client).
type GitOpsReader interface {
	ActionState(ctx context.Context, name string) (exists, running bool, err error)
	ActionTriggers(ctx context.Context, name string) (webhook, schedule bool, err error)
	ProcedureTriggers(ctx context.Context, name string) (webhook, schedule bool, err error)
}

// gitopsTriggers reads them from the deploy Action, or from the GitOps
// Procedure on a platform that has no such Action yet.
func gitopsTriggers(ctx context.Context, p GitOpsReader) (webhook, schedule bool, err error) {
	exists, _, err := p.ActionState(ctx, bootstrap.DeployAction)
	if err != nil {
		return false, false, err
	}
	if exists {
		return p.ActionTriggers(ctx, bootstrap.DeployAction)
	}
	return p.ProcedureTriggers(ctx, bootstrap.GitOpsProcedure)
}

// GitOpsChecks checks that the GitOps Procedure isn't left paused. urbex
// apply pauses it while it deploys (urbforge/urbex-cli#201) and resumes
// it when it ends, also on an error or a signal; only an apply killed
// outright - kill -9, the machine going down - leaves it paused, and then
// pushes to the GitOps repo aren't deployed. p is nil without Komodo's
// keys.
func GitOpsChecks(ctx context.Context, p GitOpsReader, r *Report) {
	if p == nil {
		return
	}
	add := func(status, detail, fix string) {
		r.add(Check{Group: "gitops", Name: bootstrap.GitOpsProcedure + " procedure", Status: status, Detail: detail, Fix: fix})
	}
	webhook, schedule, err := gitopsTriggers(ctx, p)
	if err != nil {
		add(Warn, "it can't be read from Komodo: "+firstLine(err.Error()), "check that Komodo answers ('urbex status')")
		return
	}
	var off []string
	if !webhook {
		off = append(off, "its webhook")
	}
	if !schedule {
		off = append(off, "its schedule")
	}
	if len(off) > 0 {
		add(Warn, "paused ("+strings.Join(off, " and ")+" off): pushes to the GitOps repo aren't deployed. urbex apply pauses it while it deploys; one killed outright leaves it so",
			"unless an urbex apply is running now: 'urbex bootstrap', or the next apply, turns it back on")
		return
	}
	add(OK, "deploys every push to the GitOps repo, and every 15 minutes", "")
}
