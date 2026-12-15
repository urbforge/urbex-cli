// Package gitopspause stops Komodo's GitOps Procedure from running on its
// own while a command deploys the platform's or an environment's Stacks
// itself: urbex apply (urbforge/urbex-cli#201) and urbex bootstrap
// (urbforge/urbex-cli#211).
package gitopspause

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// Procedure turns a Komodo Procedure's webhook and schedule on or off.
type Procedure interface {
	SetProcedureTriggers(ctx context.Context, name string, enabled bool) error
}

// stater reports a run in progress; Pause waits for it when the
// Procedure has it.
type stater interface {
	ProcedureState(ctx context.Context, name string) (exists, running bool, err error)
}

// Options says which Procedure Pause holds, and what resume does.
type Options struct {
	// Name is the Procedure's.
	Name string
	// Out receives the waits and the warnings.
	Out io.Writer
	// Reconcile runs once the Procedure is back on, for whatever was
	// pushed meanwhile; nil runs nothing.
	Reconcile func(ctx context.Context) error
	// Poll is how often a run in progress is checked (0: 5s); Wait, how
	// long Pause waits for it to end (0: 20 minutes) before going on.
	Poll, Wait time.Duration
}

// Pause turns the Procedure's webhook and schedule off. Running, the
// Procedure deploys the changed Stacks at once and in no order, and the
// command that deploys them in order finds them busy. A run already in
// progress is waited for, up to Wait: it may be rebuilding an image (as
// Keycloak's, for over 10 minutes on a slow disk), and the command would
// otherwise find its Stack busy.
//
// resume turns the webhook and the schedule back on and calls
// Reconcile. It reports a failure on Out rather than returning it: urbex
// bootstrap, or the next apply, turns them back on. A signal (Ctrl-C,
// kill, a lost SSH session) ends urbex without running the caller's
// deferred resume, so Pause turns the Procedure back on first, then lets
// the signal end urbex as it would have. Two commands paused at once
// share one switch: the first to resume turns it back on for both.
func Pause(ctx context.Context, p Procedure, o Options) (resume func(), err error) {
	if err := p.SetProcedureTriggers(ctx, o.Name, false); err != nil {
		return nil, fmt.Errorf("pausing the %s Procedure while urbex deploys: %w", o.Name, err)
	}
	if s, ok := p.(stater); ok {
		waitRun(ctx, s, o)
	}
	// Turned back on once: by resume, or first if urbex is interrupted.
	var once sync.Once
	turnOn := func(reconcile bool) {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if err := p.SetProcedureTriggers(ctx, o.Name, true); err != nil {
				fmt.Fprintf(o.Out, "Warning: the %s Procedure's webhook and schedule are still off (%v): pushes to the GitOps repo aren't deployed until 'urbex bootstrap' turns them back on.\n", o.Name, err)
				return
			}
			if !reconcile || o.Reconcile == nil {
				return
			}
			if err := o.Reconcile(ctx); err != nil {
				fmt.Fprintf(o.Out, "Warning: %v - the %s Procedure deploys any other push at its next run, within 15 minutes.\n", err, o.Name)
			}
		})
	}
	// A signal urbex was started ignoring (nohup) stays ignored. A crash
	// (a panic) runs the deferred resume.
	sigs := make(chan os.Signal, 1)
	for _, sig := range interruptSignals {
		if !signal.Ignored(sig) {
			signal.Notify(sigs, sig)
		}
	}
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-sigs:
			fmt.Fprintf(o.Out, "\nInterrupted: turning the %s Procedure back on...\n", o.Name)
			turnOn(false)
			reraise(sig)
		case <-done:
		}
	}()
	var stop sync.Once
	return func() {
		stop.Do(func() {
			signal.Stop(sigs)
			close(done)
		})
		turnOn(true)
	}, nil
}

// waitRun waits for a run of the Procedure in progress to end. It is best
// effort: a state it can't read, or a run longer than o.Wait, lets the
// command go on, and its own deploys wait for a busy Stack as before.
func waitRun(ctx context.Context, s stater, o Options) {
	poll, wait := o.Poll, o.Wait
	if poll <= 0 {
		poll = 5 * time.Second
	}
	if wait <= 0 {
		wait = 20 * time.Minute
	}
	deadline := time.Now().Add(wait)
	said := false
	for {
		_, running, err := s.ProcedureState(ctx, o.Name)
		if err != nil || !running {
			if said && err == nil {
				fmt.Fprintf(o.Out, "The %s Procedure's run has ended.\n", o.Name)
			}
			return
		}
		if !said {
			fmt.Fprintf(o.Out, "Waiting for the run of the %s Procedure in progress to end (it may be building an image)...\n", o.Name)
			said = true
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(o.Out, "Warning: the %s Procedure is still running after %s; going on.\n", o.Name, wait)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

// interruptSignals end urbex from outside: Ctrl-C, kill, a closed
// terminal or SSH session.
var interruptSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// reraise ends urbex the way sig would have without Pause.
var reraise = func(sig os.Signal) {
	signal.Reset(sig)
	if p, err := os.FindProcess(os.Getpid()); err == nil {
		_ = p.Signal(sig)
	}
}
