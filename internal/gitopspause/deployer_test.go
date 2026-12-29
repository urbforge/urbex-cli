package gitopspause

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type fakeDeployKomodo struct {
	action, procedure               bool // they exist
	actionRunning, procedureRunning bool
	err                             error
	calls                           []string
}

func (f *fakeDeployKomodo) say(what, name string) error {
	f.calls = append(f.calls, what+" "+name)
	return nil
}

func onOff(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

func (f *fakeDeployKomodo) SetActionTriggers(ctx context.Context, name string, enabled bool) error {
	return f.say("action "+onOff(enabled), name)
}
func (f *fakeDeployKomodo) ActionState(ctx context.Context, name string) (bool, bool, error) {
	return f.action, f.actionRunning, f.err
}
func (f *fakeDeployKomodo) StartAction(ctx context.Context, name string) error {
	return f.say("action run", name)
}
func (f *fakeDeployKomodo) SetProcedureTriggers(ctx context.Context, name string, enabled bool) error {
	return f.say("procedure "+onOff(enabled), name)
}
func (f *fakeDeployKomodo) ProcedureState(ctx context.Context, name string) (bool, bool, error) {
	return f.procedure, f.procedureRunning, nil
}
func (f *fakeDeployKomodo) RunProcedure(ctx context.Context, name string) error {
	return f.say("procedure run", name)
}

// urbforge/urbex-cli#213: everything goes through the Action; on a
// platform an older urbex bootstrapped, straight to the Procedure.
func TestDeployer_UsesTheActionOrTheProcedureOfAnOlderPlatform(t *testing.T) {
	for _, c := range []struct {
		name string
		k    *fakeDeployKomodo
		want []string
	}{
		{"action", &fakeDeployKomodo{action: true, procedure: true}, []string{"action off D", "action on D", "action run D"}},
		{"older platform", &fakeDeployKomodo{procedure: true}, []string{"procedure off P", "procedure on P", "procedure run P"}},
	} {
		d, ctx := Deployer{Komodo: c.k, Action: "D", Procedure: "P"}, context.Background()
		if exists, err := d.Exists(ctx); err != nil || !exists {
			t.Errorf("%s: Exists = %v, %v", c.name, exists, err)
		}
		if err := errors.Join(d.SetTriggers(ctx, false), d.SetTriggers(ctx, true), d.Run(ctx)); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !reflect.DeepEqual(c.k.calls, c.want) {
			t.Errorf("%s: calls %v, want %v", c.name, c.k.calls, c.want)
		}
	}
}

func TestDeployer_RunningIsEitherOne(t *testing.T) {
	for _, c := range []struct{ action, procedure, want bool }{
		{false, false, false}, {true, false, true}, {false, true, true},
	} {
		k := &fakeDeployKomodo{action: true, procedure: true, actionRunning: c.action, procedureRunning: c.procedure}
		if got, err := (Deployer{Komodo: k}).Running(context.Background()); err != nil || got != c.want {
			t.Errorf("action %v, procedure %v: Running = %v, %v", c.action, c.procedure, got, err)
		}
	}
}

func TestDeployer_AnUnreadableKomodoIsAnError(t *testing.T) {
	k := &fakeDeployKomodo{err: errors.New("down")}
	d, ctx := Deployer{Komodo: k}, context.Background()
	if d.SetTriggers(ctx, false) == nil || d.Run(ctx) == nil || len(k.calls) != 0 {
		t.Errorf("expected errors and no calls, got %v", k.calls)
	}
}
