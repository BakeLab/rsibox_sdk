package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
)

func isInteractiveGPUSelect(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.EqualFold(s, "select") || s == "?"
}

func selectGPUInteractive(ctx context.Context, c *rsibox.Client, a *app, in io.Reader, out io.Writer) (*gen.AcceleratorRequest, error) {
	slug, err := resolveProjectSlug(ctx, c, a, "")
	if err != nil {
		return nil, err
	}
	offers, err := c.GetProjectOffers(ctx, slug)
	if err != nil {
		return nil, err
	}

	var choices []gen.AvailableGpuOffer
	if offers.Gpus.Available != nil && len(*offers.Gpus.Available) > 0 {
		for _, g := range *offers.Gpus.Available {
			if g.FreeGpus > 0 {
				choices = append(choices, g)
			}
		}
		if len(choices) == 0 {
			return nil, fmt.Errorf("no GPUs currently available in project %q", slug)
		}
	} else if len(offers.Gpus.Models) > 0 {
		for _, m := range offers.Gpus.Models {
			choices = append(choices, gen.AvailableGpuOffer{Model: m})
		}
	} else {
		return nil, fmt.Errorf("no GPUs available for project %q", slug)
	}

	if _, err := fmt.Fprintf(out, "Available GPUs (project: %s):\n", offers.Project); err != nil {
		return nil, err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for i, g := range choices {
		if g.TotalGpus > 0 {
			priceStr := "-"
			if g.CreditsPerHour != nil {
				priceStr = fmt.Sprintf("%.2f credits/hr", *g.CreditsPerHour)
			}
			if _, err := fmt.Fprintf(tw, "  %d)\t%s\t%s\t%d/%d free\tmax %d/node\t%s\n",
				i+1, g.Model, dash(g.Label), g.FreeGpus, g.TotalGpus, g.MaxPerNode, priceStr); err != nil {
				return nil, err
			}
		} else {
			if _, err := fmt.Fprintf(tw, "  %d)\t%s\n", i+1, g.Model); err != nil {
				return nil, err
			}
		}
	}
	if err := tw.Flush(); err != nil {
		return nil, err
	}

	reader := bufio.NewReader(in)
	if len(choices) == 1 {
		if _, err := fmt.Fprint(out, "Select GPU [1]: "); err != nil {
			return nil, err
		}
	} else {
		if _, err := fmt.Fprintf(out, "Select GPU [1-%d]: ", len(choices)); err != nil {
			return nil, err
		}
	}
	selLine, eof, err := readPromptLine(reader)
	if err != nil {
		return nil, err
	}
	selLine = strings.TrimSpace(selLine)
	if selLine == "" {
		if eof {
			return nil, errors.New("GPU selection cancelled: no input received")
		}
		if len(choices) == 1 {
			selLine = "1"
		} else {
			return nil, fmt.Errorf("invalid GPU selection %q (expected 1-%d)", selLine, len(choices))
		}
	}
	idx, err := strconv.Atoi(selLine)
	if err != nil || idx < 1 || idx > len(choices) {
		return nil, fmt.Errorf("invalid GPU selection %q (expected 1-%d)", selLine, len(choices))
	}
	chosen := choices[idx-1]

	maxCount := chosen.MaxPerNode
	if chosen.FreeGpus > 0 && (maxCount == 0 || chosen.FreeGpus < maxCount) {
		maxCount = chosen.FreeGpus
	}
	if maxCount > 0 {
		if _, err := fmt.Fprintf(out, "GPU count for %s [1-%d, default 1]: ", chosen.Model, maxCount); err != nil {
			return nil, err
		}
	} else {
		if _, err := fmt.Fprintf(out, "GPU count for %s [default 1]: ", chosen.Model); err != nil {
			return nil, err
		}
	}
	countLine, _, err := readPromptLine(reader)
	if err != nil {
		return nil, err
	}
	countLine = strings.TrimSpace(countLine)
	count := 1
	if countLine != "" {
		n, err := strconv.Atoi(countLine)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid GPU count %q (expected positive integer)", countLine)
		}
		if maxCount > 0 && n > maxCount {
			return nil, fmt.Errorf("requested %d GPUs for %s exceeds available limit of %d", n, chosen.Model, maxCount)
		}
		count = n
	}

	selectedSpec := fmt.Sprintf("%s:%d", chosen.Model, count)
	if _, err := fmt.Fprintf(out, "Selected GPU: %s\n", selectedSpec); err != nil {
		return nil, err
	}
	return parseAcceleratorSpec(selectedSpec)
}
