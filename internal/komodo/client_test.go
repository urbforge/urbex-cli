package komodo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoginAndCreateAPIKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/login/LoginLocalUser":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["username"] != "admin" || body["password"] != "pw" {
				t.Errorf("unexpected login body %v", body)
			}
			w.Write([]byte(`{"type":"Jwt","data":{"jwt":"the-jwt"}}`))
		case "/auth/manage/CreateApiKey":
			if got := r.Header.Get("Authorization"); got != "the-jwt" {
				t.Errorf("expected jwt in Authorization, got %q", got)
			}
			w.Write([]byte(`{"key":"K_x_K","secret":"S_y_S"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "", "")
	jwt, err := c.Login(context.Background(), "admin", "pw")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	key, secret, err := c.CreateAPIKey(context.Background(), jwt, "urbex")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if key != "K_x_K" || secret != "S_y_S" {
		t.Errorf("got key=%q secret=%q", key, secret)
	}
}

func TestEnsureGitProviderAccount_UpdatesExisting(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		if r.Header.Get("X-Api-Key") != "k" || r.Header.Get("X-Api-Secret") != "s" {
			t.Errorf("missing api key headers")
		}
		switch r.URL.Path {
		case "/read/ListGitProviderAccounts":
			w.Write([]byte(`[{"_id":{"$oid":"abc"},"domain":"10.0.0.200:3000","username":"urbex-admin"}]`))
		case "/write/UpdateGitProviderAccount":
			var body struct {
				ID      string         `json:"id"`
				Account map[string]any `json:"account"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.ID != "abc" || body.Account["token"] != "tok" || body.Account["https"] != false {
				t.Errorf("unexpected update body %+v", body)
			}
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	err := New(server.URL, "k", "s").EnsureGitProviderAccount(context.Background(), "10.0.0.200:3000", false, "urbex-admin", "tok")
	if err != nil {
		t.Fatalf("EnsureGitProviderAccount: %v", err)
	}
	if strings.Join(calls, ",") != "/read/ListGitProviderAccounts,/write/UpdateGitProviderAccount" {
		t.Errorf("unexpected calls %v", calls)
	}
}

func TestEnsureBuild_CreatesWhenMissing(t *testing.T) {
	var created map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListBuilds":
			w.Write([]byte(`[{"name":"other"}]`))
		case "/write/CreateBuild":
			json.NewDecoder(r.Body).Decode(&created)
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	cfg := BuildConfig{Repo: "urbex/hello", Branch: "staging", DockerfilePath: "Dockerfile.urbex"}
	if err := New(server.URL, "k", "s").EnsureBuild(context.Background(), "hello-api", cfg); err != nil {
		t.Fatalf("EnsureBuild: %v", err)
	}
	config, _ := created["config"].(map[string]any)
	if created["name"] != "hello-api" || config["repo"] != "urbex/hello" || config["dockerfile_path"] != "Dockerfile.urbex" {
		t.Errorf("unexpected create body %v", created)
	}
}

// urbforge/urbex-cli#234: Komodo refuses to change a Build that is
// running; EnsureBuild waits for it, up to BusyTimeout.
func TestEnsureBuild_WaitsForARunningBuild(t *testing.T) {
	refusals, updates := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListBuilds":
			w.Write([]byte(`[{"name":"hello-api"}]`))
		case "/write/UpdateBuild":
			updates++
			if updates <= refusals {
				http.Error(w, `{"error":"Build busy"}`, http.StatusInternalServerError)
				return
			}
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond

	refusals = 3
	if err := c.EnsureBuild(context.Background(), "hello-api", BuildConfig{}); err != nil || updates != 4 {
		t.Errorf("busy, then free: %v after %d updates, want none after 4", err, updates)
	}

	defer func(d time.Duration) { BusyTimeout = d }(BusyTimeout)
	BusyTimeout = 5 * time.Millisecond
	refusals, updates = 1_000_000, 0
	err := c.EnsureBuild(context.Background(), "hello-api", BuildConfig{})
	if err == nil || !strings.Contains(err.Error(), "hello-api") || !strings.Contains(err.Error(), "still busy after 5ms") || !strings.Contains(err.Error(), "run the command again") {
		t.Errorf("always busy: %v, want the Build named and what to do", err)
	}
}

func TestWaitUpdateAndExplainFailure(t *testing.T) {
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/read/GetUpdate" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["id"] == "aaaaaaaaaaaaaaaaaaaaaaaa" {
			w.Write([]byte(`{"status":"Complete","success":false,
				"logs":[{"stage":"Compose Up","success":false,"stderr":"<span>unknown flag</span>"}]}`))
			return
		}
		polls++
		if polls < 2 {
			w.Write([]byte(`{"_id":{"$oid":"p1"},"status":"InProgress"}`))
			return
		}
		w.Write([]byte(`{"_id":{"$oid":"p1"},"status":"Complete","success":false,
			"logs":[{"stage":"Execute procedure","success":true},
			{"stage":"execution error","success":false,"stdout":"ERROR: see update '<b>aaaaaaaaaaaaaaaaaaaaaaaa</b>'"}]}`))
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	done, err := c.WaitUpdate(context.Background(), "p1", time.Millisecond)
	if err != nil {
		t.Fatalf("WaitUpdate: %v", err)
	}
	if done.Success {
		t.Fatalf("expected a failed update, got %+v", done)
	}
	got := c.ExplainFailure(context.Background(), done)
	if !strings.Contains(got, `"Compose Up"`) || !strings.Contains(got, "unknown flag") || strings.Contains(got, "<span>") {
		t.Errorf("expected the nested update's failure without HTML, got %q", got)
	}
}

func TestAPIErrorIsSurfaced(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"Did not find any Procedure matching nope","trace":[]}`))
	}))
	defer server.Close()

	err := New(server.URL, "k", "s").RunProcedure(context.Background(), "nope")
	if err == nil || !strings.Contains(err.Error(), "Did not find any Procedure matching nope") {
		t.Errorf("expected the komodo error message, got %v", err)
	}
}

func TestEnsureStack_UpdatesExistingByNameAndListsStatus(t *testing.T) {
	var updated map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListStacks":
			w.Write([]byte(`[{"name":"hello-api-staging","info":{"state":"running","services":[{"service":"app","image":"r/o/hello-api:1.4.2"}]}}]`))
		case "/write/UpdateStack":
			json.NewDecoder(r.Body).Decode(&updated)
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	cfg := StackConfig{
		ServerID:           "hello-api-staging",
		Repo:               "urbex/gitops",
		RunDirectory:       "environments/staging/hello/api",
		AdditionalEnvFiles: []EnvFile{{Path: "version.env", Track: true}},
		ConfigFiles:        []ConfigFile{{Path: "config.env", Requires: "Redeploy"}},
	}
	if err := c.EnsureStack(context.Background(), "hello-api-staging", cfg); err != nil {
		t.Fatalf("EnsureStack: %v", err)
	}
	config, _ := updated["config"].(map[string]any)
	files, _ := config["config_files"].([]any)
	if updated["id"] != "hello-api-staging" || config["run_directory"] != "environments/staging/hello/api" || len(files) != 1 {
		t.Fatalf("unexpected update body %v", updated)
	}
	if file := files[0].(map[string]any); file["requires"] != "Redeploy" {
		t.Errorf("tracked files must require a redeploy, got %v", file)
	}

	statuses, err := c.ListStacks(context.Background())
	if err != nil {
		t.Fatalf("ListStacks: %v", err)
	}
	if st := statuses["hello-api-staging"]; st.State != "running" || len(st.Images) != 1 || st.Images[0] != "r/o/hello-api:1.4.2" {
		t.Errorf("unexpected status %+v", st)
	}
}

func TestStackContainerImages_ReadsTheContainers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/read/ListStackServices" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["stack"] != "hello-web-staging" {
			t.Errorf("unexpected body %v", body)
		}
		// The service's own image is another Stack's (#208); the
		// container's is right. A service without a container is skipped.
		w.Write([]byte(`[{"service":"deploy","image":"r/o/hello-web:0.1.0","container":{"name":"hello-web-staging-deploy-1","image":"r/o/hello-web:c80f7d2"}},{"service":"gone","image":"r/o/x:1"}]`))
	}))
	defer server.Close()

	images, err := New(server.URL, "k", "s").StackContainerImages(context.Background(), "hello-web-staging")
	if err != nil || len(images) != 1 || images[0] != "r/o/hello-web:c80f7d2" {
		t.Errorf("StackContainerImages = %v, %v", images, err)
	}
}

func TestDeployStack_WaitsForTheUpdate(t *testing.T) {
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/execute/DeployStack":
			w.Write([]byte(`{"_id":{"$oid":"u1"},"status":"InProgress"}`))
		case "/read/GetUpdate":
			polls++
			if polls < 2 {
				w.Write([]byte(`{"status":"InProgress"}`))
				return
			}
			w.Write([]byte(`{"status":"Complete","success":true}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	done, err := c.DeployStack(context.Background(), "hello-api-staging")
	if err != nil || !done.Success || polls != 2 {
		t.Errorf("DeployStack = %+v, %v after %d polls", done, err, polls)
	}
}

func TestDeleteResource_SkipsMissing(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		switch r.URL.Path {
		case "/read/ListProcedures":
			w.Write([]byte(`[{"name":"hello-staging"}]`))
		case "/write/DeleteProcedure":
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	if err := c.DeleteResource(context.Background(), "Procedure", "hello-staging"); err != nil {
		t.Fatalf("DeleteResource: %v", err)
	}
	if err := c.DeleteResource(context.Background(), "Procedure", "gone"); err != nil {
		t.Fatalf("DeleteResource(missing): %v", err)
	}
	if strings.Join(calls, ",") != "/read/ListProcedures,/write/DeleteProcedure,/read/ListProcedures" {
		t.Errorf("unexpected calls %v", calls)
	}
}

func TestWaitServers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"name":"a","info":{"state":"Ok"}},{"name":"b","info":{"state":"NotOk"}}]`))
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	if _, err := c.WaitServers(context.Background(), []string{"a"}, time.Second); err != nil {
		t.Errorf("expected connected server a to satisfy the wait: %v", err)
	}
	_, err := c.WaitServers(context.Background(), []string{"a", "b", "c"}, 20*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "[b c]") {
		t.Errorf("expected b and c reported as not connected, got %v", err)
	}
}

func TestWaitServers_AcceptsTheNewKeyOfARecreatedServer(t *testing.T) {
	rekeys := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListServers":
			if rekeys == 0 {
				w.Write([]byte(`[{"name":"a","info":{"state":"NotOk","attempted_public_key":"NEWKEY"}},
					{"name":"other","info":{"state":"NotOk","attempted_public_key":"X"}}]`))
				return
			}
			w.Write([]byte(`[{"name":"a","info":{"state":"Ok"}}]`))
		case "/write/UpdateServerPublicKey":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["server"] != "a" || body["public_key"] != "NEWKEY" {
				t.Errorf("unexpected re-key request %v (servers urbex didn't ask about must be left alone)", body)
			}
			rekeys++
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	rekeyed, err := c.WaitServers(context.Background(), []string{"a"}, time.Second)
	if err != nil {
		t.Fatalf("WaitServers: %v", err)
	}
	if rekeys != 1 || strings.Join(rekeyed, ",") != "a" {
		t.Errorf("expected server a to be re-keyed once, got rekeys=%d rekeyed=%v", rekeys, rekeyed)
	}
}

func TestNewStage(t *testing.T) {
	st := NewStage("Build", "RunBuild", "build", []string{"a", "b"})
	if len(st.Executions) != 2 || st.Executions[1].Execution.Params["build"] != "b" || !st.Executions[0].Enabled || !st.Enabled {
		t.Errorf("unexpected stage %+v", st)
	}
}

// Komodo reports a Build's state as a boolean and an Action's as a count
// of runs: WaitIdle waits until both are idle.
func TestWaitIdle_WaitsForTheActionAndTheBuilds(t *testing.T) {
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/GetActionActionState":
			polls++
			if polls < 3 {
				w.Write([]byte(`{"running":1}`))
			} else {
				w.Write([]byte(`{"running":0}`))
			}
		case "/read/ListBuilds":
			w.Write([]byte(`[{"id":"b1","name":"my-app-api"}]`))
		case "/read/GetBuildActionState":
			w.Write([]byte(`{"building":false}`))
		default:
			t.Errorf("unexpected call %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	if err := c.WaitIdle(context.Background(), []string{"my-app-api"}, "urbex-release", time.Second); err != nil {
		t.Fatal(err)
	}
	if polls != 3 {
		t.Errorf("expected to poll the action until idle (3 polls), got %d", polls)
	}
}

// A Stack being deployed (e.g. by a push) can't be updated: EnsureStack
// waits for it instead of failing.
func TestEnsureStack_WaitsWhileTheStackIsBusy(t *testing.T) {
	updates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListStacks":
			w.Write([]byte(`[{"id":"s1","name":"app-api-staging"}]`))
		case "/write/UpdateStack":
			updates++
			if updates < 3 {
				w.WriteHeader(500)
				w.Write([]byte(`{"error":"Stack busy","trace":[]}`))
				return
			}
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	if err := c.EnsureStack(context.Background(), "app-api-staging", StackConfig{}); err != nil {
		t.Fatalf("EnsureStack: %v", err)
	}
	if updates != 3 {
		t.Errorf("expected 3 attempts, got %d", updates)
	}
}

func TestVariables_ReadByNameNeverListed(t *testing.T) {
	vars := map[string]string{"URBEX_GRAPH_SHOP_PROD": "{}"}
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		var body struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		_, ok := vars[body.Name]
		missing := func() {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"no variable found with given name: ` + body.Name + `","trace":[]}`))
		}
		switch r.URL.Path {
		case "/read/GetVariable":
			if !ok {
				missing()
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"name": body.Name, "value": vars[body.Name]})
		case "/write/CreateVariable", "/write/UpdateVariableValue":
			vars[body.Name] = body.Value
			w.Write([]byte(`{}`))
		case "/write/UpdateVariableIsSecret":
			w.Write([]byte(`{}`))
		case "/write/DeleteVariable":
			if !ok {
				missing()
				return
			}
			delete(vars, body.Name)
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	c := New(server.URL, "k", "s")
	if v, ok, err := c.Variable(ctx, "URBEX_GRAPH_SHOP_PROD"); err != nil || !ok || v != "{}" {
		t.Fatalf("Variable = %q, %v, %v", v, ok, err)
	}
	if _, ok, err := c.Variable(ctx, "GONE"); err != nil || ok {
		t.Fatalf("Variable(missing) = %v, %v", ok, err)
	}
	if err := c.EnsureVariable(ctx, "NEW", "1", false); err != nil {
		t.Fatalf("EnsureVariable(new): %v", err)
	}
	if err := c.EnsureVariable(ctx, "NEW", "2", false); err != nil || vars["NEW"] != "2" {
		t.Fatalf("EnsureVariable(existing): %v, %q", err, vars["NEW"])
	}
	if err := c.DeleteVariable(ctx, "NEW"); err != nil {
		t.Fatalf("DeleteVariable: %v", err)
	}
	if err := c.DeleteVariable(ctx, "NEW"); err != nil {
		t.Fatalf("DeleteVariable(missing): %v", err)
	}
	for _, call := range calls {
		if strings.Contains(call, "ListVariables") {
			t.Errorf("listed the variables: %v", calls)
		}
	}
}

// The reconcile Action runs every minute: updating it meanwhile is
// refused as busy, and retried (urbforge/urbex-cli#123's drill hit it).
func TestEnsureAction_WaitsWhileTheActionIsBusy(t *testing.T) {
	updates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListActions":
			w.Write([]byte(`[{"id":"a1","name":"urbex-reconcile"}]`))
		case "/write/UpdateAction":
			updates++
			if updates < 2 {
				w.WriteHeader(500)
				w.Write([]byte(`{"error":"Action busy","trace":[]}`))
				return
			}
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	if err := c.EnsureAction(context.Background(), "urbex-reconcile", ActionConfig{}); err != nil {
		t.Fatalf("EnsureAction: %v", err)
	}
	if updates != 2 {
		t.Errorf("expected 2 attempts, got %d", updates)
	}
}

// urbforge/urbex-cli#201: only the webhook switch is sent, so the
// Procedure's stages and schedule stay as bootstrap set them.
func TestSetProcedureTriggers_SendsOnlyTheSwitch(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/write/UpdateProcedure" {
			http.NotFound(w, r)
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{}`))
	}))
	defer server.Close()
	if err := New(server.URL, "k", "s").SetProcedureTriggers(context.Background(), "urbex-gitops", false); err != nil {
		t.Fatalf("SetProcedureTriggers: %v", err)
	}
	cfg, _ := got["config"].(map[string]any)
	if got["id"] != "urbex-gitops" || len(cfg) != 2 || cfg["webhook_enabled"] != false || cfg["schedule_enabled"] != false {
		t.Errorf("sent %v, want only webhook_enabled and schedule_enabled false for urbex-gitops", got)
	}
}

func TestProcedureTriggers_ReadsBothSwitches(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/read/GetProcedure" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"name":"urbex-gitops","config":{"webhook_enabled":false,"schedule_enabled":true}}`))
	}))
	defer server.Close()
	webhook, schedule, err := New(server.URL, "k", "s").ProcedureTriggers(context.Background(), "urbex-gitops")
	if err != nil || webhook || !schedule {
		t.Errorf("got webhook %v, schedule %v, %v - want false, true", webhook, schedule, err)
	}
}

// urbforge/urbex-cli#211: a missing Procedure, an idle one, a run in
// progress (Komodo counts the runs).
func TestProcedureState(t *testing.T) {
	for _, tc := range []struct {
		list, state             string
		wantExists, wantRunning bool
	}{
		{`[]`, ``, false, false},
		{`[{"name":"urbex-gitops"}]`, `{"running":false}`, true, false},
		{`[{"name":"urbex-gitops"}]`, `{"running":1}`, true, true},
		{`[{"name":"urbex-gitops"}]`, `{"running":true}`, true, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/read/ListProcedures":
				w.Write([]byte(tc.list))
			case "/read/GetProcedureActionState":
				w.Write([]byte(tc.state))
			default:
				http.NotFound(w, r)
			}
		}))
		exists, running, err := New(server.URL, "k", "s").ProcedureState(context.Background(), "urbex-gitops")
		server.Close()
		if err != nil || exists != tc.wantExists || running != tc.wantRunning {
			t.Errorf("%s %s: got %v, %v, %v - want %v, %v", tc.list, tc.state, exists, running, err, tc.wantExists, tc.wantRunning)
		}
	}
}

// urbforge/urbex-cli#213: the same for an Action, which Komodo refuses to
// change while it runs.
func TestActionTriggersAndState(t *testing.T) {
	refusals := 2
	var got, started map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/write/UpdateAction":
			if refusals > 0 {
				refusals--
				http.Error(w, `{"error":"Resource is busy"}`, http.StatusInternalServerError)
				return
			}
			json.NewDecoder(r.Body).Decode(&got)
			w.Write([]byte(`{}`))
		case "/read/GetAction":
			w.Write([]byte(`{"name":"urbex-deploy","config":{"webhook_enabled":true,"schedule_enabled":false}}`))
		case "/read/ListActions":
			w.Write([]byte(`[{"name":"urbex-deploy"}]`))
		case "/read/GetActionActionState":
			w.Write([]byte(`{"running":3}`))
		case "/execute/RunAction":
			json.NewDecoder(r.Body).Decode(&started)
			w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c, ctx := New(server.URL, "k", "s"), context.Background()
	c.pollInterval = time.Millisecond
	if err := c.SetActionTriggers(ctx, "urbex-deploy", false); err != nil {
		t.Fatalf("SetActionTriggers: %v", err)
	}
	cfg, _ := got["config"].(map[string]any)
	if got["id"] != "urbex-deploy" || len(cfg) != 2 || cfg["webhook_enabled"] != false || cfg["schedule_enabled"] != false {
		t.Errorf("sent %v, want only the two switches, false", got)
	}
	if webhook, schedule, err := c.ActionTriggers(ctx, "urbex-deploy"); err != nil || !webhook || schedule {
		t.Errorf("ActionTriggers = %v, %v, %v", webhook, schedule, err)
	}
	if exists, running, err := c.ActionState(ctx, "urbex-deploy"); err != nil || !exists || !running {
		t.Errorf("ActionState = %v, %v, %v", exists, running, err)
	}
	if err := c.StartAction(ctx, "urbex-deploy"); err != nil || started["action"] != "urbex-deploy" {
		t.Errorf("StartAction: %v, sent %v", err, started)
	}
}

// A server whose new key was just accepted reconnects: Komodo may read
// it Ok, then unreachable, then Ok. WaitServers returns only once it was
// Ok in two polls in a row (urbforge/urbex-cli#197).
func TestWaitServers_ARekeyedServerMustStayOk(t *testing.T) {
	states := []string{"NotOk", "Ok", "NotOk", "Ok", "Ok"}
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListServers":
			st := states[min(polls, len(states)-1)]
			polls++
			key := ""
			if st != "Ok" && polls == 1 {
				key = "NEWKEY"
			}
			fmt.Fprintf(w, `[{"name":"a","info":{"state":%q,"attempted_public_key":%q}}]`, st, key)
		case "/write/UpdateServerPublicKey":
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	rekeyed, err := c.WaitServers(context.Background(), []string{"a"}, time.Second)
	if err != nil || strings.Join(rekeyed, ",") != "a" {
		t.Fatalf("WaitServers = %v, %v", rekeyed, err)
	}
	if polls != 5 {
		t.Errorf("expected WaitServers to return after the two Ok polls in a row (5 polls), got %d", polls)
	}
}

// A deploy Komodo fails because the Stack's server is unreachable waits
// for the server to be Ok, then deploys again (urbforge/urbex-cli#197).
func TestDeployStack_WaitsForAnUnreachableServerThenDeploysAgain(t *testing.T) {
	deploys, states := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/execute/DeployStack":
			deploys++
			fmt.Fprintf(w, `{"_id":{"$oid":"u%d"},"status":"InProgress"}`, deploys)
		case "/read/GetUpdate":
			if deploys == 1 {
				w.Write([]byte(`{"status":"Complete","success":false,"logs":[{"stage":"Task Error","stderr":"ERROR: Cannot send command when Server is unreachable or disabled","success":false}]}`))
				return
			}
			w.Write([]byte(`{"status":"Complete","success":true}`))
		case "/read/GetStack":
			w.Write([]byte(`{"name":"shop-db-prod","config":{"server_id":"srv-db"}}`))
		case "/read/GetServerState":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["server"] != "srv-db" {
				t.Errorf("asked the state of server %q, want the Stack's srv-db", body["server"])
			}
			states++
			if states < 3 {
				w.Write([]byte(`{"status":"NotOk"}`))
				return
			}
			w.Write([]byte(`{"status":"Ok"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	done, err := c.DeployStack(context.Background(), "shop-db-prod")
	if err != nil || done == nil || !done.Success {
		t.Fatalf("DeployStack = %+v, %v", done, err)
	}
	if deploys != 2 || states != 3 {
		t.Errorf("expected a second deploy once the server was Ok, got %d deploys after %d state reads", deploys, states)
	}
}

func TestDeployStack_GivesUpOnAServerThatStaysUnreachable(t *testing.T) {
	defer func(d time.Duration) { ServerTimeout = d }(ServerTimeout)
	ServerTimeout = 20 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/execute/DeployStack":
			w.Write([]byte(`{"_id":{"$oid":"u1"},"status":"InProgress"}`))
		case "/read/GetUpdate":
			w.Write([]byte(`{"status":"Complete","success":false,"logs":[{"stage":"Task Error","stderr":"ERROR: Cannot send command when Server is unreachable or disabled","success":false}]}`))
		case "/read/GetStack":
			w.Write([]byte(`{"config":{"server_id":"srv-db"}}`))
		case "/read/GetServerState":
			w.Write([]byte(`{"status":"NotOk"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	c := New(server.URL, "k", "s")
	c.pollInterval = time.Millisecond
	_, err := c.DeployStack(context.Background(), "shop-db-prod")
	if err == nil || !strings.Contains(err.Error(), "still unreachable") || !strings.Contains(err.Error(), "Periphery") {
		t.Errorf("expected the deploy to give up naming the server and Periphery, got %v", err)
	}
}

// slowKomodo is a Komodo that answers the first slow CreateStacks after
// the client's timeout. The Stack is there once createdBy CreateStacks
// were asked (0: never); one asked for after that is refused, as names are
// unique.
type slowKomodo struct {
	slow, createdBy int32
	// hidden: ListStacks shows the Stack only after a second CreateStack.
	hidden  bool
	creates atomic.Int32
	updates atomic.Int32
}

func (f *slowKomodo) start(t *testing.T) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListStacks":
			n := f.creates.Load()
			if f.createdBy > 0 && n >= f.createdBy && (!f.hidden || n > f.createdBy) {
				w.Write([]byte(`[{"name":"shop-api-prod"}]`))
				return
			}
			w.Write([]byte(`[]`))
		case "/write/CreateStack":
			n := f.creates.Add(1)
			if n <= f.slow {
				time.Sleep(300 * time.Millisecond)
			}
			if f.createdBy > 0 && n > f.createdBy {
				w.WriteHeader(http.StatusConflict)
				w.Write([]byte(`{"error":"Resource with name 'shop-api-prod' already exists"}`))
				return
			}
			w.Write([]byte(`{}`))
		case "/write/UpdateStack":
			f.updates.Add(1)
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	c := New(server.URL, "k", "s")
	c.http.Timeout = 100 * time.Millisecond
	c.pollInterval = 5 * time.Millisecond
	c.createWait = 30 * time.Millisecond
	return c
}

func TestEnsureStack_ACreateThatTimedOutButSucceededGoesOn(t *testing.T) {
	// The nightly of 2026-12-28 (urbforge/urbex-cli#220).
	f := &slowKomodo{slow: 1, createdBy: 1}
	if err := f.start(t).EnsureStack(context.Background(), "shop-api-prod", StackConfig{}); err != nil {
		t.Fatalf("EnsureStack = %v, want it to find the Stack", err)
	}
	if f.creates.Load() != 1 || f.updates.Load() != 0 {
		t.Errorf("%d creates, %d updates, want 1 and 0", f.creates.Load(), f.updates.Load())
	}
}

func TestEnsureStack_ACreateThatTimedOutIsTriedAgain(t *testing.T) {
	f := &slowKomodo{slow: 1, createdBy: 2}
	if err := f.start(t).EnsureStack(context.Background(), "shop-api-prod", StackConfig{}); err != nil {
		t.Fatalf("EnsureStack = %v, want the second try to create it", err)
	}
	if f.creates.Load() != 2 {
		t.Errorf("%d creates, want 2", f.creates.Load())
	}
}

func TestEnsureStack_ARefusedRetryOfACreatedStackGoesOn(t *testing.T) {
	// The first create lands only after urbex stopped looking for it.
	f := &slowKomodo{slow: 1, createdBy: 1, hidden: true}
	if err := f.start(t).EnsureStack(context.Background(), "shop-api-prod", StackConfig{}); err != nil {
		t.Fatalf("EnsureStack = %v, want the 409 taken as created", err)
	}
	if f.creates.Load() != 2 {
		t.Errorf("%d creates, want 2", f.creates.Load())
	}
}

func TestEnsureStack_ACreateThatAlwaysTimesOutFailsClearly(t *testing.T) {
	f := &slowKomodo{slow: 100}
	err := f.start(t).EnsureStack(context.Background(), "shop-api-prod", StackConfig{})
	if err == nil || !strings.Contains(err.Error(), "stack shop-api-prod: Komodo didn't answer 3 times") || !strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("EnsureStack = %v, want a clear error with the timeout", err)
	}
	if f.creates.Load() != createAttempts {
		t.Errorf("%d creates, want %d", f.creates.Load(), createAttempts)
	}
}

func TestEnsureStack_ARefusedCreateFailsAtOnce(t *testing.T) {
	creates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/read/ListStacks" {
			w.Write([]byte(`[]`))
			return
		}
		creates++
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":"no server"}`))
	}))
	defer server.Close()
	err := New(server.URL, "k", "s").EnsureStack(context.Background(), "shop-api-prod", StackConfig{})
	if err == nil || !strings.Contains(err.Error(), "no server") || creates != 1 {
		t.Fatalf("EnsureStack = %v after %d creates, want Komodo's error at once", err, creates)
	}
}

func TestStackPlace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/ListStacks":
			w.Write([]byte(`[{"name":"shop-who-prod"},{"name":"shop-old-prod"}]`))
		case "/read/ListServers":
			w.Write([]byte(`[{"id":"a1","name":"urbex-komodo"},{"id":"b2","name":"shop-tools-prod"}]`))
		case "/read/GetStack":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			id := map[string]string{"shop-who-prod": "b2", "shop-old-prod": "gone"}[body["stack"]]
			w.Write([]byte(`{"name":"` + body["stack"] + `","config":{"server_id":"` + id + `","run_directory":"environments/prod/shop/x"}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	c := New(server.URL, "k", "s")
	for name, want := range map[string]string{"shop-who-prod": "shop-tools-prod", "shop-old-prod": ""} {
		place, ok, err := c.StackPlace(context.Background(), name)
		if err != nil || !ok || place.Server != want || place.RunDirectory != "environments/prod/shop/x" {
			t.Errorf("%s: %+v, %v, %v; want server %q", name, place, ok, err, want)
		}
	}
	if _, ok, err := c.StackPlace(context.Background(), "shop-never-prod"); ok || err != nil {
		t.Errorf("a Stack that doesn't exist: %v, %v", ok, err)
	}
}
