package bootstrap

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	platformassets "github.com/urbforge/urbex-cli/platform"
)

type fakeVariables struct {
	values map[string]string
	err    error
}

func (f fakeVariables) Variable(_ context.Context, name string) (string, bool, error) {
	v, ok := f.values[name]
	return v, ok, f.err
}

// The state the backup Action keeps, read back by machine then layer,
// proxmox first; a machine without a backup yet has none, and is stale
// once its layer has backed it up for 36 hours.
func TestReadBackupState(t *testing.T) {
	ctx := context.Background()
	if st, err := ReadBackupState(ctx, fakeVariables{}); st != nil || err != nil {
		t.Errorf("before the first run: %+v, %v", st, err)
	}
	if _, err := ReadBackupState(ctx, fakeVariables{err: errors.New("401")}); err == nil {
		t.Error("an error reading the variable should be returned")
	}
	if _, err := ReadBackupState(ctx, fakeVariables{values: map[string]string{BackupStateVariable: "not json"}}); err == nil {
		t.Error("an unreadable state should be an error")
	}
	state := `{"run": {"at": 1000, "ok": false, "failures": ["restic urbex-gitea: not backed up"]},
		"machines": {"urbex-komodo": {"files": {"since": 10, "last": 900, "size": 5}},
		             "urbex-gitea": {"files": {"since": 10}, "proxmox": {"since": 10, "last": 800, "size": 7}}}}`
	st, err := ReadBackupState(ctx, fakeVariables{values: map[string]string{BackupStateVariable: state}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Run == nil || st.Run.OK || st.Run.At != 1000 || len(st.Run.Failures) != 1 {
		t.Errorf("run: %+v", st.Run)
	}
	var got []string
	for _, l := range st.Last() {
		got = append(got, l.Machine+"/"+l.Layer)
	}
	if strings.Join(got, " ") != "urbex-gitea/proxmox urbex-gitea/files urbex-komodo/files" {
		t.Errorf("order: %v", got)
	}
	last := st.Last()
	if last[0].At != time.Unix(800, 0) || last[0].Size != 7 || !last[1].At.IsZero() {
		t.Errorf("backups: %+v", last)
	}
	if last[0].Stale(time.Unix(800, 0).Add(36*time.Hour)) || !last[0].Stale(time.Unix(800, 0).Add(37*time.Hour)) {
		t.Error("a backup is stale after 36 hours")
	}
	if !last[1].Stale(time.Unix(10, 0).Add(37 * time.Hour)) {
		t.Error("a machine without a backup is stale 36 hours after its layer started")
	}
}

// What the Go side and the Action must agree on: the variable, and the
// folder Komodo Core writes the metrics to and the telemetry agent reads.
func TestBackupState_TheActionAgrees(t *testing.T) {
	driver, _ := platformassets.Komodo.ReadFile("komodo/backup.ts")
	if !strings.Contains(string(driver), `STATE_VARIABLE = "`+BackupStateVariable+`"`) {
		t.Errorf("backup.ts doesn't keep its state in %s", BackupStateVariable)
	}
	logic, _ := platformassets.Komodo.ReadFile("komodo/backup_logic.ts")
	if !strings.Contains(string(logic), `METRICS_FILE = "/metrics/`) {
		t.Error("backup_logic.ts should write its metrics under /metrics")
	}
	compose, err := os.ReadFile("../../platform/ansible/roles/komodo/templates/docker-compose.yml.j2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(compose), "- "+BackupMetricsDir+":/metrics\n") {
		t.Errorf("Komodo Core should mount %s on /metrics", BackupMetricsDir)
	}
}

// Only Komodo's telemetry agent reads metrics files: the backup Action's.
func TestTelemetryAgents_KomodoReadsTheBackupMetrics(t *testing.T) {
	o := backupOrchestrator("", "")
	for _, a := range o.baseTelemetryAgents() {
		dir := t.TempDir()
		if err := WriteTelemetryAgent(dir, a, Endpoints{LokiPushURL: "http://loki", PrometheusWriteURL: "http://prom"}); err != nil {
			t.Fatal(err)
		}
		cfg, _ := os.ReadFile(dir + "/" + TelemetryDir + "/" + a.Host + "/config.alloy")
		has := strings.Contains(string(cfg), `directory = "/host/root`+BackupMetricsDir+`"`)
		if has != (a.Host == Hostname("komodo")) {
			t.Errorf("%s: textfile directory %v\n%s", a.Host, has, cfg)
		}
	}
}
