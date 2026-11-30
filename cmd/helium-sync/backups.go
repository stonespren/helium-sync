package main

import (
	"context"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/stonespren/helium-sync/internal/config"
	hsync "github.com/stonespren/helium-sync/internal/sync"
)

func newBackupsCmd() *cobra.Command {
	var profileName string
	cmd := &cobra.Command{
		Use:   "backups",
		Short: "List restorable backups",
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, err := openEngine()
			if err != nil {
				return err
			}
			ctx := context.Background()
			names := []string{profileName}
			if profileName == "" {
				if names, err = eng.GetRemoteProfiles(ctx); err != nil {
					return err
				}
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "PROFILE\tBACKUP\tLOCAL TIME\tFILES")
			for _, n := range names {
				backups, err := eng.Backups(ctx, n)
				if err != nil {
					return fmt.Errorf("listing backups of %s: %w", n, err)
				}
				for _, b := range backups {
					fmt.Fprintf(w, "%s\t%s\t%s\t%d\n", n, b.Stamp, b.Time.Local().Format(time.DateTime), b.Files)
				}
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&profileName, "profile", "", "Only list this profile")
	return cmd
}

func newPruneCmd() *cobra.Command {
	var profileName string
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove backups outside the retention policy",
		Long: `Remove backups outside keep_last / keep_daily, then delete stored files that no
remaining backup references. Sync also does this at most once a day.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, err := openEngine()
			if err != nil {
				return err
			}
			lock, err := hsync.AcquireLock()
			if err != nil {
				return err
			}
			defer hsync.ReleaseLock(lock)
			ctx := context.Background()
			names := []string{profileName}
			if profileName == "" {
				if names, err = eng.GetRemoteProfiles(ctx); err != nil {
					return err
				}
			}
			for _, n := range names {
				res, err := eng.Prune(ctx, n)
				if err != nil {
					return fmt.Errorf("pruning %s: %w", n, err)
				}
				fmt.Printf("%s: removed %d backups and %d stored files\n", n, res.Manifests, res.Objects)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&profileName, "profile", "", "Only prune this profile")
	return cmd
}

func openEngine() (*hsync.Engine, error) {
	if err := hsync.Init(false); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to initialize logging: %v\n", err)
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w (run setup.sh first)", err)
	}
	return hsync.NewEngine(cfg)
}
