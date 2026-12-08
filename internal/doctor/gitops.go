package doctor

import (
	"context"
	"strings"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
)

// ProcedureReader reads whether a Komodo Procedure runs on its webhook
// and its schedule (komodo.Client).
type ProcedureReader interface {
	ProcedureTriggers(ctx context.Context, name string) (webhook, schedule bool, err error)
}

// GitOpsChecks checks that the GitOps Procedure isn't left paused. urbex
// apply pauses it while it deploys (urbforge/urbex-cli#201) and resumes
// it when it ends, also on an error or a signal; only an apply killed
// outright - kill -9, the machine going down - leaves it paused, and then
// pushes to the GitOps repo aren't deployed. p is nil without Komodo's
// keys.
func GitOpsChecks(ctx context.Context, p ProcedureReader, r *Report) {
	if p == nil {
		return
	}
	add := func(status, detail, fix string) {
		r.add(Check{Group: "gitops", Name: bootstrap.GitOpsProcedure + " procedure", Status: status, Detail: detail, Fix: fix})
	}
	webhook, schedule, err := p.ProcedureTriggers(ctx, bootstrap.GitOpsProcedure)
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
