package keycloak

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// keycloakStarting answers 503 for the first n requests, then serves the
// master realm.
func keycloakStarting(n int32) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/realms/master" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) <= n {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"realm":"master"}`))
	}))
	return srv, &calls
}

func TestWaitReady_Ready(t *testing.T) {
	srv, _ := keycloakStarting(0)
	defer srv.Close()
	waited := 0
	if err := WaitReady(context.Background(), srv.Client(), srv.URL, time.Second, time.Millisecond, func() { waited++ }); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if waited != 0 {
		t.Error("a ready Keycloak needs no waiting message")
	}
}

func TestWaitReady_Slow(t *testing.T) {
	srv, calls := keycloakStarting(3)
	defer srv.Close()
	waited := 0
	if err := WaitReady(context.Background(), srv.Client(), srv.URL, time.Second, time.Millisecond, func() { waited++ }); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if waited != 1 || calls.Load() != 4 {
		t.Errorf("waiting message %d times (want once), %d tries (want 4)", waited, calls.Load())
	}
}

func TestWaitReady_Timeout(t *testing.T) {
	srv, _ := keycloakStarting(1 << 30)
	defer srv.Close()
	err := WaitReady(context.Background(), srv.Client(), srv.URL, 20*time.Millisecond, 5*time.Millisecond, nil)
	if err == nil || !strings.Contains(err.Error(), srv.URL) || !strings.Contains(err.Error(), "503") {
		t.Fatalf("WaitReady = %v, want a timeout naming Keycloak and its last answer", err)
	}
}

func TestWaitReady_NotListeningYet(t *testing.T) {
	srv, _ := keycloakStarting(0)
	url := srv.URL
	srv.Close() // nothing listens: connection refused, as before Keycloak's container is up
	err := WaitReady(context.Background(), http.DefaultClient, url, 20*time.Millisecond, 5*time.Millisecond, nil)
	if err == nil || !strings.Contains(err.Error(), "didn't answer within") {
		t.Fatalf("WaitReady = %v, want a timeout", err)
	}
}

// fakeRealms is a Keycloak whose realm creation answers with post, after
// delay; the realm exists for GET once created is set.
type fakeRealms struct {
	delay   time.Duration
	post    int
	created atomic.Bool
	posts   atomic.Int32
	gets    atomic.Int32
}

func (f *fakeRealms) start(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/realms/master/protocol/openid-connect/token":
			w.Write([]byte(`{"access_token":"t"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/admin/realms/shop-prod":
			f.gets.Add(1)
			if !f.created.Load() {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte(`{"realm":"shop-prod"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/admin/realms":
			f.posts.Add(1)
			if f.post < 300 {
				f.created.Store(true)
			}
			time.Sleep(f.delay)
			w.WriteHeader(f.post)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "admin", "pw")
	c.http.Timeout = 50 * time.Millisecond
	c.pollInterval = 5 * time.Millisecond
	c.realmWait = 200 * time.Millisecond
	return c
}

func TestEnsureRealm_Created(t *testing.T) {
	f := &fakeRealms{post: http.StatusCreated}
	if err := f.start(t).EnsureRealm(context.Background(), "shop-prod", "shop"); err != nil {
		t.Fatalf("EnsureRealm: %v", err)
	}
	if f.posts.Load() != 1 {
		t.Errorf("%d POSTs, want 1", f.posts.Load())
	}
}

func TestEnsureRealm_SlowCreationWaitsForTheRealm(t *testing.T) {
	// Keycloak creates the realm but answers after the client's timeout
	// (the nightly of 2026-12-06, urbforge/urbex-cli#192).
	f := &fakeRealms{post: http.StatusCreated, delay: 150 * time.Millisecond}
	if err := f.start(t).EnsureRealm(context.Background(), "shop-prod", "shop"); err != nil {
		t.Fatalf("EnsureRealm = %v, want it to wait for the realm", err)
	}
	if f.posts.Load() != 1 || f.gets.Load() < 2 {
		t.Errorf("%d POSTs (want 1), %d GETs (want the check and at least one poll)", f.posts.Load(), f.gets.Load())
	}
}

func TestEnsureRealm_ConflictMeansItExists(t *testing.T) {
	f := &fakeRealms{post: http.StatusConflict}
	if err := f.start(t).EnsureRealm(context.Background(), "shop-prod", "shop"); err != nil {
		t.Fatalf("EnsureRealm = %v, want a 409 taken as an existing realm", err)
	}
}

func TestEnsureRealm_NeverCreated(t *testing.T) {
	f := &fakeRealms{post: http.StatusGatewayTimeout}
	err := f.start(t).EnsureRealm(context.Background(), "shop-prod", "shop")
	if err == nil || !strings.Contains(err.Error(), "didn't create it within") || !strings.Contains(err.Error(), "urbex-keycloak") {
		t.Fatalf("EnsureRealm = %v, want a clear error naming where to look", err)
	}
}

func TestEnsureRealm_RefusedIsNotWaitedFor(t *testing.T) {
	f := &fakeRealms{post: http.StatusBadRequest}
	err := f.start(t).EnsureRealm(context.Background(), "shop-prod", "shop")
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("EnsureRealm = %v, want the 400 at once", err)
	}
	if f.gets.Load() != 1 {
		t.Errorf("%d GETs, want only the first check", f.gets.Load())
	}
}
