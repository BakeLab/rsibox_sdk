package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/spf13/cobra"
)

func printSnapshotSummary(w io.Writer, snap rsibox.Snapshot) error {
	size := "-"
	if snap.SizeBytes > 0 || snap.State == "ready" {
		size = formatBytes(snap.SizeBytes)
	}
	disk := "-"
	if snap.VirtualDiskMB > 0 {
		disk = formatMiB(snap.VirtualDiskMB)
	}
	pairs := [][2]string{
		{"id", snap.ID},
		{"name", dash(snap.Name)},
		{"state", dash(snap.State)},
		{"size", size},
		{"billed_gib", fmt.Sprintf("%d GiB", snap.BilledGiB)},
		{"virtual_disk", disk},
		{"arch", dash(snap.Arch)},
	}
	if snap.GPUVendor != nil && *snap.GPUVendor != "" {
		pairs = append(pairs, [2]string{"gpu_vendor", *snap.GPUVendor})
	}
	if snap.GPUModel != nil && *snap.GPUModel != "" {
		pairs = append(pairs, [2]string{"gpu_model", *snap.GPUModel})
	}
	pairs = append(pairs,
		[2]string{"source_box_id", dash(derefStr(snap.SourceBoxID))},
		[2]string{"region", dash(derefStr(snap.Region))},
		[2]string{"created_at", formatUnixMs(snap.CreatedAt)},
	)
	if snap.ReadyAt != nil && *snap.ReadyAt > 0 {
		pairs = append(pairs, [2]string{"ready_at", formatUnixMs(*snap.ReadyAt)})
	}
	return writeKeyValues(w, pairs)
}

func snapshotsCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:     "snapshots",
		Aliases: []string{"snapshot", "snap"},
		Short:   "List, inspect, and delete sandbox snapshots",
	}

	var listJSON bool
	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List sandbox snapshots",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListSnapshots(cmd.Context(), &rsibox.SnapshotOptions{Project: a.project})
			if err != nil {
				return err
			}
			if listJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Items) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No snapshots found")
				return err
			}
			rows := make([][]string, 0, len(res.Items))
			for _, s := range res.Items {
				size := "-"
				if s.SizeBytes > 0 || s.State == "ready" {
					size = formatBytes(s.SizeBytes)
				}
				disk := "-"
				if s.VirtualDiskMB > 0 {
					disk = formatMiB(s.VirtualDiskMB)
				}
				rows = append(rows, []string{
					s.ID,
					dash(s.Name),
					dash(s.State),
					size,
					disk,
					dash(s.Arch),
					dash(derefStr(s.Region)),
					dash(derefStr(s.SourceBoxID)),
					formatUnixMs(s.CreatedAt),
				})
			}
			return writeTable(
				cmd.OutOrStdout(),
				[]string{"ID", "NAME", "STATE", "SIZE", "DISK", "ARCH", "REGION", "SOURCE_BOX", "CREATED_AT"},
				rows,
			)
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output JSON")

	var getJSON bool
	getCmd := &cobra.Command{
		Use:   "get <SNAPSHOT_ID>",
		Short: "Inspect a sandbox snapshot",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			snap, err := c.GetSnapshot(cmd.Context(), args[0], &rsibox.SnapshotOptions{Project: a.project})
			if err != nil {
				return err
			}
			if getJSON {
				return writeJSON(cmd.OutOrStdout(), snap)
			}
			return printSnapshotSummary(cmd.OutOrStdout(), snap)
		},
	}
	getCmd.Flags().BoolVar(&getJSON, "json", false, "Output JSON")

	var deleteYes, deleteJSON bool
	deleteCmd := &cobra.Command{
		Use:     "delete <SNAPSHOT_ID>",
		Aliases: []string{"rm"},
		Short:   "Delete a sandbox snapshot",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			snapID := args[0]
			if !deleteYes {
				if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Delete snapshot %s? [y/N]: ", snapID); err != nil {
					return err
				}
				line, eof, err := readPromptLine(bufio.NewReader(cmd.InOrStdin()))
				if err != nil {
					return err
				}
				answer := strings.ToLower(strings.TrimSpace(line))
				if eof || (answer != "y" && answer != "yes") {
					return errors.New("snapshot deletion cancelled")
				}
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.DeleteSnapshot(cmd.Context(), snapID, &rsibox.SnapshotOptions{Project: a.project})
			if err != nil {
				return err
			}
			if deleteJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted snapshot %s\n", res.ID)
			return err
		},
	}
	deleteCmd.Flags().BoolVarP(&deleteYes, "yes", "y", false, "Skip deletion confirmation prompt")
	deleteCmd.Flags().BoolVar(&deleteJSON, "json", false, "Output JSON")

	root.AddCommand(listCmd, getCmd, deleteCmd)
	return root
}

func boxSnapshotCmd(a *app) *cobra.Command {
	var (
		name   string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "snapshot <BOX> [NAME]",
		Short: "Create a snapshot from a stopped sandbox",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			boxID := args[0]
			hasFlagName := cmd.Flags().Changed("name")
			if len(args) == 2 && hasFlagName {
				return errors.New("cannot specify snapshot name both as a positional argument and via --name")
			}
			snapName := name
			if len(args) == 2 {
				snapName = args[1]
			}
			snapName = strings.TrimSpace(snapName)
			if snapName == "" {
				return errors.New("snapshot name is required (pass --name <NAME> or a positional argument)")
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			snap, err := c.CreateBoxSnapshot(cmd.Context(), boxID, rsibox.CreateSnapshotRequest{Name: snapName})
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), snap)
			}
			return printSnapshotSummary(cmd.OutOrStdout(), snap)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Snapshot name")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output snapshot record as JSON")
	return cmd
}
