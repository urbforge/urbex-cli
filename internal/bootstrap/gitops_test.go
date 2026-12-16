package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/urbforge/urbex-cli/internal/komodo"
)

// urbforge/urbex-cli#211: a new platform's GitOps Procedure is created
// off, and turned on - and run once - when bootstrap ends.
func TestRun_NewPlatform_GitOpsProcedureCreatedOffThenTurnedOn(t *testing.T) {
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	o.Credentials.KomodoAPIKey, o.Credentials.KomodoAPISecret = "", ""
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !reflect.DeepEqual(fp.ensuredTriggers, []bool{false}) || !reflect.DeepEqual(fp.triggers, []bool{true}) || fp.procRuns != 1 {
		t.Errorf("ensured %v, then triggers %v and %d runs - want created off, turned on once, one run", fp.ensuredTriggers, fp.triggers, fp.procRuns)
	}
	if p := fp.procedures[GitOpsProcedure]; !p.WebhookEnabled || !p.ScheduleEnabled {
		t.Errorf("the Procedure is left off: %+v", p)
	}
}

// An existing platform (an upgrade): the Procedure is turned off before
// the LXCs are touched, a run of it in progress is waited for, it stays
// off while setupPlatform updates it, and it is turned on at the end.
func TestRun_ExistingPlatform_PausesTheGitOpsProcedureAndWaitsForItsRun(t *testing.T) {
	defer func(p time.Duration) { gitopsPoll = p }(gitopsPoll)
	gitopsPoll = time.Millisecond
	o, runner, fp := newRunOrchestrator(t, &fakeProxmox{})
	o.Credentials.KomodoAPIKey, o.Credentials.KomodoAPISecret = "key", "secret"
	fp.procedures = map[string]komodo.ProcedureConfig{GitOpsProcedure: {WebhookEnabled: true, ScheduleEnabled: true}}
	fp.procRunning = 2
	out := &bytes.Buffer{}
	o.Out = out
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(runner.calls) == 0 {
		t.Fatal("no terraform run")
	}
	if !reflect.DeepEqual(fp.triggers, []bool{false, true}) || !reflect.DeepEqual(fp.ensuredTriggers, []bool{false}) {
		t.Errorf("triggers %v, ensured %v - want off, kept off, then on", fp.triggers, fp.ensuredTriggers)
	}
	if fp.procRunning != 0 || !strings.Contains(out.String(), "Waiting for the run of the urbex-gitops Procedure") {
		t.Errorf("the run in progress wasn't waited for (%d left):\n%s", fp.procRunning, out)
	}
}

// A bootstrap that fails turns the Procedure back on too.
func TestRun_Fails_TurnsTheGitOpsProcedureBackOn(t *testing.T) {
	o, runner, fp := newRunOrchestrator(t, &fakeProxmox{})
	o.Credentials.KomodoAPIKey, o.Credentials.KomodoAPISecret = "key", "secret"
	fp.procedures = map[string]komodo.ProcedureConfig{GitOpsProcedure: {WebhookEnabled: true, ScheduleEnabled: true}}
	runner.err = errors.New("terraform: boom")
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err == nil {
		t.Fatal("Run succeeded with terraform failing")
	}
	if !reflect.DeepEqual(fp.triggers, []bool{false, true}) {
		t.Errorf("triggers %v, want [false true]", fp.triggers)
	}
	if p := fp.procedures[GitOpsProcedure]; !p.WebhookEnabled || !p.ScheduleEnabled {
		t.Errorf("the Procedure is left off: %+v", p)
	}
}

// A Komodo that doesn't answer doesn't stop bootstrap: it warns, and goes
// on as before.
func TestRun_KomodoDown_WarnsAndGoesOn(t *testing.T) {
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	o.Credentials.KomodoAPIKey, o.Credentials.KomodoAPISecret = "key", "secret"
	fp.komodoDown = true
	out := &bytes.Buffer{}
	o.Out = out
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "isn't paused") || !strings.Contains(out.String(), "run it again") {
		t.Errorf("expected a warning:\n%s", out)
	}
	if !reflect.DeepEqual(fp.triggers, []bool{true}) {
		t.Errorf("triggers %v, want it turned on at the end only", fp.triggers)
	}
}
