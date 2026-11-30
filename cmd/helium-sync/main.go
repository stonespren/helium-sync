package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// version is set at build time via -ldflags "-X main.version=<ver>".
// Falls back to "dev" for local builds.
var version = "dev"

func main() {
	rootCmd := &cobra.Command{
		Use:   "helium-sync",
		Short: "Back up and synchronize Helium browser profile data",
		Long: `helium-sync backs up and synchronizes selected Helium browser profile
data to S3 or any rclone remote. It reads a running browser's profile from a
ZFS snapshot, keeps restorable backups, and runs from a systemd timer.`,
		Version: version,
	}

	var enableSync bool
	var disableSync bool
	rootCmd.PersistentFlags().BoolVar(&enableSync, "enable", false, "Enable automatic syncing")
	rootCmd.PersistentFlags().BoolVar(&disableSync, "disable", false, "Disable automatic syncing")

	rootCmd.RunE = func(cmd *cobra.Command, args []string) error {
		if enableSync {
			return runEnable()
		}
		if disableSync {
			return runDisable()
		}
		return cmd.Help()
	}

	rootCmd.AddCommand(
		newSyncCmd(),
		newRestoreCmd(),
		newConfigCmd(),
		newLogsCmd(),
		newStatusCmd(),
		newBackupsCmd(),
		newPruneCmd(),
		newSetupCmd(),
	)

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func exitError(msg string, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s: %v\n", msg, err)
	} else {
		fmt.Fprintf(os.Stderr, "Error: %s\n", msg)
	}
	os.Exit(1)
}
