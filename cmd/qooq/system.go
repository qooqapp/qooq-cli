package main

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

func systemCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "system", Short: "Daemon health and version"}

	cmd.AddCommand(&cobra.Command{
		Use:   "health",
		Short: "Check daemon health",
		RunE: func(cmd *cobra.Command, _ []string) error {
			h, err := newClient().Health(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Printf("status:  %s\nruntime: %s\n", h.Status, h.Runtime)
			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Show daemon version",
		RunE: func(cmd *cobra.Command, _ []string) error {
			v, err := newClient().Version(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Printf("version:     %s\nruntime:     %s\napi_version: %s\n", v.Version, v.Runtime, v.APIVersion)
			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "backup <output-file|->",
		Short: "Write a consistent snapshot of the daemon datastore to a file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// 0600: the snapshot may contain sensitive data; don't leave it world-readable.
			// Written beside the target and renamed into place: a failed backup
			// leaves no partial file and does not clobber an earlier one.
			stream, err := writeBackupOutput(args[0], cmd.OutOrStdout(), func(w io.Writer) error {
				return newClient().Backup(cmd.Context(), w)
			})
			if err != nil {
				return err
			}
			if !stream {
				fmt.Fprintf(cmd.OutOrStdout(), "backup written to %s\n", args[0])
			}
			return nil
		},
	})

	return cmd
}
