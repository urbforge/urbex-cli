package bootstrap

import (
	"context"
	"fmt"
	"time"

	"github.com/urbforge/urbex-cli/internal/gitopspause"
)

// GitOpsDeployer is what deploys the GitOps repo in Komodo k.
func GitOpsDeployer(k gitopspause.Komodo) gitopspause.Deployer {
	return gitopspause.Deployer{Komodo: k, Action: DeployAction, Procedure: GitOpsProcedure}
}

// holdGitOps keeps the GitOps Procedure from running on its own while
// bootstrap runs (urbforge/urbex-cli#211), as apply does
// (urbforge/urbex-cli#201). Bootstrap restarts the platform's LXCs and
// deploys their Stacks itself; the Procedure, on its schedule, would
// deploy them too, and bootstrap would find a Stack busy - Keycloak's,
// rebuilding its image for over 10 minutes on a slow disk, in the upgrade
// from 0.2.0.
//
// An existing Procedure is turned off now, and a run of it in progress
// waited for; a new one is created off by setupPlatform. resume turns it
// on at the end, also when bootstrap fails, and runs it once. Not being
// able to turn it off - Komodo down, a platform half created - is only a
// warning: bootstrap goes on as it did before.
func (o *Orchestrator) holdGitOps(ctx context.Context, clients Clients, komodoURL string) (resume func(), err error) {
	o.gitopsHeld = true
	h := &gitopsHold{o: o, clients: clients, url: komodoURL}
	return gitopspause.Pause(ctx, h, gitopspause.Options{
		Name: GitOpsProcedure,
		Out:  o.Out,
		Poll: gitopsPoll,
		Reconcile: func(ctx context.Context) error {
			if k := h.komodo(); k != nil {
				return GitOpsDeployer(k).Run(ctx)
			}
			return nil
		},
	})
}

// gitopsHold is the GitOps Procedure as bootstrap sees it: one that may
// not exist yet, on a Komodo whose API key bootstrap may not have made
// yet.
type gitopsHold struct {
	o       *Orchestrator
	clients Clients
	url     string
	// paused: an existing Procedure was turned off.
	paused bool
}

// gitopsReady is how long holdGitOps waits for an existing Komodo;
// gitopsPoll, how often it checks a run in progress (0: the default).
var (
	gitopsReady = 30 * time.Second
	gitopsPoll  time.Duration
)

func (h *gitopsHold) komodo() KomodoAPI {
	c := h.o.Credentials
	if c.KomodoAPIKey == "" {
		return nil
	}
	return h.clients.Komodo(h.url, c.KomodoAPIKey, c.KomodoAPISecret)
}

func (h *gitopsHold) SetTriggers(ctx context.Context, enabled bool) error {
	k := h.komodo()
	if enabled {
		if k == nil || (!h.paused && !h.o.gitopsEnsured) {
			return nil // nothing was turned off, nor created off
		}
		return GitOpsDeployer(k).SetTriggers(ctx, true)
	}
	if k == nil || h.o.restore != nil {
		// A new platform, or one rebuilt from its backups: no Komodo runs
		// yet, and setupPlatform ensures the Procedure off.
		return nil
	}
	warn := func(err error) error {
		fmt.Fprintf(h.o.Out, "Warning: the %s Procedure isn't paused (%v): it may deploy a Stack while bootstrap does. If bootstrap stops on 'Stack busy', run it again.\n", GitOpsProcedure, err)
		return nil
	}
	if err := k.WaitReady(ctx, gitopsReady); err != nil {
		return warn(err)
	}
	exists, err := GitOpsDeployer(k).Exists(ctx)
	if err != nil {
		return warn(err)
	}
	if !exists {
		return nil
	}
	if err := GitOpsDeployer(k).SetTriggers(ctx, false); err != nil {
		return warn(err)
	}
	h.paused = true
	return nil
}

func (h *gitopsHold) Running(ctx context.Context) (bool, error) {
	if !h.paused {
		return false, nil
	}
	return GitOpsDeployer(h.komodo()).Running(ctx)
}
