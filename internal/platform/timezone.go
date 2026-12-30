package platform

import (
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata" // the zones' names, also where the system has none
)

// ValidTimezone reports whether name is an IANA time zone, such as
// Europe/Rome.
func ValidTimezone(name string) bool {
	if name == "" || name == "Local" {
		return false
	}
	_, err := time.LoadLocation(name)
	return err == nil
}

// IsUTC reports whether the zone called name is UTC; "", no zone set,
// is.
func IsUTC(name string) bool {
	switch strings.TrimPrefix(name, "Etc/") {
	case "", "UTC", "UCT", "Universal", "Zulu", "GMT", "Greenwich", "GMT0", "GMT+0", "GMT-0":
		return true
	}
	return false
}

// localTimezone is LocalTimezone; tests replace it.
var localTimezone = func() string {
	return detectTimezone(os.Getenv("TZ"), "/etc/timezone", "/etc/localtime")
}

// LocalTimezone is the IANA name of this machine's time zone, to propose
// for the platform; "" if it can't tell, and for UTC, which is what a
// container has (urbex-op's) whatever the zone of its machine.
func LocalTimezone() string { return localTimezone() }

func detectTimezone(tz, timezoneFile, localtime string) string {
	usable := func(name string) bool { return ValidTimezone(name) && !IsUTC(name) }
	if tz != "" {
		if tz = strings.TrimPrefix(tz, ":"); usable(tz) {
			return tz
		}
		return ""
	}
	// The link first: Debian's /etc/timezone can be left behind.
	if target, err := filepath.EvalSymlinks(localtime); err == nil {
		if _, name, ok := strings.Cut(filepath.ToSlash(target), "zoneinfo/"); ok {
			if usable(name) {
				return name
			}
			return ""
		}
	}
	if data, err := os.ReadFile(timezoneFile); err == nil {
		if name := strings.TrimSpace(string(data)); usable(name) {
			return name
		}
	}
	return ""
}

// TimezoneLines is the timezone setting of a new urbex.platform.yaml:
// this machine's zone, or a commented example.
func TimezoneLines() string {
	if tz := LocalTimezone(); tz != "" {
		return "# The time zone of the projects' services (TZ), of the backups' schedule and of\n" +
			"# Grafana and Komodo: this machine's; without it, UTC.\n" +
			"timezone: " + tz + "\n"
	}
	return "# The time zone of the projects' services (TZ), of the backups' schedule and of\n" +
		"# Grafana and Komodo: an IANA name; without it, UTC.\n" +
		"# timezone: Europe/Rome\n"
}
