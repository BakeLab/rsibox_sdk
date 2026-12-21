package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BakeLab/inf_rsibox_sdk/go/gen"
	"github.com/spf13/cobra"
)

func datasetsCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:     "datasets",
		Aliases: []string{"dataset"},
		Short:   "Import, list, inspect, and delete datasets",
	}

	var (
		importSourceType string
		importSourceURI  string
		importVersion    string
		importJSON       bool
	)
	importCmd := &cobra.Command{
		Use:   "import <NAME>",
		Short: "Queue a dataset import from Hugging Face, HTTPS URL, or S3",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return errors.New("dataset name cannot be empty")
			}
			sourceType := gen.DatasetSourceType(strings.TrimSpace(importSourceType))
			switch sourceType {
			case gen.DatasetSourceTypeHuggingface, gen.DatasetSourceTypeURL, gen.DatasetSourceTypeS3:
			default:
				return errors.New("--source-type must be huggingface, url, or s3")
			}
			sourceURI := strings.TrimSpace(importSourceURI)
			if sourceURI == "" {
				return errors.New("--source-uri is required")
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			req := gen.ImportDatasetRequest{
				Name:       name,
				SourceType: sourceType,
				SourceUri:  sourceURI,
			}
			if v := strings.TrimSpace(importVersion); v != "" {
				req.Version = &v
			}

			res, err := c.ImportDataset(cmd.Context(), req)
			if err != nil {
				return err
			}
			if importJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return writeKeyValues(cmd.OutOrStdout(), [][2]string{
				{"dataset_id", res.Dataset.Id},
				{"name", res.Dataset.Name},
				{"version", res.Version.Version},
				{"version_id", res.Version.Id},
				{"import_job_id", res.ImportJob.Id},
				{"status", string(res.ImportJob.Status)},
				{"source_type", string(res.Dataset.SourceType)},
				{"source_uri", res.Dataset.SourceUri},
			})
		},
	}
	importCmd.Flags().StringVar(&importSourceType, "source-type", "", "Import source type: huggingface, url, or s3 (required)")
	importCmd.Flags().StringVar(&importSourceURI, "source-uri", "", "Source repo ID, HTTPS URL, or s3://bucket/key URI (required)")
	importCmd.Flags().StringVar(&importVersion, "version", "", "Dataset version label (defaults to v1)")
	importCmd.Flags().BoolVar(&importJSON, "json", false, "Output response as JSON")
	_ = importCmd.MarkFlagRequired("source-type")
	_ = importCmd.MarkFlagRequired("source-uri")

	var listJSON bool
	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List accessible datasets and private storage usage",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListDatasets(cmd.Context())
			if err != nil {
				return err
			}
			if listJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			out := cmd.OutOrStdout()
			if len(res.Items) == 0 {
				if _, err := fmt.Fprintln(out, "No datasets found"); err != nil {
					return err
				}
			} else {
				rows := make([][]string, 0, len(res.Items))
				for _, ds := range res.Items {
					rows = append(rows, []string{
						ds.Id,
						ds.Name,
						string(ds.Visibility),
						string(ds.SourceType),
						formatDatasetBytes(ds.SizeBytes),
						string(ds.Status),
					})
				}
				if err := writeTable(out, []string{"ID", "NAME", "VISIBILITY", "SOURCE", "SIZE", "STATUS"}, rows); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintf(out, "\nStorage: %s / %s free tier (%s billable overage)\n",
				formatDatasetBytes(res.Storage.UsedBytes),
				formatDatasetBytes(res.Storage.FreeTierBytes),
				formatDatasetBytes(res.Storage.BillableOverageBytes),
			)
			return err
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output datasets as JSON")

	var getJSON bool
	getCmd := &cobra.Command{
		Use:   "get <DATASET_ID>",
		Short: "Inspect a dataset, its versions, and latest import job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.GetDataset(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if getJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			out := cmd.OutOrStdout()
			pairs := [][2]string{
				{"id", res.Dataset.Id},
				{"name", res.Dataset.Name},
				{"visibility", string(res.Dataset.Visibility)},
				{"status", string(res.Dataset.Status)},
				{"source_type", string(res.Dataset.SourceType)},
				{"source_uri", res.Dataset.SourceUri},
				{"size", formatDatasetBytes(res.Dataset.SizeBytes)},
				{"created_at", formatUnixMs(res.Dataset.CreatedAt)},
				{"updated_at", formatUnixMs(res.Dataset.UpdatedAt)},
			}
			if err := writeKeyValues(out, pairs); err != nil {
				return err
			}
			if len(res.Versions) > 0 {
				if _, err := fmt.Fprintln(out); err != nil {
					return err
				}
				rows := make([][]string, 0, len(res.Versions))
				for _, v := range res.Versions {
					rows = append(rows, []string{
						v.Id,
						v.Version,
						string(v.Status),
						formatDatasetBytes(v.SizeBytes),
						dash(derefStr(v.Digest)),
					})
				}
				if err := writeTable(out, []string{"VERSION_ID", "VERSION", "STATUS", "SIZE", "DIGEST"}, rows); err != nil {
					return err
				}
			}
			if res.LatestImportJob != nil {
				if _, err := fmt.Fprintln(out); err != nil {
					return err
				}
				jobPairs := [][2]string{
					{"latest_import_job", res.LatestImportJob.Id},
					{"job_status", string(res.LatestImportJob.Status)},
				}
				if res.LatestImportJob.ErrorMessage != nil && *res.LatestImportJob.ErrorMessage != "" {
					jobPairs = append(jobPairs, [2]string{"job_error", *res.LatestImportJob.ErrorMessage})
				}
				if err := writeKeyValues(out, jobPairs); err != nil {
					return err
				}
			}
			return nil
		},
	}
	getCmd.Flags().BoolVar(&getJSON, "json", false, "Output dataset details as JSON")

	var rmJSON bool
	rmCmd := &cobra.Command{
		Use:     "rm <DATASET_ID>",
		Aliases: []string{"delete", "remove"},
		Short:   "Soft-delete a private dataset",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.DeleteDataset(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if rmJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted dataset %s\n", res.Id)
			return err
		},
	}
	rmCmd.Flags().BoolVar(&rmJSON, "json", false, "Output response as JSON")

	root.AddCommand(importCmd, listCmd, getCmd, rmCmd)
	return root
}

func formatDatasetBytes(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
		tib = 1024 * gib
	)
	switch {
	case b >= tib:
		return fmt.Sprintf("%.2f TiB", float64(b)/float64(tib))
	case b >= gib:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.2f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.2f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatUnixMs(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}
