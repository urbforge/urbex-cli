// Package cli wires up the urbex command tree.
package cli

import (
	"github.com/spf13/cobra"

	"github.com/urbforge/urbex-cli/internal/version"
)

// Execute runs the urbex root command.
func Execute() error {
	return newRootCmd().Execute()
}

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "urbex",
		Short: "Urbex automates infrastructure for personal apps",
		Long: `Urbex automates the infrastructure needed to build, deploy, and publish
personal apps to staging and production on your own Proxmox server.

See https://github.com/urbforge/urbex for architecture and design decisions.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		// --version: the same line as urbex version.
		Version: version.Get().String(),
	}
	root.SetVersionTemplate("{{.Version}}\n")

	root.AddCommand(newInitCmd())
	root.AddCommand(newValidateCmd())
	root.AddCommand(newBootstrapCmd())
	root.AddCommand(newPlanCmd())
	root.AddCommand(newApplyCmd())
	root.AddCommand(newReleaseCmd())
	root.AddCommand(newDeployCmd())
	root.AddCommand(newPromoteCmd())
	root.AddCommand(newSecretCmd())
	root.AddCommand(newStatusCmd())
	root.AddCommand(newDestroyCmd())
	root.AddCommand(newTeardownCmd())
	root.AddCommand(newRestoreCmd())
	root.AddCommand(newUsersCmd())
	root.AddCommand(newDoctorCmd())
	root.AddCommand(newDiscoverCmd())
	root.AddCommand(newUpdatesCmd())
	root.AddCommand(newVersionCmd())

	return root
}
