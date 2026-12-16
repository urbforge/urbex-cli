package assets

import (
	"io/fs"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const grafanaProvisioning = "stacks/observability/grafana/provisioning"

type alertRule struct {
	UID         string            `yaml:"uid"`
	Title       string            `yaml:"title"`
	Condition   string            `yaml:"condition"`
	NoDataState string            `yaml:"noDataState"`
	For         string            `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
	Data        []struct {
		RefID         string `yaml:"refId"`
		DatasourceUID string `yaml:"datasourceUid"`
		Model         struct {
			Expr string `yaml:"expr"`
		} `yaml:"model"`
	} `yaml:"data"`
}

// Every provisioned alert rule reads a datasource Grafana has, has a
// unique uid and a condition among its queries.
func TestAlertRules_AreProvisionable(t *testing.T) {
	var ds struct {
		Datasources []struct {
			UID string `yaml:"uid"`
		} `yaml:"datasources"`
	}
	readYAML(t, grafanaProvisioning+"/datasources/urbex.yml", &ds)
	known := map[string]bool{"__expr__": true}
	for _, d := range ds.Datasources {
		known[d.UID] = true
	}
	uids := map[string]bool{}
	for _, r := range allRules(t) {
		if uids[r.UID] {
			t.Errorf("uid %s twice", r.UID)
		}
		uids[r.UID] = true
		refs := map[string]bool{}
		for _, d := range r.Data {
			refs[d.RefID] = true
			if !known[d.DatasourceUID] {
				t.Errorf("%s: unknown datasource %q", r.UID, d.DatasourceUID)
			}
		}
		if !refs[r.Condition] {
			t.Errorf("%s: condition %q is none of its queries", r.UID, r.Condition)
		}
	}
}

// The resource alerts (urbex-cli#91): disk and memory, with a severity,
// and silent for a machine that doesn't report.
func TestAlertRules_Resources(t *testing.T) {
	want := map[string]string{"urbex-disk-filling": "warning", "urbex-disk-full": "critical", "urbex-memory-low": "warning"}
	got := map[string]alertRule{}
	for _, r := range allRules(t) {
		got[r.UID] = r
	}
	for uid, severity := range want {
		r, ok := got[uid]
		if !ok {
			t.Errorf("no rule %s", uid)
			continue
		}
		if r.Labels["severity"] != severity {
			t.Errorf("%s: severity %q, want %q", uid, r.Labels["severity"], severity)
		}
		if r.NoDataState != "OK" {
			t.Errorf("%s: a machine that doesn't report raises nothing, noDataState is %q", uid, r.NoDataState)
		}
		expr := r.Data[0].Model.Expr
		for _, label := range []string{"kind", "project", "service", "env", "host"} {
			if !strings.Contains(expr, label) {
				t.Errorf("%s keeps no %s label: %s", uid, label, expr)
			}
		}
		if strings.HasPrefix(uid, "urbex-disk") && (!strings.Contains(expr, `fstype!~"tmpfs`) || !strings.Contains(expr, "mountpoint")) {
			t.Errorf("%s: every real filesystem, by mountpoint: %s", uid, expr)
		}
		if uid == "urbex-memory-low" && strings.Contains(expr, "MemAvailable") {
			t.Errorf("%s: MemAvailable is the telemetry container's, not the LXC's: %s", uid, expr)
		}
	}
}

// The LXC's memory comes from its root cgroup, which the telemetry
// agent keeps under its own names.
func TestTelemetry_KeepsTheLXCMemory(t *testing.T) {
	data, err := fs.ReadFile(Stacks, "stacks/telemetry/config.alloy.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`regex         = "container_memory_(usage_bytes|cache);/"`, `replacement   = "urbex_lxc_memory_$1"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("config.alloy.tmpl lacks %s", want)
		}
	}
}

func allRules(t *testing.T) []alertRule {
	t.Helper()
	files, err := fs.Glob(Stacks, grafanaProvisioning+"/alerting/*.yml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no alerting files: %v", err)
	}
	var rules []alertRule
	for _, f := range files {
		var doc struct {
			Groups []struct {
				Rules []alertRule `yaml:"rules"`
			} `yaml:"groups"`
		}
		readYAML(t, f, &doc)
		for _, g := range doc.Groups {
			rules = append(rules, g.Rules...)
		}
	}
	return rules
}

func readYAML(t *testing.T, name string, v any) {
	t.Helper()
	data, err := fs.ReadFile(Stacks, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// The backup alerts (urbex-cli#124): a machine without a recent backup in
// a layer, and a failed run; silent without backups.
func TestAlertRules_Backups(t *testing.T) {
	got := map[string]alertRule{}
	for _, r := range allRules(t) {
		got[r.UID] = r
	}
	for uid, metric := range map[string]string{"urbex-backup-stale": "urbex_backup_last_success_timestamp_seconds", "urbex-backup-failed": "urbex_backup_last_run_success"} {
		r, ok := got[uid]
		if !ok {
			t.Errorf("no rule %s", uid)
			continue
		}
		if r.NoDataState != "OK" {
			t.Errorf("%s: no backups configured, no alert: noDataState is %q", uid, r.NoDataState)
		}
		if !strings.Contains(r.Data[0].Model.Expr, metric) {
			t.Errorf("%s reads no %s: %s", uid, metric, r.Data[0].Model.Expr)
		}
		if !strings.Contains(r.Annotations["description"], "docs/cookbook.md#the-backups-alert") {
			t.Errorf("%s: no runbook", uid)
		}
	}
	if expr := got["urbex-backup-stale"].Data[0].Model.Expr; !strings.Contains(expr, "urbex_backup_expected_since_timestamp_seconds") || !strings.Contains(expr, "by (machine, layer)") {
		t.Errorf("stale: a machine never backed up counts from its layer's start, by machine and layer: %s", expr)
	}
}

// Technitium's alert (urbex-cli#185): Prometheus' job technitium probes it
// through blackbox-exporter, in the Stack's network; the rule fires when
// neither name answers for a few minutes; Grafana reaches its channels
// through a forwarder while Technitium is down.
func TestAlertRules_Technitium(t *testing.T) {
	var rule *alertRule
	for _, r := range allRules(t) {
		if r.UID == "urbex-technitium-down" {
			rule = &r
		}
	}
	if rule == nil {
		t.Fatal("no rule urbex-technitium-down")
	}
	if !strings.Contains(rule.Data[0].Model.Expr, `probe_success{job="technitium"}`) || rule.Labels["severity"] != "critical" ||
		rule.Labels["service"] != "technitium" || rule.For == "" || rule.For == "0s" {
		t.Errorf("rule = %+v", rule)
	}
	var prom struct {
		ScrapeConfigs []struct {
			JobName       string `yaml:"job_name"`
			MetricsPath   string `yaml:"metrics_path"`
			StaticConfigs []struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"static_configs"`
			RelabelConfigs []struct {
				TargetLabel string `yaml:"target_label"`
				Replacement string `yaml:"replacement"`
			} `yaml:"relabel_configs"`
		} `yaml:"scrape_configs"`
	}
	readYAML(t, "stacks/observability/prometheus.yml", &prom)
	found := false
	for _, j := range prom.ScrapeConfigs {
		if j.JobName != "technitium" {
			continue
		}
		found = true
		var modules []string
		for _, s := range j.StaticConfigs {
			modules = append(modules, s.Labels["__param_module"])
		}
		if j.MetricsPath != "/probe" || strings.Join(modules, ",") != "dns_internal,dns_external" {
			t.Errorf("job technitium: path %s, modules %v", j.MetricsPath, modules)
		}
		address := ""
		for _, r := range j.RelabelConfigs {
			if r.TargetLabel == "__address__" {
				address = r.Replacement
			}
		}
		if address != "blackbox-exporter:9115" {
			t.Errorf("job technitium scrapes %q, want blackbox-exporter by name in the Stack's network", address)
		}
	}
	if !found {
		t.Error("prometheus.yml has no job technitium")
	}
	var compose struct {
		Services map[string]struct {
			DNS        []string `yaml:"dns"`
			ExtraHosts []string `yaml:"extra_hosts"`
			Volumes    []string `yaml:"volumes"`
		} `yaml:"services"`
	}
	readYAML(t, "stacks/observability/compose.yaml", &compose)
	bb := compose.Services["blackbox-exporter"]
	if len(bb.ExtraHosts) != 1 || !strings.HasPrefix(bb.ExtraHosts[0], "technitium:${URBEX_TECHNITIUM_IP") || len(bb.Volumes) != 1 || !strings.HasPrefix(bb.Volumes[0], "./blackbox.yml:") {
		t.Errorf("blackbox-exporter = %+v", bb)
	}
	if dns := compose.Services["grafana"].DNS; len(dns) != 2 || !strings.Contains(dns[0], "URBEX_TECHNITIUM_IP") || !strings.Contains(dns[1], "URBEX_DNS_FALLBACK") {
		t.Errorf("grafana dns = %v: Technitium first, then a forwarder", dns)
	}
}
