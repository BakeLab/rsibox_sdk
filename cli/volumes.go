package main

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/spf13/cobra"
)

const maxVolumeSizeGiB = 1_048_576

func parseVolumeSizeGiB(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid --size %q (expected e.g. 100, 100GiB, or 1TiB)", raw)
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid --size %q", raw)
	}
	switch strings.ToLower(strings.TrimSpace(s[i:])) {
	case "", "g", "gib":
	case "t", "tib":
		if n > maxVolumeSizeGiB/1024 {
			return 0, fmt.Errorf("--size %q exceeds maximum of %d GiB", raw, maxVolumeSizeGiB)
		}
		n *= 1024
	default:
		return 0, fmt.Errorf("unsupported unit in --size %q (use GiB or TiB)", raw)
	}
	if n > maxVolumeSizeGiB {
		return 0, fmt.Errorf("--size must be between 1 and %d GiB", maxVolumeSizeGiB)
	}
	return n, nil
}

func formatVolumeMode(readOnly bool) string {
	if readOnly {
		return "ro"
	}
	return "rw"
}

func printVolumeSummary(w io.Writer, vol rsibox.Volume) error {
	pairs := [][2]string{
		{"id", vol.ID},
		{"name", dash(derefStr(vol.Name))},
		{"size", fmt.Sprintf("%d GiB", vol.SizeGiB)},
		{"region", dash(derefStr(vol.Region))},
		{"mode", formatVolumeMode(vol.ReadOnly)},
		{"state", dash(vol.State)},
		{"created_at", formatUnixMs(vol.CreatedMs)},
	}
	if err := writeKeyValues(w, pairs); err != nil {
		return err
	}
	if len(vol.Attachments) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	rows := make([][]string, 0, len(vol.Attachments))
	for _, att := range vol.Attachments {
		rows = append(rows, []string{att.MountPath, formatVolumeMode(att.ReadOnly), formatUnixMs(att.AttachedMs)})
	}
	return writeTable(w, []string{"MOUNT_PATH", "MODE", "ATTACHED_AT"}, rows)
}

func volumesCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:     "volumes",
		Aliases: []string{"volume", "vol"},
		Short:   "Create, list, inspect, resize, and delete persistent regional volumes",
	}

	var listJSON bool
	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List persistent regional volumes",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListVolumes(cmd.Context(), a.project)
			if err != nil {
				return err
			}
			if listJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Items) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No volumes found")
				return err
			}
			rows := make([][]string, 0, len(res.Items))
			for _, v := range res.Items {
				mounts := make([]string, 0, len(v.Attachments))
				for _, att := range v.Attachments {
					mounts = append(mounts, att.MountPath)
				}
				rows = append(rows, []string{
					v.ID, dash(derefStr(v.Name)), fmt.Sprintf("%d GiB", v.SizeGiB),
					dash(derefStr(v.Region)), formatVolumeMode(v.ReadOnly), dash(v.State), dash(strings.Join(mounts, ",")),
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"ID", "NAME", "SIZE", "REGION", "MODE", "STATE", "MOUNTS"}, rows)
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output JSON")

	var createName, createSize, createRegion string
	var createReadOnly, createJSON bool
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a persistent regional volume",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			name := strings.TrimSpace(createName)
			if name == "" {
				return errors.New("--name is required")
			}
			sizeGiB, err := parseVolumeSizeGiB(createSize)
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			req := rsibox.CreateVolumeRequest{Name: name, SizeGiB: sizeGiB, Region: strings.TrimSpace(createRegion), Project: a.project}
			if createReadOnly {
				req.ReadOnly = rsibox.Ptr(true)
			}
			vol, err := c.CreateVolume(cmd.Context(), req)
			if err != nil {
				return err
			}
			if createJSON {
				return writeJSON(cmd.OutOrStdout(), vol)
			}
			return printVolumeSummary(cmd.OutOrStdout(), vol)
		},
	}
	createCmd.Flags().StringVar(&createName, "name", "", "Volume name (required)")
	createCmd.Flags().StringVar(&createSize, "size", "", "Volume size in GiB, e.g. 100, 100GiB, or 1TiB (required)")
	createCmd.Flags().StringVar(&createRegion, "region", "", "Target region (optional)")
	createCmd.Flags().BoolVar(&createReadOnly, "read-only", false, "Create volume in read-only mode")
	createCmd.Flags().BoolVar(&createJSON, "json", false, "Output JSON")
	_ = createCmd.MarkFlagRequired("name")
	_ = createCmd.MarkFlagRequired("size")

	var getJSON bool
	getCmd := &cobra.Command{
		Use:   "get <VOLUME_ID>",
		Short: "Inspect a persistent regional volume",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			vol, err := c.GetVolume(cmd.Context(), args[0], a.project)
			if err != nil {
				return err
			}
			if getJSON {
				return writeJSON(cmd.OutOrStdout(), vol)
			}
			return printVolumeSummary(cmd.OutOrStdout(), vol)
		},
	}
	getCmd.Flags().BoolVar(&getJSON, "json", false, "Output JSON")

	var resizeSize string
	var resizeJSON bool
	resizeCmd := &cobra.Command{
		Use:   "resize <VOLUME_ID>",
		Short: "Resize a persistent regional volume",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sizeGiB, err := parseVolumeSizeGiB(resizeSize)
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			vol, err := c.ResizeVolume(cmd.Context(), args[0], rsibox.ResizeVolumeRequest{
				SizeGiB: sizeGiB,
				Project: a.project,
			})
			if err != nil {
				return err
			}
			if resizeJSON {
				return writeJSON(cmd.OutOrStdout(), vol)
			}
			return printVolumeSummary(cmd.OutOrStdout(), vol)
		},
	}
	resizeCmd.Flags().StringVar(&resizeSize, "size", "", "New volume size in GiB, e.g. 200, 200GiB, or 1TiB (required)")
	resizeCmd.Flags().BoolVar(&resizeJSON, "json", false, "Output JSON")
	_ = resizeCmd.MarkFlagRequired("size")

	var deleteJSON bool
	deleteCmd := &cobra.Command{
		Use:     "delete <VOLUME_ID>",
		Aliases: []string{"rm"},
		Short:   "Delete an unattached persistent regional volume",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.DeleteVolume(cmd.Context(), args[0], a.project)
			if err != nil {
				return err
			}
			if deleteJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted volume %s\n", res.ID)
			return err
		},
	}
	deleteCmd.Flags().BoolVar(&deleteJSON, "json", false, "Output JSON")

	root.AddCommand(listCmd, createCmd, getCmd, resizeCmd, deleteCmd)
	return root
}
