package cli

import (
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/cobra/doc"
)

func newManCmd() *cobra.Command {
	dest := "."

	cmd := &cobra.Command{
		Use:    "man",
		Short:  "Generate man pages",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			now := time.Now()
			name := cmd.Root().Name()
			header := &doc.GenManHeader{
				Title:   strings.ToUpper(name),
				Section: "1",
				Date:    &now,
				Source:  name,
			}

			return doc.GenManTree(cmd.Root(), header, dest)
		},
	}

	cmd.Flags().StringVar(&dest, "dest-dir", ".", "Destination directory for man pages")

	return cmd
}
