package main

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/spf13/cobra"
)

const (
	minVolumeSizeGiB = 1
	maxVolumeSizeGiB = 1_048_576
)

var (
	volumeNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	volumeRegionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

func parseVolumeSizeGiB(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("--size is required (e.g. 100 or 100GiB)")
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid --size %q (expected positive integer GiB such as 100, 100GiB, or 1TiB)", raw)
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid --size %q (expected positive integer GiB between %d and %d)", raw, minVolumeSizeGiB, maxVolumeSizeGiB)
	}
	unit := strings.ToLower(strings.TrimSpace(s[i:]))
	var gib int
	switch unit {
	case "", "g", "gib":
		gib = n
	case "t", "tib":
		if n > maxVolumeSizeGiB/1024 {
			return 0, fmt.Errorf("--size %q exceeds maximum of %d GiB", raw, maxVolumeSizeGiB)
		}
		gib = n * 1024
	default:
		return 0, fmt.Errorf("unsupported unit %q in --size %q (expected integer GiB, GiB, or TiB)", unit, raw)
	}
	if gib < minVolumeSizeGiB || gib > maxVolumeSizeGiB {
		return 0, fmt.Errorf("--size must be between %d and %d GiB", minVolumeSizeGiB, maxVolumeSizeGiB)
	}
	return gib, nil
}

func formatVolumeMode(readOnly bool) string {
	if readOnly {
		return "ro"
	}
	return "rw"
}

func formatVolumeAttachments(atts []rsibox.VolumeAttachment) string {
	if len(atts) == 0 {
		return ""
	}
	ids := make([]string, 0, len(atts))
	for _, att := range atts {
		if att.SandboxID != "" {
			ids = append(ids, att.SandboxID)
		}
	}
	return strings.Join(ids, ",")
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
	if vol.UpdatedMs > 0 {
		pairs = append(pairs, [2]string{"updated_at", formatUnixMs(vol.UpdatedMs)})
	}
	if err := writeKeyValues(w, pairs); err != nil {
		return err
	}
	if len(vol.Attachments) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		rows := make([][]string, 0, len(vol.Attachments))
		for _, att := range vol.Attachments {
			rows = append(rows, []string{
				att.SandboxID,
				att.MountPath,
				formatVolumeMode(att.ReadOnly),
				formatUnixMs(att.AttachedMs),
			})
		}
		if err := writeTable(w, []string{"SANDBOX", "MOUNT_PATH", "MODE", "ATTACHED_AT"}, rows); err != nil {
			return err
		}
	}
	return nil
}

func volumesCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:     "volumes",
		Aliases: []string{"volume", "vol"},
		Short:   "Create, list, inspect, and delete persistent regional volumes",
	}

	var listJSON bool
	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List persistent regional volumes in the current project",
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
			out := cmd.OutOrStdout()
			if len(res.Items) == 0 {
				_, err := fmt.Fprintln(out, "No volumes found")
				return err
			}
			rows := make([][]string, 0, len(res.Items))
			for _, v := range res.Items {
				rows = append(rows, []string{
					v.ID,
					dash(derefStr(v.Name)),
					fmt.Sprintf("%d GiB", v.SizeGiB),
					dash(derefStr(v.Region)),
					formatVolumeMode(v.ReadOnly),
					dash(v.State),
					dash(formatVolumeAttachments(v.Attachments)),
				})
			}
			return writeTable(out, []string{"ID", "NAME", "SIZE", "REGION", "MODE", "STATE", "ATTACHED"}, rows)
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output volumes as JSON")

	var (
		createName     string
		createSize     string
		createRegion   string
		createReadOnly bool
		createJSON     bool
	)
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a persistent regional volume",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			name := strings.TrimSpace(createName)
			if name == "" {
				return errors.New("--name is required")
			}
			if !volumeNameRe.MatchString(name) {
				return fmt.Errorf("invalid --name %q (must start with alphanumeric and contain only letters, digits, ., _, - up to 63 chars)", createName)
			}
			sizeGiB, err := parseVolumeSizeGiB(createSize)
			if err != nil {
				return err
			}
			region := strings.TrimSpace(createRegion)
			if region != "" && !volumeRegionRe.MatchString(region) {
				return fmt.Errorf("invalid --region %q (expected lowercase letters, digits, and dashes up to 32 chars)", createRegion)
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			req := rsibox.CreateVolumeRequest{
				Name:    name,
				SizeGiB: sizeGiB,
				Region:  region,
				Project: a.project,
			}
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
	createCmd.Flags().BoolVar(&createJSON, "json", false, "Output volume as JSON")
	_ = createCmd.MarkFlagRequired("name")
	_ = createCmd.MarkFlagRequired("size")

	var getJSON bool
	getCmd := &cobra.Command{
		Use:   "get <VOLUME_ID>",
		Short: "Inspect a persistent regional volume and its attachments",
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
	getCmd.Flags().BoolVar(&getJSON, "json", false, "Output volume details as JSON")

	var deleteJSON bool
	deleteCmd := &cobra.Command{
		Use:     "delete <VOLUME_ID>",
		Aliases: []string{"rm", "remove"},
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
	deleteCmd.Flags().BoolVar(&deleteJSON, "json", false, "Output response as JSON")

	root.AddCommand(listCmd, createCmd, getCmd, deleteCmd)
	return root
}
