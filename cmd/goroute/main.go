package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var Version = "0.7.0"

// BuildCommit is the short git commit this binary was built from, stamped at
// build time via -ldflags "-X main.BuildCommit=<short-sha>" (see Makefile,
// Dockerfile and .goreleaser.yaml, which derive it from git). Builds made
// without that flag keep the "dev" fallback.
var BuildCommit = "dev"

func NewRootCmd(version string) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "goroute",
		Short: "GoRoute: Ultra-efficient LLM gateway and multi-provider router",
		Long: `GoRoute is a high-performance, resource-efficient AI proxy (< 15MB RAM) 
providing multi-account rotation, OAuth PKCE flows, and automatic fallback cascades.`,
		Version: version,
	}

	rootCmd.AddCommand(
		NewServeCmd(),
		NewAuthCmd(),
		NewStatusCmd(),
		NewProviderCmd(),
		NewComboCmd(),
		NewModelsCmd(),
		NewCatalogCmd(),
		NewSetupCmd(),
		NewLaunchCmd(),
		NewRunCmd(),
		NewAutostartCmd(),
		NewDoctorCmd(),
		NewChatCmd(),
		NewLogsCmd(),
		NewReloadCmd(),
		NewKeysCmd(),
		NewWebCmd(),
		NewSyncCmd(),
	)
	return rootCmd
}

func main() {
	cmd := NewRootCmd(Version)
	if err := cmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
