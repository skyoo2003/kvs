package app

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/skyoo2003/kvs/internal/cluster"
	"github.com/skyoo2003/kvs/internal/server"
)

func newRecoverCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recover",
		Short: "Make a new cluster out of one data directory, after the majority was lost for good",
		Long: "Make a new cluster of one node out of the data directory of a stopped cluster node, after the " +
			"majority was lost for good.\nWithout --yes it only says what the directory holds and what would happen.",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := resolveServeConfig(cmd.Flags())
			if cfg.DataDir == "" || cfg.RaftAddr == "" || cfg.NodeID == "" {
				return errors.New("recover needs --data-dir, --raft-addr and --node-id")
			}

			store, err := server.OpenStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.Close() }()

			confirmed, err := cmd.Flags().GetBool("yes")
			if err != nil {
				return err
			}

			return cluster.Recover(cluster.Config{
				NodeID: cfg.NodeID, RaftAddr: cfg.RaftAddr, DataDir: cfg.DataDir, LogOutput: cmd.ErrOrStderr(),
			}, store, confirmed, cmd.OutOrStdout())
		},
	}

	cmd.Flags().String("data-dir", "", "directory of the node to recover from")
	cmd.Flags().String("raft-addr", "", "address the other cluster nodes will reach this one on")
	cmd.Flags().String("node-id", "", "identity this node had in the cluster (default --resp-addr of serve)")
	cmd.Flags().Bool("yes", false, "do it; without this nothing is changed")

	return cmd
}
