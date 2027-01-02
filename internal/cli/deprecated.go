package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

// deprecation is a command that another one replaces in a later release
// (ADR-0038). Until then it is the one to use, and works as before.
//
// It isn't cobra's Deprecated field, which takes the command out of
// 'urbex --help'.
type deprecation struct {
	command     string // as typed: "urbex bootstrap"
	replacement string // what replaces it
	from        string // the version that has the replacement
}

var (
	bootstrapDeprecation = deprecation{command: "urbex bootstrap", replacement: "urbex apply", from: "1.1"}
	teardownDeprecation  = deprecation{command: "urbex teardown", replacement: "urbex destroy --platform", from: "1.1"}
)

func (d deprecation) String() string {
	return fmt.Sprintf("'%s' is deprecated: '%s' will replace it in urbex %s.\nUntil then, keep using '%s'.", d.command, d.replacement, d.from, d.command)
}

// warn prints the notice on standard error. Call it before
// eventsFlag.begin, which sends standard error to the log file.
func (d deprecation) warn(cmd *cobra.Command) {
	fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s\n", d)
}

// help is long, a command's --help text, with the notice first.
func (d deprecation) help(long string) string {
	return d.String() + "\n\n" + long
}
