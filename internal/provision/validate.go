package provision

import (
	"fmt"
	"strings"

	"github.com/urbforge/urbex-cli/internal/manifest"
	"github.com/urbforge/urbex-cli/internal/platform"
)

// ManifestErrors are what is wrong with a manifest that passes the
// schema, as far as urbex.yaml alone tells: no credentials, platform or
// network. plan, apply and deploy refuse a manifest with any of them, and
// urbex validate lists them (urbforge/urbex-cli#231) - a new check of the
// manifest alone goes here, so that both have it.
func ManifestErrors(m *manifest.Manifest) []string {
	errs := nameErrors(m)
	if len(m.Services) == 0 {
		errs = append(errs, "it declares no services - nothing to provision (a project with a frontend alone is not supported yet)")
	}
	return append(errs, m.Unsupported()...)
}

func nameErrors(m *manifest.Manifest) []string {
	var errs []string
	if platform.ReservedLabel(m.Project) {
		errs = append(errs, fmt.Sprintf("project name %q is taken by a platform service's internal DNS name: rename the project", m.Project))
	}
	return errs
}

// ValidateManifest reads the manifest at path and lists everything wrong
// with it: the schema's errors and ManifestErrors. The manifest is nil if
// there are any.
func ValidateManifest(path string) (*manifest.Manifest, []string, error) {
	m, result, err := manifest.LoadTyped(path)
	if err != nil {
		return nil, nil, err
	}
	errs := result.Errors
	if m != nil {
		errs = ManifestErrors(m)
	} else if m = manifest.LoadInvalid(path); m != nil {
		// Against the schema, but readable: the rest in the same run too.
		errs = append(append(errs, nameErrors(m)...), m.Unsupported()...)
	}
	if len(errs) > 0 {
		return nil, errs, nil
	}
	return m, nil, nil
}

// PlatformChecks are the parts of the manifest that only plan can check,
// since what they need is in urbex.platform.yaml.
func PlatformChecks(m *manifest.Manifest) []string {
	var shares, vms, out []string
	for _, svc := range m.Services {
		for _, v := range svc.Shares() {
			shares = append(shares, v.Share)
		}
		if svc.IsVM() {
			vms = append(vms, svc.Name)
		}
	}
	if len(shares) > 0 {
		out = append(out, "that the platform has the shares it mounts ("+strings.Join(shares, ", ")+")")
	}
	if m.Frontend != nil && m.Frontend.Type == "web" {
		out = append(out, "that the platform has Cloudflare, for the web frontend")
	}
	if len(vms) > 0 {
		out = append(out, "that the platform has an image for the VMs ("+strings.Join(vms, ", ")+")")
	}
	return out
}
