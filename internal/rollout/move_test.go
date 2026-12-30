package rollout

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/komodo"
)

func TestMoved(t *testing.T) {
	k := &fakeKomodo{
		stacks: map[string]komodo.StackConfig{
			"shop-who-prod":   {ServerID: "shop-tools-prod", RunDirectory: "environments/prod/shop/who"},
			"shop-old-prod":   {ServerID: "", RunDirectory: "environments/prod/shop/old"},
			"shop-x-api-prod": {ServerID: "shop-x-api-prod", RunDirectory: "environments/prod/shop-x/api"},
		},
		variables: map[string]string{bootstrap.GraphVariable("shop", "prod"): `{"project":"shop","env":"prod","stacks":{` +
			`"shop-api-prod":{"uses":["shop-who-prod"],"ready_within":60,"wait":60},"shop-who-prod":{"uses":[],"ready_within":60,"wait":0}}}`},
	}
	r := newRollout(&fakeGitea{}, k, &fakeGit{})
	got, err := r.Machines(context.Background(), "shop", "prod", []string{"who", "old", "x-api", "new"})
	if want := map[string]string{"who": "shop-tools-prod"}; err != nil || !maps.Equal(got, want) {
		t.Fatalf("machines %v, %v, want %v: project shop-x's api is not shop's x-api", got, err, want)
	}
	if err := r.TakeDownMoved(context.Background(), "shop", "prod", "who"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(k.takenDown, []string{"shop-who-prod"}) || len(k.deleted) > 0 {
		t.Errorf("taken down %v, deleted %v: its Stack moves, it isn't deleted", k.takenDown, k.deleted)
	}
	if graph := k.variables[bootstrap.GraphVariable("shop", "prod")]; strings.Contains(graph, "who") {
		t.Errorf("the reconciler would start it again: %s", graph)
	}
	k.takeDownErr = errors.New("agent unreachable")
	if err := r.TakeDownMoved(context.Background(), "shop", "prod", "who"); err == nil {
		t.Error("want the agent's error")
	}
}
