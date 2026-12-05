package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urbforge/urbex-cli/internal/platform"
)

// restoreRunner answers the restore playbook's listing with two backup
// runs of the platform's services, and records the rest.
type restoreRunner struct {
	calls    []Command
	restores []map[string]string
}

func (r *restoreRunner) Run(_ context.Context, c Command) error {
	r.calls = append(r.calls, c)
	if c.Name != "ansible-playbook" || len(c.Args) < 5 || c.Args[2] != RestorePlaybook {
		return nil
	}
	var vars map[string]any
	if err := json.Unmarshal([]byte(c.Args[4]), &vars); err != nil {
		return err
	}
	if list, ok := vars["restore_list"].(string); ok {
		var snaps []map[string]any
		for i, day := range []string{"2026-12-04", "2026-12-05"} {
			for j, host := range []string{"urbex-gitea", "urbex-komodo", "urbex-keycloak"} {
				snaps = append(snaps, map[string]any{"id": day + host, "short_id": string(rune('a' + i*3 + j)),
					"time": day + "T06:0" + string(rune('0'+j)) + ":00Z", "hostname": host})
			}
		}
		data, _ := json.Marshal(snaps)
		return os.WriteFile(list, data, 0o600)
	}
	if vars["restore_wait_stacks"] != false {
		return fmt.Errorf("bootstrap --restore can't wait for the platform Stacks' state: Periphery isn't connected yet (%v)", vars["restore_wait_stacks"])
	}
	ids := map[string]string{}
	for k, v := range vars["restore_snapshots"].(map[string]any) {
		ids[k] = v.(string)
	}
	r.restores = append(r.restores, ids)
	return nil
}

// restoreRepo is a GitOps working copy with the operator's
// urbex.platform.yaml.
func restoreRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "urbex.platform.yaml"), []byte("domain: example.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newRestoreOrchestrator(t *testing.T) (*Orchestrator, *restoreRunner, *[]string) {
	t.Helper()
	o, _, fp := newRunOrchestrator(t, &fakeProxmox{})
	o.Config.Backups.Files = platform.FilesBackups{Target: "s3:https://s3.example.com/bucket/urbex"}
	o.Credentials.BackupPassword = "pw"
	o.Credentials.BackupS3AccessKeyID, o.Credentials.BackupS3SecretAccessKey = "id", "secret"
	run := &restoreRunner{}
	o.Runner = run
	var adopted []string
	o.Clients = fp.clients()
	o.Clients.AdoptRepo = func(_ context.Context, dir, remoteURL, token, branch string, keep []string) error {
		adopted = append(adopted, remoteURL)
		if !strings.Contains(strings.Join(keep, " "), "terraform/base/terraform.tfstate") {
			t.Errorf("the new platform's Terraform state should be kept: %v", keep)
		}
		// The restored repo has an environment.
		return os.MkdirAll(filepath.Join(dir, "environments", "prod", "demo"), 0o755)
	}
	return o, run, &adopted
}

func TestRun_Restore_ForgeAndKomodoThenKeycloakFromOneRun(t *testing.T) {
	dir := restoreRepo(t)
	o, run, adopted := newRestoreOrchestrator(t)
	out := &bytes.Buffer{}
	o.Out = out

	if err := o.Run(context.Background(), Options{GitOpsRepoPath: dir, Restore: &RestoreOptions{}}); err != nil {
		t.Fatalf("Run: %v\n%s", err, out)
	}
	if len(run.restores) != 2 {
		t.Fatalf("want two restores (the forge and Komodo, then Keycloak), got %v", run.restores)
	}
	if run.restores[0]["gitea"] != "2026-12-05urbex-gitea" || run.restores[0]["komodo"] != "2026-12-05urbex-komodo" || len(run.restores[0]) != 2 {
		t.Errorf("first the newest run's forge and Komodo: %v", run.restores[0])
	}
	if run.restores[1]["keycloak"] != "2026-12-05urbex-keycloak" || len(run.restores[1]) != 1 {
		t.Errorf("then the same run's Keycloak: %v", run.restores[1])
	}
	if len(*adopted) != 1 || !strings.HasSuffix((*adopted)[0], "/urbex/gitops.git") {
		t.Errorf("the working copy should take the restored forge's repo: %v", *adopted)
	}
	// The order: playbook, restore of forge+Komodo, ..., Keycloak's, the copy.
	var order []string
	for _, c := range run.calls {
		if c.Name == "ansible-playbook" {
			order = append(order, c.Args[2])
		}
	}
	got := strings.Join(order, " ")
	if !strings.HasPrefix(got, "playbook.yml restore-platform.yml restore-platform.yml platform-periphery.yml") ||
		!strings.HasSuffix(got, "restore-platform.yml restore-platform.yml config-copy.yml") {
		t.Errorf("playbooks in the wrong order: %s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, restoreMarker)); !os.IsNotExist(err) {
		t.Error("the marker should be gone once restored")
	}
	if !strings.Contains(out.String(), "urbex apply prod, then urbex restore prod --yes") {
		t.Errorf("the next steps should name the restored environments:\n%s", out)
	}
}

func TestRun_Restore_AtPicksAnOlderRun(t *testing.T) {
	o, run, _ := newRestoreOrchestrator(t)
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: restoreRepo(t), Restore: &RestoreOptions{At: at}}); err != nil {
		t.Fatal(err)
	}
	if run.restores[0]["gitea"] != "2026-12-04urbex-gitea" || run.restores[1]["keycloak"] != "2026-12-04urbex-keycloak" {
		t.Errorf("--at should pick the run of the 4th for every service: %v", run.restores)
	}
}

func TestRun_Restore_RefusesAPlatformThatRuns(t *testing.T) {
	o, run, _ := newRestoreOrchestrator(t)
	// The platform this workspace created, tracked in its state.
	o.Proxmox = &fakeProxmox{hostnames: []string{"urbex-gitea", "urbex-komodo"}}
	dir := restoreRepo(t)
	os.MkdirAll(filepath.Join(dir, "terraform", "base"), 0o755)
	os.WriteFile(filepath.Join(dir, "terraform", "base", "terraform.tfstate"), []byte("{}"), 0o644)
	err := o.Run(context.Background(), Options{GitOpsRepoPath: dir, Restore: &RestoreOptions{}})
	if !errors.Is(err, ErrPlatformExists) || !strings.Contains(err.Error(), "urbex restore platform") {
		t.Fatalf("want ErrPlatformExists pointing to urbex restore platform, got %v", err)
	}
	if len(run.calls) != 0 {
		t.Errorf("nothing should run: %v", run.calls)
	}
}

func TestRun_Restore_NeedsTheFileLayerAndThePassword(t *testing.T) {
	o, _, _ := newRestoreOrchestrator(t)
	o.Config.Backups.Files = platform.FilesBackups{}
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir(), Restore: &RestoreOptions{}}); err == nil || !strings.Contains(err.Error(), "backups.files.target") {
		t.Errorf("without the file layer: %v", err)
	}
	o, _, _ = newRestoreOrchestrator(t)
	o.Credentials.BackupPassword = ""
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: t.TempDir(), Restore: &RestoreOptions{}}); err == nil || !strings.Contains(err.Error(), "backupPassword") {
		t.Errorf("without the password: %v", err)
	}
}

func TestCheckRestore_ResumesOnlyItsOwnRestore(t *testing.T) {
	dir := t.TempDir()
	o := &Orchestrator{Out: &bytes.Buffer{}}
	if err := o.checkRestore(dir, nil); err != nil {
		t.Fatal(err)
	}
	// Stopped half-way (the share to bind): the LXCs it created are there.
	if err := o.checkRestore(dir, []string{"urbex-gitea"}); err != nil {
		t.Errorf("a restore begun here should resume: %v", err)
	}
	if err := o.checkRestore(t.TempDir(), []string{"urbex-gitea"}); !errors.Is(err, ErrPlatformExists) {
		t.Errorf("another workspace's platform: %v", err)
	}
}

func TestRun_Plain_KeepsTheConfigCopyNextToTheBackups(t *testing.T) {
	o, run, _ := newRestoreOrchestrator(t)
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: restoreRepo(t)}); err != nil {
		t.Fatal(err)
	}
	last := run.calls[len(run.calls)-1]
	if last.Name != "ansible-playbook" || last.Args[2] != ConfigCopyPlaybook {
		t.Errorf("a plain bootstrap with the file layer should end with the copy: %v", last)
	}
	if len(run.restores) != 0 {
		t.Errorf("a plain bootstrap restores nothing: %v", run.restores)
	}
}

// With a share target, a restore stops right after the LXCs until the
// operator binds the share: nothing installed meanwhile.
func TestRun_Restore_StopsAfterTheLXCsUntilTheShareIsBound(t *testing.T) {
	o, run, _ := newRestoreOrchestrator(t)
	o.Config.Storage.Shares = map[string]platform.Share{"nas": {Path: "/mnt/pve/nas"}}
	o.Config.Backups.Files = platform.FilesBackups{Target: "share:nas/urbex"}
	o.Proxmox = fakeMounts{}
	out := &bytes.Buffer{}
	o.Out = out
	err := o.Run(context.Background(), Options{GitOpsRepoPath: restoreRepo(t), Restore: &RestoreOptions{}})
	if !errors.Is(err, errShareNotBound) {
		t.Fatalf("want errShareNotBound, got %v", err)
	}
	for _, c := range run.calls {
		if c.Name == "ansible-playbook" {
			t.Errorf("nothing should be installed before the share is bound: %v", c.Args)
		}
	}
	if !strings.Contains(out.String(), "pct set 9000") || !strings.Contains(out.String(), "'urbex bootstrap --restore' again") {
		t.Errorf("it should print the pct set commands and how to go on:\n%s", out)
	}
}

// The restored credentials hold the lost Technitium's token: a new one is
// minted, and the zone and records are written with it.
func TestRun_Restore_MintsATechnitiumTokenForTheNewTechnitium(t *testing.T) {
	o, _, _ := newRestoreOrchestrator(t)
	fp := &fakePlatform{staleTechnitiumToken: "lost-token"}
	adopt := o.Clients.AdoptRepo
	o.Clients = fp.clients()
	o.Clients.AdoptRepo = adopt
	o.Credentials.TechnitiumToken = "lost-token"
	if err := o.Run(context.Background(), Options{GitOpsRepoPath: restoreRepo(t), Restore: &RestoreOptions{}}); err != nil {
		t.Fatal(err)
	}
	if o.Credentials.TechnitiumToken != "technitium-token" {
		t.Errorf("a new token should replace the lost one: %q", o.Credentials.TechnitiumToken)
	}
	if len(fp.technitiumZones) == 0 || len(fp.records) == 0 {
		t.Errorf("the zone and records should be written with the new token: %v %v", fp.technitiumZones, fp.records)
	}
}
