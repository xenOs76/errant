// Package cli implements the errant Cobra command tree and user-facing subcommands.
package cli

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/xenos76/errant/internal/config"
	"github.com/xenos76/errant/internal/provisioner"
	"github.com/xenos76/errant/internal/pulumi"
	"github.com/xenos76/errant/internal/snapshot"
)

// EngineRunner defines the hypervisor execution engine interface.
type EngineRunner interface {
	Apply(ctx context.Context, cluster *config.ResolvedCluster) error
	Destroy(ctx context.Context, cluster *config.ResolvedCluster) error
	Halt(ctx context.Context, cluster *config.ResolvedCluster) error
	Start(ctx context.Context, cluster *config.ResolvedCluster) error
	GetDomainStatus(ctx context.Context, domainName string) string
}

// Version is the build version, overridden at link time via -ldflags.
var Version = "dev"

var (
	configFile   string
	topologyName string
	plainOutput  bool

	runnerFactory = func(workDir, projectName string) EngineRunner {
		return pulumi.NewRunner(workDir, projectName)
	}
	snapshotManagerFactory = func() snapshot.Manager {
		return snapshot.NewLibvirtManager()
	}
	execSSHCommand         = exec.Command
	provisionClusterFunc   = provisioner.ProvisionCluster
	provisionStepFunc      = provisioner.ProvisionStep
	waitForSSHFunc         = provisioner.WaitForSSH
	mountSyncedFoldersFunc = provisioner.MountSyncedFolders
)

// NewRootCmd constructs the primary errant command line interface.
func NewRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:     "errant",
		Version: Version,
		Short:   "Errant: a wandering, Linux-native successor to Vagrant for shapeshifting virtualized architectures",
		Long: `Errant is a lightweight, declarative local virtual machine orchestrator
designed as a modern alternative to HashiCorp Vagrant. It leverages Pulumi, Libvirt/KVM,
and Cloud-Init for fast, reproducible multi-node topologies.`,
	}

	rootCmd.PersistentFlags().StringVarP(
		&configFile, "config", "c", "", "Path to Errantfile.yaml",
	)
	rootCmd.PersistentFlags().StringVarP(
		&topologyName, "topology", "t", "", "Target cluster topology (e.g. standard, ha)",
	)
	rootCmd.PersistentFlags().BoolVar(
		&plainOutput, "plain", false, "Disable interactive TUI and print plain sequential output",
	)
	_ = rootCmd.RegisterFlagCompletionFunc("topology", completeTopologies)

	rootCmd.AddCommand(newInitCmd())
	rootCmd.AddCommand(newUpCmd())
	rootCmd.AddCommand(newStatusCmd())
	rootCmd.AddCommand(newSSHCmd())
	rootCmd.AddCommand(newProvisionCmd())
	rootCmd.AddCommand(newHaltCmd())
	rootCmd.AddCommand(newDestroyCmd())
	rootCmd.AddCommand(newSSHConfigCmd())
	rootCmd.AddCommand(newInventoryCmd())
	rootCmd.AddCommand(newValidateCmd())
	rootCmd.AddCommand(newImageCmd())
	rootCmd.AddCommand(newStepsCmd())
	rootCmd.AddCommand(newTopologyCmd())
	rootCmd.AddCommand(newVersionCmd())
	rootCmd.AddCommand(newManCmd())

	return rootCmd
}

// Execute runs the root CLI command.
func Execute() error {
	return NewRootCmd().Execute()
}

func loadResolvedCluster() (*config.ResolvedCluster, string, error) {
	path, err := config.FindConfigFile(configFile)
	if err != nil {
		return nil, "", err
	}

	cfg, err := config.LoadFile(path)
	if err != nil {
		return nil, "", err
	}

	projectDir := filepath.Dir(path)
	effectiveTopo := resolveEffectiveTopology(projectDir, cfg)

	cluster, err := cfg.ResolveCluster(effectiveTopo)
	if err != nil {
		return nil, "", err
	}

	cluster.ProjectDir = projectDir

	return cluster, path, nil
}

func completeTopologies(
	_ *cobra.Command, _ []string, toComplete string,
) ([]string, cobra.ShellCompDirective) {
	path, err := config.FindConfigFile(configFile)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	cfg, err := config.LoadFile(path)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	names := make([]string, 0, len(cfg.Topologies))
	for name := range cfg.Topologies {
		if strings.HasPrefix(name, toComplete) {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	completions := make([]string, 0, len(names))
	for _, name := range names {
		if desc := cfg.Topologies[name].Description; desc != "" {
			completions = append(completions, name+"\t"+desc)
		} else {
			completions = append(completions, name)
		}
	}

	return completions, cobra.ShellCompDirectiveNoFileComp
}
