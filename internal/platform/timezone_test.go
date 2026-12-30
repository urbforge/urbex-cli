package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidTimezone(t *testing.T) {
	for name, want := range map[string]bool{"Europe/Rome": true, "Etc/UTC": true, "UTC": true, "America/Argentina/Buenos_Aires": true,
		"": false, "Local": false, "Europe/Roma": false, "CEST": false, "../etc/passwd": false, "Europe/Rome\nX=1": false} {
		if got := ValidTimezone(name); got != want {
			t.Errorf("ValidTimezone(%q) = %v", name, got)
		}
	}
}

func TestDetectTimezone(t *testing.T) {
	dir := t.TempDir()
	zone := func(name string) string {
		file := filepath.Join(dir, "zoneinfo", name)
		os.MkdirAll(filepath.Dir(file), 0o755)
		os.WriteFile(file, nil, 0o644)
		link := filepath.Join(dir, strings.ReplaceAll(name, "/", "-"))
		os.Symlink(file, link)
		return link
	}
	text := func(name, content string) string {
		file := filepath.Join(dir, name)
		os.WriteFile(file, []byte(content), 0o644)
		return file
	}
	none := filepath.Join(dir, "none")
	for _, tc := range []struct{ name, tz, file, link, want string }{
		{"TZ", "Asia/Tokyo", none, zone("Europe/Rome"), "Asia/Tokyo"},
		{"TZ with a colon", ":Asia/Tokyo", none, none, "Asia/Tokyo"},
		{"TZ is UTC", "UTC", none, zone("Europe/Rome"), ""},
		{"TZ is no name", "CET-1CEST", none, none, ""},
		{"the link", "", none, zone("Europe/Rome"), "Europe/Rome"},
		{"the link, not a stale file", "", text("stale", "Asia/Tokyo\n"), zone("Europe/Rome"), "Europe/Rome"},
		{"a container's UTC", "", text("utc", "Etc/UTC\n"), zone("Etc/UTC"), ""},
		{"the file, localtime being a copy", "", text("tz", "Europe/Rome\n"), text("copy", "TZif"), "Europe/Rome"},
		{"nothing", "", none, none, ""},
	} {
		if got := detectTimezone(tc.tz, tc.file, tc.link); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The zone goes in a new file as a setting where it is known; a
// commented example otherwise. Either way the backups follow it.
func TestTemplate_Timezone(t *testing.T) {
	defer func(f func() string) { localTimezone = f }(localTimezone)
	for zone, want := range map[string]string{"Europe/Rome": "Europe/Rome", "": "Etc/UTC"} {
		localTimezone = func() string { return zone }
		path := filepath.Join(t.TempDir(), "urbex.platform.yaml")
		if err := WriteTemplate(path); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Timezone != zone || cfg.Backups.Timezone != want {
			t.Errorf("zone %q: timezone %q, backups %q", zone, cfg.Timezone, cfg.Backups.Timezone)
		}
	}
}

func TestValidate_Timezone(t *testing.T) {
	cfg := &Config{Timezone: "Europe/Roma"}
	if errs := strings.Join(cfg.Validate(), "\n"); !strings.Contains(errs, "timezone: Europe/Roma is not an IANA time zone") {
		t.Errorf("errors: %s", errs)
	}
	cfg.Timezone, cfg.Backups.Timezone = "Europe/Rome", "Asia/Tokyo"
	applyDefaults(cfg)
	if cfg.Backups.Timezone != "Asia/Tokyo" || strings.Contains(strings.Join(cfg.Validate(), "\n"), "timezone") {
		t.Errorf("the backups keep their own zone: %q, %v", cfg.Backups.Timezone, cfg.Validate())
	}
}
