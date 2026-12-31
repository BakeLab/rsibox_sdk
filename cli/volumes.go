package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

func formatBytes(b int64) string {
	if b < 0 {
		return "-"
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
		tib = 1024 * gib
	)
	switch {
	case b >= tib:
		return fmt.Sprintf("%.1f TiB", float64(b)/float64(tib))
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatOptBytes(b *int64) string {
	if b == nil {
		return "-"
	}
	return formatBytes(*b)
}

func printVolumeSummary(w io.Writer, vol rsibox.Volume) error {
	pairs := [][2]string{
		{"id", vol.ID},
		{"name", dash(derefStr(vol.Name))},
	}
	if vol.Kind != "" {
		pairs = append(pairs, [2]string{"kind", vol.Kind})
	}
	pairs = append(pairs, [2]string{"size", fmt.Sprintf("%d GiB", vol.SizeGiB)})
	if vol.UsedBytes != nil {
		pairs = append(pairs, [2]string{"used", formatBytes(*vol.UsedBytes)})
	}
	if vol.AvailableBytes != nil {
		pairs = append(pairs, [2]string{"available", formatBytes(*vol.AvailableBytes)})
	}
	pairs = append(pairs,
		[2]string{"region", dash(derefStr(vol.Region))},
		[2]string{"mode", formatVolumeMode(vol.ReadOnly)},
		[2]string{"state", dash(vol.State)},
		[2]string{"created_at", formatUnixMs(vol.CreatedMs)},
	)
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
		Short:   "Create, list, inspect, resize, delete, and browse persistent regional volumes",
	}

	var listJSON bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List persistent regional volumes",
		Args:  cobra.NoArgs,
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
					v.ID, dash(derefStr(v.Name)), dash(v.Kind), fmt.Sprintf("%d GiB", v.SizeGiB),
					formatOptBytes(v.UsedBytes), dash(derefStr(v.Region)), formatVolumeMode(v.ReadOnly),
					dash(v.State), dash(strings.Join(mounts, ",")),
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"ID", "NAME", "KIND", "SIZE", "USED", "REGION", "MODE", "STATE", "MOUNTS"}, rows)
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output JSON")

	var createName, createSize, createRegion string
	var createReadOnly, createProjectDrive, createJSON bool
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a persistent regional volume",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			name := strings.TrimSpace(createName)
			if name == "" {
				if createProjectDrive {
					name = "project-drive"
				} else {
					return errors.New("--name is required")
				}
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
			if createProjectDrive {
				req.Kind = "project_drive"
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
	createCmd.Flags().StringVar(&createName, "name", "", "Volume name (defaults to \"project-drive\" with --project-drive)")
	createCmd.Flags().StringVar(&createSize, "size", "", "Volume size in GiB, e.g. 100, 100GiB, or 1TiB (required)")
	createCmd.Flags().StringVar(&createRegion, "region", "", "Target region (optional)")
	createCmd.Flags().BoolVar(&createProjectDrive, "project-drive", false, "Create a shared project drive volume (kind=project_drive)")
	createCmd.Flags().BoolVar(&createReadOnly, "read-only", false, "Create volume in read-only mode")
	createCmd.Flags().BoolVar(&createJSON, "json", false, "Output JSON")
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
		Use:   "delete <VOLUME_ID>",
		Short: "Delete an unattached persistent regional volume",
		Args:  cobra.ExactArgs(1),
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

	var lsJSON bool
	lsCmd := &cobra.Command{
		Use:   "ls <VOLUME_ID> [PATH]",
		Short: "List files in a persistent volume",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			relPath := ""
			if len(args) == 2 {
				relPath = args[1]
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListVolumeFiles(cmd.Context(), args[0], relPath)
			if err != nil {
				return err
			}
			if lsJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Items) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No files found")
				return err
			}
			rows := make([][]string, 0, len(res.Items))
			for _, item := range res.Items {
				size := formatBytes(item.Size)
				if item.Type == "dir" {
					size = "-"
				}
				rows = append(rows, []string{dash(item.Type), size, formatUnixMs(item.MtimeMs), item.Name})
			}
			return writeTable(cmd.OutOrStdout(), []string{"TYPE", "SIZE", "MODIFIED", "NAME"}, rows)
		},
	}
	lsCmd.Flags().BoolVar(&lsJSON, "json", false, "Output JSON")

	mkdirCmd := &cobra.Command{
		Use:   "mkdir <VOLUME_ID> <PATH>",
		Short: "Create a directory in a persistent volume",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			if err := c.MkdirVolume(cmd.Context(), args[0], args[1]); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created directory %s\n", args[1])
			return err
		},
	}

	uploadCmd := &cobra.Command{
		Use:   "upload <VOLUME_ID> <LOCAL_FILE> <REMOTE_PATH>",
		Short: "Upload a local file to a persistent volume",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			volumeID, localPath, remotePath := args[0], args[1], args[2]
			f, err := os.Open(localPath)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			info, err := f.Stat()
			if err != nil {
				return err
			}
			if info.IsDir() {
				return fmt.Errorf("%s is a directory; upload expects a regular file", localPath)
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			written, err := c.UploadVolumeFileChunked(cmd.Context(), volumeID, remotePath, f, rsibox.VolumeFileChunkSize)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Uploaded %d bytes -> %s\n", written, remotePath)
			return err
		},
	}

	downloadCmd := &cobra.Command{
		Use:   "download <VOLUME_ID> <REMOTE_PATH> <LOCAL_FILE>",
		Short: "Download a file from a persistent volume",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			volumeID, remotePath, localPath := args[0], args[1], args[2]
			dir := filepath.Dir(localPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			tmp, err := os.CreateTemp(dir, ".rsibox-vol-download-*")
			if err != nil {
				return err
			}
			tmpPath := tmp.Name()
			cleanup := true
			defer func() {
				if cleanup {
					_ = os.Remove(tmpPath)
				}
			}()

			c, err := a.client()
			if err != nil {
				_ = tmp.Close()
				return err
			}
			rc, err := c.DownloadVolumeFile(cmd.Context(), volumeID, remotePath)
			if err != nil {
				_ = tmp.Close()
				return err
			}
			n, copyErr := io.Copy(tmp, rc)
			closeErr := rc.Close()
			if copyErr != nil {
				_ = tmp.Close()
				return copyErr
			}
			if closeErr != nil {
				_ = tmp.Close()
				return closeErr
			}
			if err := tmp.Close(); err != nil {
				return err
			}
			if err := os.Rename(tmpPath, localPath); err != nil {
				return err
			}
			cleanup = false
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Downloaded %d bytes -> %s\n", n, localPath)
			return err
		},
	}

	renameCmd := &cobra.Command{
		Use:   "rename <VOLUME_ID> <FROM> <TO>",
		Short: "Rename or move a file or directory in a persistent volume",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			if err := c.RenameVolumeFile(cmd.Context(), args[0], args[1], args[2]); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Renamed %s -> %s\n", args[1], args[2])
			return err
		},
	}

	var rmRecursive bool
	rmCmd := &cobra.Command{
		Use:   "rm <VOLUME_ID> <PATH>",
		Short: "Remove a file or directory from a persistent volume",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			if err := c.DeleteVolumeFile(cmd.Context(), args[0], args[1], rmRecursive); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Removed %s\n", args[1])
			return err
		},
	}
	rmCmd.Flags().BoolVarP(&rmRecursive, "recursive", "r", false, "Remove directories and their contents recursively")

	root.AddCommand(listCmd, createCmd, getCmd, resizeCmd, deleteCmd, lsCmd, mkdirCmd, uploadCmd, downloadCmd, renameCmd, rmCmd)
	return root
}
