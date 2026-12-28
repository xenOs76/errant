package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
	"github.com/xenos76/errant/internal/config"
)

const activeTopologyRelPath = ".errant/active_topology"

func activeTopologyFilePath(projectDir string) string {
	return filepath.Join(projectDir, activeTopologyRelPath)
}

func readActiveTopology(projectDir string) string {
	data, err := os.ReadFile(activeTopologyFilePath(projectDir))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}

func writeActiveTopology(projectDir, topology string) error {
	target := activeTopologyFilePath(projectDir)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("creating .errant directory: %w", err)
	}

	if err := os.WriteFile(target, []byte(topology+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing active topology %q: %w", topology, err)
	}

	return nil
}

func clearActiveTopology(projectDir string) error {
	err := os.Remove(activeTopologyFilePath(projectDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing active topology file: %w", err)
	}

	return nil
}

func resolveEffectiveTopology(projectDir string, cfg *config.Config) string {
	if topologyName != "" {
		return topologyName
	}

	if envTopo := strings.TrimSpace(os.Getenv("ERRANT_TOPOLOGY")); envTopo != "" {
		return envTopo
	}

	if active := readActiveTopology(projectDir); active != "" {
		if _, ok := cfg.Topologies[active]; ok {
			return active
		}
	}

	return ""
}

func newTopologyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "topology",
		Short: "Show or switch the active cluster topology",
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := config.FindConfigFile(configFile)
			if err != nil {
				return err
			}

			cfg, err := config.LoadFile(path)
			if err != nil {
				return err
			}

			projectDir := filepath.Dir(path)
			active := readActiveTopology(projectDir)
			printTopologyList(cmd.OutOrStdout(), cfg, active)

			return nil
		},
	}

	cmd.AddCommand(newTopologyUseCmd())

	return cmd
}

func printTopologyList(out interface{ Write([]byte) (int, error) }, cfg *config.Config, active string) {
	names := make([]string, 0, len(cfg.Topologies))
	for name := range cfg.Topologies {
		names = append(names, name)
	}

	slices.Sort(names)

	if active != "" {
		styled := lipgloss.NewStyle().Foreground(colorCyan).Bold(true).Render(active)
		fmt.Fprintf(out, "Active topology: %s\n\n", styled)
	} else {
		fmt.Fprintln(out, "Active topology: (none deployed)")
		fmt.Fprintln(out)
	}

	fmt.Fprintln(out, "Available topologies:")

	for _, name := range names {
		marker := "  "
		if name == active {
			marker = "* "
		}

		if desc := cfg.Topologies[name].Description; desc != "" {
			fmt.Fprintf(out, "  %s%-16s %s\n", marker, name, desc)
		} else {
			fmt.Fprintf(out, "  %s%s\n", marker, name)
		}
	}
}

func newTopologyUseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "use <topology>",
		Short: "Set the active topology stored in .errant/active_topology",
		Args:  cobra.ExactArgs(1),
		ValidArgsFunction: func(
			cmd *cobra.Command, args []string, toComplete string,
		) ([]string, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}

			return completeTopologies(cmd, args, toComplete)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]

			path, err := config.FindConfigFile(configFile)
			if err != nil {
				return err
			}

			cfg, err := config.LoadFile(path)
			if err != nil {
				return err
			}

			if _, ok := cfg.Topologies[target]; !ok {
				return fmt.Errorf("topology %q not found in %s", target, path)
			}

			if err := writeActiveTopology(filepath.Dir(path), target); err != nil {
				return err
			}

			msg := fmt.Sprintf("Active topology set to %q", target)
			fmt.Fprintln(cmd.OutOrStdout(), formatStep("Errant", msg))

			return nil
		},
	}
}
