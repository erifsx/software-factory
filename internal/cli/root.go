// Package cli defines the factory command-line interface.
package cli

import (
	"io"

	"github.com/spf13/cobra"
)

// NewRoot builds the root factory command writing to out.
func NewRoot(out io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:           "factory",
		Short:         "AI software factory",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(out)
	root.SetErr(out)
	root.AddCommand(newVersionCmd())
	root.AddCommand(newFrameCmd())
	root.AddCommand(newKeysCmd())
	root.AddCommand(newInitCmd())
	root.AddCommand(newDoctorCmd())
	return root
}
