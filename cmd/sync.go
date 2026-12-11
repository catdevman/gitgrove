package cmd

import (
	"fmt"
	"os"

	"github.com/catdevman/gitgrove/internal/grove"
	"github.com/spf13/cobra"
)

var syncCmd = &cobra.Command{
	Use:   "sync [grove]",
	Short: "Sync worktrees and plain directories to match the config",
	Long: `Sync reconciles the filesystem with the config: it clones remote repos on
first use, creates missing worktrees, fixes branch drift, and creates or
retargets plain directories.

If a grove name is provided, only that grove is synced. Otherwise all groves
are synced.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cacheDir, err := cfg.EffectiveCacheDir()
		if err != nil {
			return err
		}

		if len(args) == 1 {
			name := args[0]
			g, exists := cfg.Groves[name]
			if !exists {
				return fmt.Errorf("grove %q not found", name)
			}
			fmt.Printf("syncing grove %q\n", name)
			return grove.Sync(name, g, cacheDir, os.Stdout)
		}

		if len(cfg.Groves) == 0 {
			fmt.Println("no groves configured")
			return nil
		}
		for _, name := range groveNames() {
			fmt.Printf("syncing grove %q\n", name)
			if err := grove.Sync(name, cfg.Groves[name], cacheDir, os.Stdout); err != nil {
				return err
			}
		}
		return nil
	},
}
