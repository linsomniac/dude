package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/jafo/dude/internal/version"
)

func main() {
	rootCmd := &cobra.Command{
		Use:   "dude [flags] [path...]",
		Short: "Fast parallel disk usage",
		Long:  "dude is a multithreaded du-like tool. See SPEC.md for the design.",
		// AIDEV-NOTE: Phase 0 is scaffold only — the command body is a stub.
		// Phase 1 wires CLI → walker → reducer → renderer.
		RunE: func(cmd *cobra.Command, args []string) error {
			return fmt.Errorf("not implemented yet — Phase 0 scaffold only")
		},
		SilenceUsage:  true,
		SilenceErrors: false,
	}

	rootCmd.Version = version.Version
	rootCmd.SetVersionTemplate("dude {{.Version}}\n")

	// Keep the Phase 0 CLI surface minimal: no auto-generated `completion` subcmd.
	rootCmd.CompletionOptions.DisableDefaultCmd = true

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
