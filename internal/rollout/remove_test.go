package rollout

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/urbforge/urbex-cli/internal/bootstrap"
	"github.com/urbforge/urbex-cli/internal/komodo"
)

func TestRemoveServices(t *testing.T) {
	setup := func() (*Rollout, *fakeKomodo, *bytes.Buffer) {
		k := &fakeKomodo{
			stacks: map[string]komodo.StackConfig{
				"shop-who-prod":   {ServerID: "shop-tools-prod", RunDirectory: "environments/prod/shop/who"},
				"shop-old-prod":   {ServerID: "", RunDirectory: "environments/prod/shop/old"},
				"shop-x-api-prod": {ServerID: "shop-x-api-prod", RunDirectory: "environments/prod/shop-x/api"},
				"shop-web-prod":   {ServerID: bootstrap.KomodoServerName, RunDirectory: "environments/prod/shop/web"},
			},
			variables: map[string]string{bootstrap.GraphVariable("shop", "prod"): `{"project":"shop","env":"prod","stacks":{` +
				`"shop-api-prod":{"uses":["shop-who-prod","shop-db-prod"],"ready_within":60,"wait":60},` +
				`"shop-who-prod":{"uses":[],"ready_within":60,"wait":0},"shop-db-prod":{"uses":[],"ready_within":60,"wait":0}}}`},
		}
		r := newRollout(&fakeGitea{}, k, &fakeGit{})
		out := &bytes.Buffer{}
		r.Out = out
		return r, k, out
	}
	staying := map[string]bool{"shop-tools-prod": true, "shop-x-api-prod": true}

	r, k, out := setup()
	if err := r.RemoveServices(context.Background(), "shop", "prod", []string{"who", "old", "x-api", "web", "never"}, staying); err != nil {
		t.Fatal(err)
	}
	if want := []string{"shop-who-prod", "shop-web-prod"}; !slices.Equal(k.takenDown, want) {
		t.Errorf("taken down %v, want %v: they are on machines that stay", k.takenDown, want)
	}
	if want := []string{"Stack shop-who-prod", "Stack shop-old-prod", "Stack shop-web-prod"}; !slices.Equal(k.deleted, want) {
		t.Errorf("deleted %v, want %v: project shop-x's api is not shop's x-api", k.deleted, want)
	}
	if !strings.Contains(out.String(), "shop-x-api-prod runs environments/prod/shop-x/api") {
		t.Errorf("the Stack left alone must be named: %s", out)
	}
	if graph := k.variables[bootstrap.GraphVariable("shop", "prod")]; strings.Contains(graph, "who") || !strings.Contains(graph, `"uses":["shop-db-prod"]`) {
		t.Errorf("graph: %s", graph)
	}

	// A container that can't be taken down keeps its Stack.
	r, k, _ = setup()
	k.takeDownErr = errors.New("agent unreachable")
	if err := r.RemoveServices(context.Background(), "shop", "prod", []string{"who"}, staying); err == nil || !strings.Contains(err.Error(), "who") {
		t.Errorf("want an error that names who, got %v", err)
	}
	if len(k.deleted) > 0 {
		t.Errorf("deleted %v while its container runs", k.deleted)
	}
}
