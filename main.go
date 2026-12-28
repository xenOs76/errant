// Errant is the CLI entry point for declarative Libvirt/KVM virtual machine lifecycle management.
package main

import (
	"fmt"
	"os"

	"github.com/xenos76/errant/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
