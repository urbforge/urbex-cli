package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/urbforge/urbex-cli/internal/provision"
)

func newValidateCmd() *cobra.Command {
	var manifestPath string
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check urbex.yaml, without credentials: for CI",
		Long: `Checks urbex.yaml as 'urbex plan' does, as far as the file alone tells:
the schema, and what it can't express, such as a service that uses one
with no healthcheck. Lists every error, and exits non-zero if there is
any.

It needs no credentials, no platform, no GitOps repo and no network, so a
project's CI can run it on every pull request. What depends on the
platform (its shares, Cloudflare) is still checked by 'urbex plan'.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
				return fmt.Errorf("%s not found", manifestPath)
			}
			return validateManifest(cmd.OutOrStdout(), manifestPath)
		},
	}
	cmd.Flags().StringVar(&manifestPath, "file", "urbex.yaml", "path to the app manifest")
	return cmd
}

func validateManifest(out io.Writer, manifestPath string) error {
	m, errs, err := provision.ValidateManifest(manifestPath)
	if err != nil {
		return fmt.Errorf("validating %s: %w", manifestPath, err)
	}
	if len(errs) > 0 {
		fmt.Fprintf(out, "%s failed validation (%d error(s)):\n", manifestPath, len(errs))
		for _, e := range errs {
			fmt.Fprintf(out, "  - %s\n", e)
		}
		return fmt.Errorf("%s failed validation", manifestPath)
	}
	fmt.Fprintf(out, "%s is valid.\n", manifestPath)
	if checks := provision.PlatformChecks(m); len(checks) > 0 {
		fmt.Fprintln(out, "Not checked here, but by 'urbex plan':")
		for _, c := range checks {
			fmt.Fprintf(out, "  - %s\n", c)
		}
	}
	return nil
}
