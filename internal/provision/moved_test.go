package provision

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/runner"
)

// failPlaybook fails ansible-playbook, as an unreachable machine does.
type failPlaybook struct{ runner.CommandRunner }

func (f failPlaybook) Run(ctx context.Context, c runner.Command) error {
	if c.Name == "ansible-playbook" {
		return errors.New("exit status 4")
	}
	return f.CommandRunner.Run(ctx, c)
}

// moveTo sets the named service's lxc.
func moveTo(m *manifest.Manifest, name, lxc string) *manifest.Manifest {
	c := *m
	c.Services = slices.Clone(m.Services)
	for i := range c.Services {
		if c.Services[i].Name == name {
			c.Services[i].LXC = lxc
		}
	}
	return &c
}

func movedFixture(t *testing.T) *removalFixture {
	f := newRemovalFixture(t)
	f.ro.machines = map[string]string{"web": "my-app-tools-prod", "who": "my-app-tools-prod", "solo": "my-app-solo-prod"}
	return f
}

// An application that moves is down on its old machine, if that stays,
// before Terraform; plan says it and touches nothing
// (urbforge/urbex-cli#250).
func TestApply_MovedApplication(t *testing.T) {
	for _, tc := range []struct {
		what, name, lxc, moves string
		takenDown              []string
	}{
		{"out of a group", "who", "", "who moves from my-app-tools-prod to my-app-who-prod", []string{"who"}},
		{"into another group", "who", "media", "who moves from my-app-tools-prod to my-app-media-prod", []string{"who"}},
		{"into a group, its machine goes", "solo", "tools", "solo moves from my-app-solo-prod to my-app-tools-prod", nil},
	} {
		t.Run(tc.what, func(t *testing.T) {
			f := movedFixture(t)
			f.o.Manifest = moveTo(groupedApps(), tc.name, tc.lxc)
			f.o.Manifest.Services[2].Port = 8082 // web has 80
			if err := f.o.Plan(context.Background(), f.opts); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(f.out.String(), tc.moves+": apply takes it down on the old machine") {
				t.Errorf("plan lacks %q:\n%s", tc.moves, f.out)
			}
			if !strings.Contains(f.out.String(), "It is down in between") {
				t.Errorf("plan must say that it is down while it moves:\n%s", f.out)
			}
			if len(f.ro.takenDown) > 0 {
				t.Fatalf("plan took down %v", f.ro.takenDown)
			}
			f.o.Runner = runnerCalls{f.o.Runner, func(name string, args []string) {
				if name == "terraform" && args[0] == "apply" && !slices.Equal(f.ro.takenDown, tc.takenDown) {
					t.Errorf("before terraform: taken down %v, want %v", f.ro.takenDown, tc.takenDown)
				}
			}}
			f.apply()
			if !slices.Equal(f.ro.takenDown, tc.takenDown) || len(f.ro.removals) > 0 {
				t.Errorf("taken down %v, want %v; removed %v, want nothing", f.ro.takenDown, tc.takenDown, f.ro.removals)
			}
		})
	}
}

// The playbook gets, for each machine, the Stacks that run on another.
func TestApply_PassesTheStacksElsewhere(t *testing.T) {
	f := movedFixture(t)
	var extra []string
	f.o.Runner = runnerCalls{f.o.Runner, func(name string, args []string) {
		if i := slices.Index(args, "--extra-vars"); name == "ansible-playbook" && i > 0 {
			extra = args[i+1:]
		}
	}}
	f.apply()
	if want := []string{`{"urbex_stacks_elsewhere":{"my-app-solo-prod":["my-app-web-prod","my-app-who-prod"],"my-app-tools-prod":["my-app-solo-prod"]}}`}; !slices.Equal(extra, want) {
		t.Errorf("extra vars %v, want %v", extra, want)
	}
	if len(f.ro.takenDown) > 0 || strings.Contains(f.out.String(), "moves from") {
		t.Errorf("nothing moved, taken down %v:\n%s", f.ro.takenDown, f.out)
	}

	// A removed one may have a copy on either.
	f.o.Manifest = without(groupedApps(), "who")
	f.apply()
	if want := []string{`{"urbex_stacks_elsewhere":{"my-app-solo-prod":["my-app-who-prod","my-app-web-prod"],"my-app-tools-prod":["my-app-who-prod","my-app-solo-prod"]}}`}; !slices.Equal(extra, want) {
		t.Errorf("extra vars %v, want %v", extra, want)
	}
}

// An old machine that doesn't answer: the playbook takes the copy down,
// and if it can't either, apply says that it may still run.
func TestApply_MovedOldMachineUnreachable(t *testing.T) {
	f := movedFixture(t)
	f.o.Manifest = moveTo(groupedApps(), "who", "")
	f.ro.takeDownErr = errors.New("agent unreachable")
	ok := f.o.Runner
	f.o.Runner = failPlaybook{ok}
	if err := f.o.Apply(context.Background(), f.opts); err == nil {
		t.Fatal("want the playbook's error")
	}
	if want := "who may still be running on my-app-tools-prod"; !strings.Contains(f.out.String(), want) {
		t.Errorf("lacks %q:\n%s", want, f.out)
	}
	f.out.(interface{ Reset() }).Reset()
	f.o.Runner = ok
	f.apply()
	if strings.Contains(f.out.String(), "may still be running") {
		t.Errorf("the playbook took it down:\n%s", f.out)
	}
}

// Komodo down: plan goes on, apply doesn't.
func TestPlan_MovesWithoutKomodo(t *testing.T) {
	f := movedFixture(t)
	f.ro.machinesErr = errors.New("no answer")
	if err := f.o.Plan(context.Background(), f.opts); err != nil || !strings.Contains(f.out.String(), "Can't tell whether an application moves") {
		t.Errorf("err %v:\n%s", err, f.out)
	}
	if err := f.o.Apply(context.Background(), f.opts); err == nil {
		t.Error("apply must not guess")
	}
}
