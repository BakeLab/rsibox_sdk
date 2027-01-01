package main

import (
	"errors"
	"fmt"
	"io"
	"os"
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
		Use:     "storage",
		Aliases: []string{"volumes", "volume", "vol"},
		Short:   "Create, list, inspect, resize, delete, and browse persistent regional storage",
	}
	root.AddCommand(
		volumeListCmd(a),
		volumeCreateCmd(a),
		volumeGetCmd(a),
		volumeResizeCmd(a),
		volumeDeleteCmd(a),
		volumeFilesCmd(a),
	)
	return root
}

func volumeListCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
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
			if asJSON {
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
					formatOptBytes(v.UsedBytes), dash(derefStr(v.Region)), formatVolumeMode(v.ReadOnly),
					dash(v.State), dash(strings.Join(mounts, ",")),
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"ID", "NAME", "SIZE", "USED", "REGION", "MODE", "STATE", "MOUNTS"}, rows)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func volumeCreateCmd(a *app) *cobra.Command {
	var (
		name     string
		size     string
		region   string
		readOnly bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a persistent regional volume",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			trimmedName := strings.TrimSpace(name)
			if trimmedName == "" {
				return errors.New("--name is required")
			}
			sizeGiB, err := parseVolumeSizeGiB(size)
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			req := rsibox.CreateVolumeRequest{Name: trimmedName, SizeGiB: sizeGiB, Region: strings.TrimSpace(region), Project: a.project}
			if readOnly {
				req.ReadOnly = rsibox.Ptr(true)
			}
			vol, err := c.CreateVolume(cmd.Context(), req)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), vol)
			}
			return printVolumeSummary(cmd.OutOrStdout(), vol)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Volume name (required)")
	cmd.Flags().StringVar(&size, "size", "", "Volume size in GiB, e.g. 100, 100GiB, or 1TiB (required)")
	cmd.Flags().StringVar(&region, "region", "", "Target region (optional)")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "Create volume in read-only mode")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	_ = cmd.MarkFlagRequired("name")
	_ = cmd.MarkFlagRequired("size")
	return cmd
}

func volumeGetCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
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
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), vol)
			}
			return printVolumeSummary(cmd.OutOrStdout(), vol)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func volumeResizeCmd(a *app) *cobra.Command {
	var (
		size   string
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "resize <VOLUME_ID>",
		Short: "Resize a persistent regional volume",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sizeGiB, err := parseVolumeSizeGiB(size)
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
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), vol)
			}
			return printVolumeSummary(cmd.OutOrStdout(), vol)
		},
	}
	cmd.Flags().StringVar(&size, "size", "", "New volume size in GiB, e.g. 200, 200GiB, or 1TiB (required)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	_ = cmd.MarkFlagRequired("size")
	return cmd
}

func volumeDeleteCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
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
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted volume %s\n", res.ID)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func volumeFilesCmd(a *app) *cobra.Command {
	filesCmd := &cobra.Command{
		Use:     "files",
		Aliases: []string{"file"},
		Short:   "Browse and transfer files in persistent storage volumes",
	}
	filesCmd.AddCommand(
		volumeFilesLsCmd(a),
		volumeFilesMkdirCmd(a),
		volumeFilesUploadCmd(a),
		volumeFilesDownloadCmd(a),
		volumeFilesRmCmd(a),
	)
	return filesCmd
}

func volumeFilesLsCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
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
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Entries) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No files found")
				return err
			}
			rows := make([][]string, 0, len(res.Entries))
			for _, item := range res.Entries {
				size := formatBytes(item.Size)
				if item.Type == "dir" {
					size = "-"
				}
				rows = append(rows, []string{dash(item.Type), size, formatUnixMs(item.MtimeMs), item.Name})
			}
			return writeTable(cmd.OutOrStdout(), []string{"TYPE", "SIZE", "MODIFIED", "NAME"}, rows)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func volumeFilesMkdirCmd(a *app) *cobra.Command {
	return &cobra.Command{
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
}

func volumeFilesUploadCmd(a *app) *cobra.Command {
	var noClobber bool
	cmd := &cobra.Command{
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
			var opts rsibox.UploadVolumeFileOptions
			if noClobber {
				opts.IfNoneMatch = "*"
			}
			written, err := c.UploadVolumeFileChunkedWithOptions(cmd.Context(), volumeID, remotePath, f, rsibox.VolumeFileChunkSize, opts)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Uploaded %d bytes -> %s\n", written, remotePath)
			return err
		},
	}
	cmd.Flags().BoolVar(&noClobber, "no-clobber", false, "Fail if the destination file already exists (sends if_none_match=*)")
	return cmd
}

func volumeFilesDownloadCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "download <VOLUME_ID> <REMOTE_PATH> <LOCAL_FILE>",
		Short: "Download a file from a persistent volume",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			volumeID, remotePath, localPath := args[0], args[1], args[2]
			c, err := a.client()
			if err != nil {
				return err
			}
			var n int64
			err = downloadToFileAtomic(localPath, ".rsibox-vol-download-*", func(tmp *os.File) error {
				rc, dlErr := c.DownloadVolumeFile(cmd.Context(), volumeID, remotePath)
				if dlErr != nil {
					return dlErr
				}
				var copyErr error
				n, copyErr = io.Copy(tmp, rc)
				closeErr := rc.Close()
				if copyErr != nil {
					return copyErr
				}
				return closeErr
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Downloaded %d bytes -> %s\n", n, localPath)
			return err
		},
	}
}

func volumeFilesRmCmd(a *app) *cobra.Command {
	var recursive bool
	cmd := &cobra.Command{
		Use:   "rm <VOLUME_ID> <PATH>",
		Short: "Remove a file or directory from a persistent volume",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			if err := c.DeleteVolumeFile(cmd.Context(), args[0], args[1], recursive); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Removed %s\n", args[1])
			return err
		},
	}
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "Remove directories and their contents recursively")
	return cmd
}
