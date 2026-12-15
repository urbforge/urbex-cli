package gitopspause

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeProcedure struct {
	triggers []bool
	onErr    error
	// running: the runs ProcedureState reports in progress, one per call.
	running []bool
	states  int
}

func (f *fakeProcedure) SetProcedureTriggers(ctx context.Context, name string, enabled bool) error {
	if name != "urbex-gitops" {
		return errors.New("unexpected procedure " + name)
	}
	if enabled && f.onErr != nil {
		return f.onErr
	}
	f.triggers = append(f.triggers, enabled)
	return nil
}

func (f *fakeProcedure) ProcedureState(ctx context.Context, name string) (bool, bool, error) {
	f.states++
	if len(f.running) == 0 {
		return true, false, nil
	}
	r := f.running[0]
	f.running = f.running[1:]
	return true, r, nil
}

func opts(out *bytes.Buffer, runs *int) Options {
	return Options{
		Name: "urbex-gitops",
		Out:  out,
		Reconcile: func(ctx context.Context) error {
			*runs++
			return nil
		},
		Poll: time.Millisecond,
	}
}

// Off, then on and one run - also once the caller's context is done.
func TestPause_OffThenOnAndOneRun(t *testing.T) {
	p := &fakeProcedure{}
	out, runs := &bytes.Buffer{}, 0
	ctx, cancel := context.WithCancel(context.Background())
	resume, err := Pause(ctx, p, opts(out, &runs))
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !reflect.DeepEqual(p.triggers, []bool{false}) || runs != 0 {
		t.Fatalf("paused: triggers %v, %d runs", p.triggers, runs)
	}
	cancel()
	resume()
	resume() // once only
	if !reflect.DeepEqual(p.triggers, []bool{false, true}) || runs != 1 {
		t.Errorf("resumed: triggers %v, %d runs - want [false true], 1 run", p.triggers, runs)
	}
}

// urbforge/urbex-cli#211: a run in progress - Keycloak's image rebuilt
// for 12 minutes - is waited for, after the triggers are off, so that no
// new one starts meanwhile.
func TestPause_WaitsForARunInProgress(t *testing.T) {
	p := &fakeProcedure{running: []bool{true, true, false}}
	out, runs := &bytes.Buffer{}, 0
	resume, err := Pause(context.Background(), p, opts(out, &runs))
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	defer resume()
	if p.states != 3 {
		t.Errorf("read the state %d times, want 3 (until the run ended)", p.states)
	}
	if !strings.Contains(out.String(), "Waiting for the run of the urbex-gitops Procedure") || !strings.Contains(out.String(), "has ended") {
		t.Errorf("expected the wait to be said:\n%s", out)
	}
}

func TestPause_GoesOnAfterWaitingTooLong(t *testing.T) {
	p := &fakeProcedure{running: []bool{true, true, true, true, true, true, true, true, true, true}}
	out, runs := &bytes.Buffer{}, 0
	o := opts(out, &runs)
	o.Wait = 5 * time.Millisecond
	resume, err := Pause(context.Background(), p, o)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	defer resume()
	if !strings.Contains(out.String(), "still running after") {
		t.Errorf("expected a warning:\n%s", out)
	}
}

func TestPause_SaysSoWhenTheTriggersStayOff(t *testing.T) {
	p := &fakeProcedure{onErr: errors.New("komodo: 500")}
	out, runs := &bytes.Buffer{}, 0
	resume, err := Pause(context.Background(), p, opts(out, &runs))
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	resume()
	if !strings.Contains(out.String(), "webhook and schedule are still off") || !strings.Contains(out.String(), "urbex bootstrap") {
		t.Errorf("expected a warning naming the fix:\n%s", out)
	}
	if runs != 0 {
		t.Errorf("ran the procedure %d times with its triggers off", runs)
	}
}

// A command ended by a signal (Ctrl-C, kill, a lost SSH session) doesn't
// run its deferred resume: the Procedure is turned back on before the
// signal ends urbex.
func TestPause_ASignalTurnsTheProcedureBackOnFirst(t *testing.T) {
	p := &fakeProcedure{}
	out, runs := &bytes.Buffer{}, 0
	got := make(chan os.Signal, 1)
	defer func(s []os.Signal, f func(os.Signal)) { interruptSignals, reraise = s, f }(interruptSignals, reraise)
	interruptSignals = []os.Signal{syscall.SIGUSR1}
	reraise = func(sig os.Signal) { got <- sig }
	resume, err := Pause(context.Background(), p, opts(out, &runs))
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	syscall.Kill(os.Getpid(), syscall.SIGUSR1)
	select {
	case sig := <-got:
		if sig != syscall.SIGUSR1 {
			t.Errorf("re-raised %v", sig)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the signal was not handled")
	}
	if !reflect.DeepEqual(p.triggers, []bool{false, true}) || runs != 0 {
		t.Errorf("triggers %v, %d runs, want [false true] and no run before the signal ends urbex", p.triggers, runs)
	}
	resume() // turned on once only
	if len(p.triggers) != 2 {
		t.Errorf("triggers %v after resume, want them turned on once", p.triggers)
	}
}
