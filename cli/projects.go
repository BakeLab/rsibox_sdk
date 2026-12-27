package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
	"github.com/spf13/cobra"
)

func resolveProjectSlug(ctx context.Context, c *rsibox.Client, a *app, explicit string) (string, error) {
	slug := strings.TrimSpace(explicit)
	if slug == "" && a.project != "" {
		slug = strings.TrimSpace(a.project)
	}
	if slug == "" {
		if envProj := strings.TrimSpace(os.Getenv("RSIBOX_PROJECT")); envProj != "" {
			slug = envProj
		}
	}
	if slug == "" && c.Project() != "" {
		slug = c.Project()
	}
	if slug == "" {
		projects, err := c.ListProjects(ctx)
		if err != nil {
			return "", err
		}
		if len(projects.Items) == 0 {
			return "", errors.New("no projects accessible to this credential")
		}
		slug = projects.Items[0].Slug
		for _, p := range projects.Items {
			if p.Slug == "default" {
				slug = p.Slug
				break
			}
		}
	}
	if !projectSlugRe.MatchString(slug) {
		return "", fmt.Errorf("invalid project slug %q", slug)
	}
	return slug, nil
}

func gpusCommand(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "gpus",
		Aliases: []string{"gpu"},
		Short:   "Show currently available GPUs and live capacity for a project",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			slug, err := resolveProjectSlug(cmd.Context(), c, a, "")
			if err != nil {
				return err
			}
			offers, err := c.GetProjectOffers(cmd.Context(), slug)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), offers)
			}
			return printAvailableGPUs(cmd.OutOrStdout(), offers)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output GPU availability and offers as JSON")
	return cmd
}

func projectCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:     "project",
		Aliases: []string{"projects"},
		Short:   "List projects, select default project, and inspect GPU offers",
	}

	var listJSON bool
	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List projects accessible to your credential",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListProjects(cmd.Context())
			if err != nil {
				return err
			}
			if listJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			rows := make([][]string, 0, len(res.Items))
			for _, p := range res.Items {
				rows = append(rows, []string{p.Slug, p.Name, p.Id})
			}
			return writeTable(cmd.OutOrStdout(), []string{"SLUG", "NAME", "ID"}, rows)
		},
	}
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output projects as JSON")

	useCmd := &cobra.Command{
		Use:   "use <SLUG>",
		Short: "Save the default project slug for sandbox commands",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			slug := strings.TrimSpace(args[0])
			if !projectSlugRe.MatchString(slug) {
				return errors.New("invalid project slug; see rsibox project list")
			}
			origin, err := rsibox.ResolveOrigin("")
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			projects, err := c.ListProjects(cmd.Context())
			if err != nil {
				return err
			}
			accessible := false
			for _, p := range projects.Items {
				if p.Slug == slug {
					accessible = true
					break
				}
			}
			if !accessible {
				return fmt.Errorf("project %q is unavailable to this credential; see rsibox project list", slug)
			}
			scope, err := rsibox.CurrentProjectScope(origin)
			if err != nil {
				return err
			}
			path, err := rsibox.StateFilePath("project", scope)
			if err != nil {
				return err
			}
			if err := writePrivateJSON(path, slug); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Using project %s\n", slug)
			return err
		},
	}

	var offersJSON bool
	offersCmd := &cobra.Command{
		Use:   "offers [SLUG]",
		Short: "Show offered GPU classes, models, and resource limits for a project",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			explicit := ""
			if len(args) == 1 {
				explicit = args[0]
			}
			slug, err := resolveProjectSlug(cmd.Context(), c, a, explicit)
			if err != nil {
				return err
			}
			offers, err := c.GetProjectOffers(cmd.Context(), slug)
			if err != nil {
				return err
			}
			if offersJSON {
				return writeJSON(cmd.OutOrStdout(), offers)
			}
			return printProjectOffers(cmd.OutOrStdout(), offers)
		},
	}
	offersCmd.Flags().BoolVar(&offersJSON, "json", false, "Output offers and limits as JSON")

	root.AddCommand(listCmd, useCmd, offersCmd)
	return root
}

func formatCreditsPerHour(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f", *v)
}

func printGPUTable(w io.Writer, gpus gen.ProjectGPUOffers) error {
	var avail []gen.AvailableGpuOffer
	if gpus.Available != nil {
		avail = *gpus.Available
	}
	if len(avail) > 0 {
		hasArch := false
		for _, g := range avail {
			if strings.TrimSpace(derefStr(g.Arch)) != "" {
				hasArch = true
				break
			}
		}
		if hasArch {
			headers := []string{"MODEL", "LABEL", "ARCH", "FREE / TOTAL", "MAX/NODE", "NODES", "CREDITS/HR"}
			rows := make([][]string, 0, len(avail))
			for _, g := range avail {
				rows = append(rows, []string{
					g.Model,
					dash(g.Label),
					dash(derefStr(g.Arch)),
					fmt.Sprintf("%d / %d", g.FreeGpus, g.TotalGpus),
					strconv.Itoa(g.MaxPerNode),
					strconv.Itoa(g.AvailableNodes),
					formatCreditsPerHour(g.CreditsPerHour),
				})
			}
			return writeTable(w, headers, rows)
		}
		headers := []string{"MODEL", "LABEL", "FREE / TOTAL", "MAX/NODE", "NODES", "CREDITS/HR"}
		rows := make([][]string, 0, len(avail))
		for _, g := range avail {
			rows = append(rows, []string{
				g.Model,
				dash(g.Label),
				fmt.Sprintf("%d / %d", g.FreeGpus, g.TotalGpus),
				strconv.Itoa(g.MaxPerNode),
				strconv.Itoa(g.AvailableNodes),
				formatCreditsPerHour(g.CreditsPerHour),
			})
		}
		return writeTable(w, headers, rows)
	}
	headers := []string{"MODEL", "LABEL", "FREE / TOTAL", "MAX/NODE", "NODES", "CREDITS/HR"}
	rows := make([][]string, 0, len(gpus.Models))
	for _, model := range gpus.Models {
		rows = append(rows, []string{model, "-", "-", "-", "-", "-"})
	}
	return writeTable(w, headers, rows)
}

func printAcceleratorArchesTable(w io.Writer, arches []gen.AvailableAcceleratorArchOffer) error {
	headers := []string{"CLASS", "ARCH", "FREE / TOTAL", "MAX/NODE", "NODES", "MODELS"}
	rows := make([][]string, 0, len(arches))
	for _, a := range arches {
		rows = append(rows, []string{
			string(a.Class),
			a.Arch,
			fmt.Sprintf("%d / %d", a.FreeGpus, a.TotalGpus),
			strconv.Itoa(a.MaxPerNode),
			strconv.Itoa(a.AvailableNodes),
			dash(strings.Join(a.Models, ", ")),
		})
	}
	return writeTable(w, headers, rows)
}

func printAvailableGPUs(w io.Writer, offers gen.ProjectOffersResponse) error {
	hasAvail := offers.Gpus.Available != nil && len(*offers.Gpus.Available) > 0
	if !hasAvail && len(offers.Gpus.Models) == 0 {
		_, err := fmt.Fprintf(w, "No GPUs available for project %s\n", offers.Project)
		return err
	}
	return printGPUTable(w, offers.Gpus)
}

func printProjectOffers(w io.Writer, offers gen.ProjectOffersResponse) error {
	if _, err := fmt.Fprintf(w, "Project: %s\n", offers.Project); err != nil {
		return err
	}
	if offers.Gpus.Available != nil && len(*offers.Gpus.Available) > 0 {
		if _, err := fmt.Fprintln(w, "Available GPUs:"); err != nil {
			return err
		}
		if err := printGPUTable(w, offers.Gpus); err != nil {
			return err
		}
	} else if len(offers.Gpus.Offered) == 0 {
		if _, err := fmt.Fprintln(w, "Offered GPUs: none"); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "Offered GPUs: %s\n", strings.Join(offers.Gpus.Offered, ", ")); err != nil {
			return err
		}
		if len(offers.Gpus.Models) > 0 {
			if _, err := fmt.Fprintf(w, "  Models: %s\n", strings.Join(offers.Gpus.Models, ", ")); err != nil {
				return err
			}
		}
		if len(offers.Gpus.Classes) > 0 {
			if _, err := fmt.Fprintf(w, "  Classes: %s\n", strings.Join(offers.Gpus.Classes, ", ")); err != nil {
				return err
			}
		}
	}
	if offers.AcceleratorArches != nil && len(*offers.AcceleratorArches) > 0 {
		if _, err := fmt.Fprintln(w, "Accelerator architectures:"); err != nil {
			return err
		}
		if err := printAcceleratorArchesTable(w, *offers.AcceleratorArches); err != nil {
			return err
		}
	}
	if len(offers.Gpus.PerGpuLimits) > 0 {
		if _, err := fmt.Fprintln(w, "Per-GPU resource limits:"); err != nil {
			return err
		}
		for _, r := range offers.Gpus.PerGpuLimits {
			if _, err := fmt.Fprintf(w, "  %d vCPUs, %s memory, %s disk\n", r.Vcpus, formatMiB(r.MemoryMb), formatMiB(r.DiskMb)); err != nil {
				return err
			}
		}
	}
	_, err := fmt.Fprintf(w, "Limits:\n  Max sandboxes: %d\n  Max GPUs: %s\n  Max vCPUs: %s\n  Max memory: %s\n  Max lifetime: %s\n",
		offers.Limits.MaxSandboxes,
		formatOptInt64(offers.Limits.MaxAccelerators),
		formatOptInt64(offers.Limits.MaxVcpus),
		formatOptMiB(offers.Limits.MaxMemoryMb),
		formatOptSeconds(offers.Limits.MaxLifeSeconds),
	)
	return err
}

func formatMiB(mib int64) string {
	if mib >= 1024 && mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%d MiB", mib)
}

func formatOptInt64(v *int64) string {
	if v == nil {
		return "unlimited"
	}
	return fmt.Sprintf("%d", *v)
}

func formatOptMiB(v *int64) string {
	if v == nil {
		return "unlimited"
	}
	return formatMiB(*v)
}

func formatOptSeconds(v *int64) string {
	if v == nil {
		return "unlimited"
	}
	s := *v
	switch {
	case s >= 86400 && s%86400 == 0:
		return fmt.Sprintf("%dd", s/86400)
	case s >= 3600 && s%3600 == 0:
		return fmt.Sprintf("%dh", s/3600)
	case s >= 60 && s%60 == 0:
		return fmt.Sprintf("%dm", s/60)
	default:
		return fmt.Sprintf("%ds", s)
	}
}
