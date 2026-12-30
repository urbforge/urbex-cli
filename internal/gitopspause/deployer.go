package gitopspause

import "context"

// Komodo is the subset of the Komodo client a Deployer uses.
type Komodo interface {
	SetActionTriggers(ctx context.Context, name string, enabled bool) error
	ActionState(ctx context.Context, name string) (exists, running bool, err error)
	StartAction(ctx context.Context, name string) error
	SetProcedureTriggers(ctx context.Context, name string, enabled bool) error
	ProcedureState(ctx context.Context, name string) (exists, running bool, err error)
	RunProcedure(ctx context.Context, name string) error
}

// Deployer is what deploys the GitOps repo in Komodo. Action runs on its
// webhook, on a schedule and when urbex asks, and runs Procedure, which
// deploys the changed Stacks, one run at a time (urbforge/urbex-cli#213).
// On a platform that an older urbex bootstrapped there is no Action yet:
// the Procedure runs on its own webhook and schedule, and Deployer uses
// it directly.
type Deployer struct {
	Komodo            Komodo
	Action, Procedure string
}

// Exists reports whether either is there: not on a new platform.
func (d Deployer) Exists(ctx context.Context) (bool, error) {
	exists, _, err := d.Komodo.ActionState(ctx, d.Action)
	if err != nil || exists {
		return exists, err
	}
	exists, _, err = d.Komodo.ProcedureState(ctx, d.Procedure)
	return exists, err
}

// SetTriggers turns on or off what runs the deploys on their own.
func (d Deployer) SetTriggers(ctx context.Context, enabled bool) error {
	exists, _, err := d.Komodo.ActionState(ctx, d.Action)
	if err != nil {
		return err
	}
	if exists {
		return d.Komodo.SetActionTriggers(ctx, d.Action, enabled)
	}
	return d.Komodo.SetProcedureTriggers(ctx, d.Procedure, enabled)
}

// Running reports a deploy in progress, or one that waits for its turn.
func (d Deployer) Running(ctx context.Context) (bool, error) {
	if _, running, err := d.Komodo.ActionState(ctx, d.Action); err != nil || running {
		return running, err
	}
	_, running, err := d.Komodo.ProcedureState(ctx, d.Procedure)
	return running, err
}

// Run asks for a deploy, without waiting for it.
func (d Deployer) Run(ctx context.Context) error {
	exists, _, err := d.Komodo.ActionState(ctx, d.Action)
	if err != nil {
		return err
	}
	if exists {
		return d.Komodo.StartAction(ctx, d.Action)
	}
	return d.Komodo.RunProcedure(ctx, d.Procedure)
}
