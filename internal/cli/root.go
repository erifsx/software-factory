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
	root.PersistentFlags().String("host", "", "GitHub host, e.g. github.com or ghes.example.com[:port] (default: $GH_HOST, $GITHUB_SERVER_URL, the origin remote's host, else github.com)")
	root.SetOut(out)
	root.SetErr(out)
	root.AddCommand(newVersionCmd())
	root.AddCommand(newFrameCmd())
	root.AddCommand(newKeysCmd())
	root.AddCommand(newInitCmd())
	root.AddCommand(newDoctorCmd())
	root.AddCommand(newTaskCmd())
	return root
}
