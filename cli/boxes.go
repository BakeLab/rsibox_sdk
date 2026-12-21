package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	rsibox "github.com/BakeLab/inf_rsibox_sdk/go"
	"github.com/BakeLab/inf_rsibox_sdk/go/gen"
	"github.com/spf13/cobra"
)

func isInteractiveGPUSelect(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.EqualFold(s, "select") || s == "?"
}

func readPromptLine(r *bufio.Reader) (string, bool, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			return line, line == "", nil
		}
		return "", false, err
	}
	return line, false, nil
}

func selectGPUInteractive(ctx context.Context, c *rsibox.Client, a *app, in io.Reader, out io.Writer) (*gen.AcceleratorRequest, error) {
	slug, err := resolveProjectSlug(ctx, c, a, "")
	if err != nil {
		return nil, err
	}
	offers, err := c.GetProjectOffersDetail(ctx, slug)
	if err != nil {
		return nil, err
	}

	var choices []rsibox.AvailableGPUOffer
	if len(offers.Gpus.Available) > 0 {
		for _, g := range offers.Gpus.Available {
			if g.FreeGPUs > 0 {
				choices = append(choices, g)
			}
		}
		if len(choices) == 0 {
			return nil, fmt.Errorf("no GPUs currently available in project %q", slug)
		}
	} else if len(offers.Gpus.Models) > 0 {
		for _, m := range offers.Gpus.Models {
			choices = append(choices, rsibox.AvailableGPUOffer{Model: m})
		}
	} else {
		return nil, fmt.Errorf("no GPUs available for project %q", slug)
	}

	if _, err := fmt.Fprintf(out, "Available GPUs (project: %s):\n", offers.Project); err != nil {
		return nil, err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for i, g := range choices {
		if g.TotalGPUs > 0 {
			priceStr := "-"
			if g.CreditsPerHour != nil {
				priceStr = fmt.Sprintf("%.2f credits/hr", *g.CreditsPerHour)
			}
			if _, err := fmt.Fprintf(tw, "  %d)\t%s\t%s\t%d/%d free\tmax %d/node\t%s\n",
				i+1, g.Model, dash(g.Label), g.FreeGPUs, g.TotalGPUs, g.MaxPerNode, priceStr); err != nil {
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
	if chosen.FreeGPUs > 0 && (maxCount == 0 || chosen.FreeGPUs < maxCount) {
		maxCount = chosen.FreeGPUs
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

func parseAcceleratorSpec(raw string) (*gen.AcceleratorRequest, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	count := 1
	target := s
	if idx := strings.LastIndex(s, ":"); idx != -1 {
		n, err := strconv.Atoi(s[idx+1:])
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid GPU count in %q", raw)
		}
		count = n
		target = s[:idx]
	}
	if strings.HasPrefix(strings.ToLower(target), "class=") {
		cls := gen.AcceleratorClass(strings.ToLower(strings.TrimPrefix(target, target[:6])))
		switch cls {
		case gen.Cuda, gen.Rocm, gen.Xpu, gen.Mps:
			return &gen.AcceleratorRequest{Class: &cls, Count: &count}, nil
		default:
			return nil, fmt.Errorf("unsupported GPU class %q (expected cuda, rocm, xpu, or mps)", cls)
		}
	}
	if target == "" {
		return nil, fmt.Errorf("invalid GPU spec %q", raw)
	}
	return &gen.AcceleratorRequest{Model: &target, Count: &count}, nil
}

func boxCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:     "box",
		Aliases: []string{"sandbox", "boxes"},
		Short:   "Create and manage RSIBox sandboxes",
	}
	root.AddCommand(
		boxCreateCmd(a),
		boxListCmd(a),
		boxStatusCmd(a, "get", "Show details for a sandbox", (*rsibox.Client).GetSandbox),
		boxStatusCmd(a, "wait", "Wait for a sandbox to reach running", (*rsibox.Client).WaitUntilRunning),
		boxGPUCmd(a),
		boxEventsCmd(a),
		boxExecCmd(a),
		boxLogsCmd(a),
		boxUploadCmd(a),
		boxDownloadCmd(a),
		boxNetworkCmd(a),
		boxPackageSetCmd(a),
		boxQuiesceCmd(a),
		boxStopCmd(a),
	)
	return root
}

func boxCreateCmd(a *app) *cobra.Command {
	var (
		name           string
		gpu            string
		accelerator    string
		cores          int
		memorySpec     string
		diskSpec       string
		life           string
		network        string
		allowHosts     []string
		ingressPorts   []int
		ingressCIDRs   []string
		idempotencyKey string
		noWait         bool
		asJSON         bool
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new sandbox and wait until it is running",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec := &gen.SandboxSpecRequest{}

			if cmd.Flags().Changed("gpu") && cmd.Flags().Changed("accelerator") {
				return errors.New("cannot specify both --gpu and --accelerator")
			}
			gpuSpec := gpu
			if gpuSpec == "" {
				gpuSpec = accelerator
			}
			interactiveGPU := isInteractiveGPUSelect(gpuSpec)
			if gpuSpec != "" && !interactiveGPU {
				acc, err := parseAcceleratorSpec(gpuSpec)
				if err != nil {
					return err
				}
				spec.Accelerator = acc
			}

			var cpu gen.CpuRequest
			hasCPU := false
			if cmd.Flags().Changed("cores") {
				if cores < 1 {
					return errors.New("--cores must be positive")
				}
				cpu.Vcpus = &cores
				hasCPU = true
			}
			if cmd.Flags().Changed("memory") {
				m, err := parseSizeMiB(memorySpec)
				if err != nil {
					return fmt.Errorf("--memory: %w", err)
				}
				cpu.MemoryMb = &m
				hasCPU = true
			}
			if hasCPU {
				spec.Cpu = &cpu
			}

			if cmd.Flags().Changed("disk") {
				d, err := parseSizeMiB(diskSpec)
				if err != nil {
					return fmt.Errorf("--disk: %w", err)
				}
				spec.DiskMb = &d
			}

			if life != "" {
				spec.Life = &life
			}

			if len(ingressPorts) > 0 {
				for _, p := range ingressPorts {
					if p < 1 || p > 65535 {
						return fmt.Errorf("invalid --ingress-port %d", p)
					}
				}
				cidrs := ingressCIDRs
				if len(cidrs) == 0 {
					cidrs = []string{"0.0.0.0/0"}
				}
				spec.Ingress = &gen.SandboxIngress{
					Ports:      ingressPorts,
					AllowCidrs: cidrs,
				}
			}

			if network == "" && (len(allowHosts) > 0 || len(ingressPorts) > 0) {
				network = string(gen.Gateway)
			}
			if network != "" {
				mode := gen.SandboxNetworkMode(network)
				if mode != gen.Gateway && mode != gen.None {
					return fmt.Errorf("invalid --network %q (expected gateway or none)", network)
				}
				spec.Network = &mode
			}
			if len(allowHosts) > 0 {
				spec.AllowedHosts = &allowHosts
			}

			req := gen.CreateSandboxRequest{Spec: spec}
			if name != "" {
				req.Name = &name
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			if interactiveGPU {
				acc, err := selectGPUInteractive(cmd.Context(), c, a, cmd.InOrStdin(), cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				spec.Accelerator = acc
			}
			var opts []rsibox.KeyedOption
			if idempotencyKey != "" {
				opts = append(opts, rsibox.WithIdempotencyKey(idempotencyKey))
			}
			box, err := c.CreateSandbox(cmd.Context(), req, opts...)
			if err != nil {
				return err
			}
			if !noWait && box.State != "running" {
				box, err = c.WaitUntilRunning(cmd.Context(), box.Id)
				if err != nil {
					return err
				}
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), box)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", box.Id, box.State, dash(box.Name))
			return err
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&name, "name", "", "Sandbox name")
	fs.StringVar(&gpu, "gpu", "", "GPU spec: MODEL[:COUNT], class=cuda|rocm|xpu|mps[:COUNT], or select (interactive)")
	fs.StringVar(&accelerator, "accelerator", "", "Alias for --gpu")
	fs.IntVar(&cores, "cores", 0, "Number of vCPUs")
	fs.StringVar(&memorySpec, "memory", "", "Memory capacity (e.g. 8GiB, 4096MiB)")
	fs.StringVar(&diskSpec, "disk", "", "Disk capacity (e.g. 50GiB, 100GB)")
	fs.StringVar(&life, "life", "", "Sandbox lifetime from first running state (e.g. 30m, 2h, 24h)")
	fs.StringVar(&network, "network", "", "Network mode: gateway or none")
	fs.StringArrayVar(&allowHosts, "allow-host", nil, "Allowed egress hostname pattern (repeatable)")
	fs.IntSliceVar(&ingressPorts, "ingress-port", nil, "Guest loopback TCP port exposed via TLS tunnel (repeatable)")
	fs.StringArrayVar(&ingressCIDRs, "ingress-allow-cidr", nil, "IPv4 CIDR allowed to access ingress ports (repeatable)")
	fs.StringVar(&idempotencyKey, "idempotency-key", "", "Idempotency-Key for safe retries")
	fs.BoolVar(&noWait, "no-wait", false, "Return immediately after create without waiting for running state")
	fs.BoolVar(&asJSON, "json", false, "Output sandbox record as JSON")
	return cmd
}

func formatAccelerator(acc *gen.AcceleratorRequest) string {
	if acc == nil {
		return ""
	}
	cnt := 1
	if acc.Count != nil {
		cnt = *acc.Count
	}
	label := derefStr(acc.Model)
	if label == "" && acc.Class != nil {
		label = "class=" + string(*acc.Class)
	}
	if label == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", label, cnt)
}

func boxListCmd(a *app) *cobra.Command {
	var (
		states []string
		limit  int
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List sandboxes in the current project",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListSandboxes(cmd.Context(), &rsibox.ListSandboxesOptions{
				Limit:  limit,
				States: states,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			rows := make([][]string, 0, len(res.Items))
			for _, b := range res.Items {
				rows = append(rows, []string{
					b.Id,
					dash(b.Name),
					b.State,
					string(b.Network),
					dash(derefStr(b.Region)),
					dash(formatAccelerator(b.Spec.Accelerator)),
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"ID", "NAME", "STATE", "NETWORK", "REGION", "ACCELERATOR"}, rows)
		},
	}
	cmd.Flags().StringArrayVar(&states, "state", nil, "Filter by lifecycle state (repeatable)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum number of sandboxes to return")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output sandboxes as JSON")
	return cmd
}

func boxStatusCmd(a *app, name, description string, get func(*rsibox.Client, context.Context, string) (gen.SandboxResponse, error)) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   name + " <BOX>",
		Short: description,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			box, err := get(c, cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), box)
			}
			return printSandboxSummary(cmd.OutOrStdout(), box)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output sandbox record as JSON")
	return cmd
}

func printSandboxSummary(w io.Writer, box gen.SandboxResponse) error {
	state := box.State
	if code, reason := derefStr(box.StateReasonCode), derefStr(box.StateReason); code != "" || reason != "" {
		detail := reason
		if code != "" && reason != "" {
			detail = code + ": " + reason
		} else if code != "" {
			detail = code
		}
		state = fmt.Sprintf("%s (%s)", state, detail)
	}

	var resParts []string
	if box.Spec.Cpu.Vcpus != nil && *box.Spec.Cpu.Vcpus > 0 {
		resParts = append(resParts, fmt.Sprintf("%d vCPUs", *box.Spec.Cpu.Vcpus))
	}
	if box.Spec.Cpu.MemoryMb != nil && *box.Spec.Cpu.MemoryMb > 0 {
		resParts = append(resParts, formatMiB(*box.Spec.Cpu.MemoryMb)+" memory")
	}
	if box.Spec.DiskMb > 0 {
		resParts = append(resParts, formatMiB(box.Spec.DiskMb)+" disk")
	}
	if acc := formatAccelerator(box.Spec.Accelerator); acc != "" {
		resParts = append(resParts, acc)
	}
	resources := "-"
	if len(resParts) > 0 {
		resources = strings.Join(resParts, ", ")
	}

	network := string(box.Network)
	if box.Network == gen.Gateway && len(box.AllowedHosts) > 0 {
		network = fmt.Sprintf("%s (allowed: %s)", network, strings.Join(box.AllowedHosts, ", "))
	}

	pairs := [][2]string{
		{"ID", box.Id},
		{"Name", dash(box.Name)},
		{"State", state},
		{"Region", dash(derefStr(box.Region))},
	}
	if box.Hardware != nil && derefStr(box.Hardware.Profile) != "" {
		pairs = append(pairs, [2]string{"Profile", derefStr(box.Hardware.Profile)})
	}
	pairs = append(pairs,
		[2]string{"Resources", resources},
		[2]string{"Network", network},
	)
	if box.Tunnels != nil && len(*box.Tunnels) > 0 {
		tunnels := make([]string, 0, len(*box.Tunnels))
		for _, t := range *box.Tunnels {
			if t.TlsPort != 0 && t.TlsPort != 443 {
				tunnels = append(tunnels, fmt.Sprintf("%d -> https://%s:%d", t.Port, t.Host, t.TlsPort))
			} else {
				tunnels = append(tunnels, fmt.Sprintf("%d -> https://%s", t.Port, t.Host))
			}
		}
		pairs = append(pairs, [2]string{"Tunnels", strings.Join(tunnels, ", ")})
	}
	if box.CreatedMs > 0 {
		pairs = append(pairs, [2]string{"Created", time.UnixMilli(box.CreatedMs).UTC().Format(time.RFC3339)})
	}
	if box.Spec.ExpiresMs != nil && *box.Spec.ExpiresMs > 0 {
		pairs = append(pairs, [2]string{"Expires", time.UnixMilli(*box.Spec.ExpiresMs).UTC().Format(time.RFC3339)})
	}
	if box.TerminatedMs != nil && *box.TerminatedMs > 0 {
		pairs = append(pairs, [2]string{"Terminated", time.UnixMilli(*box.TerminatedMs).UTC().Format(time.RFC3339)})
	}
	return writeKeyValues(w, pairs)
}

func boxGPUCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "gpu <BOX>",
		Short: "Show live GPU telemetry for a sandbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			status, err := c.GetSandboxGPUStatus(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), status)
			}
			if len(status.Devices) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No GPU telemetry available")
				return err
			}
			rows := make([][]string, 0, len(status.Devices))
			for i, d := range status.Devices {
				util := "-"
				if d.UtilizationRatio != nil {
					util = fmt.Sprintf("%.0f%%", *d.UtilizationRatio*100)
				}
				mem := "-"
				if d.MemoryUsedBytes != nil && d.MemoryTotalBytes != nil {
					mem = fmt.Sprintf("%d/%d MiB", *d.MemoryUsedBytes/(1024*1024), *d.MemoryTotalBytes/(1024*1024))
				}
				rows = append(rows, []string{strconv.Itoa(i), d.Model, util, mem})
			}
			return writeTable(cmd.OutOrStdout(), []string{"INDEX", "MODEL", "UTIL", "MEMORY"}, rows)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output GPU telemetry as JSON")
	return cmd
}

func boxEventsCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "events <BOX>",
		Short: "Show lifecycle events for a sandbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			events, err := c.GetSandboxEvents(cmd.Context(), args[0], 0, 0)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), events)
			}
			rows := make([][]string, 0, len(events.Items))
			for _, ev := range events.Items {
				ts := time.UnixMilli(ev.TsMs).UTC().Format(time.RFC3339)
				rows = append(rows, []string{
					strconv.FormatInt(ev.Seq, 10),
					ts,
					ev.State,
					dash(derefStr(ev.ReasonCode)),
					dash(derefStr(ev.Reason)),
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"SEQ", "TIME", "STATE", "CODE", "REASON"}, rows)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output lifecycle events as JSON")
	return cmd
}

func boxExecCmd(a *app) *cobra.Command {
	var (
		detach         bool
		cwd            string
		timeoutSpec    string
		envPairs       []string
		user           string
		idempotencyKey string
		asJSON         bool
	)
	cmd := &cobra.Command{
		Use:   "exec [flags] <BOX> -- <CMD...>",
		Short: "Execute a command inside a running sandbox",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			boxID := args[0]
			command := args[1:]
			req := gen.ExecSandboxRequest{Cmd: command}
			if cwd != "" {
				req.Cwd = &cwd
			}
			if cmd.Flags().Changed("timeout") {
				timeoutS, err := parseTimeoutSeconds(timeoutSpec)
				if err != nil {
					return fmt.Errorf("--timeout: %w", err)
				}
				req.TimeoutS = &timeoutS
			}
			if user != "" {
				req.User = &user
			}
			if len(envPairs) > 0 {
				envMap := make(map[string]string, len(envPairs))
				for _, pair := range envPairs {
					k, v, ok := strings.Cut(pair, "=")
					if !ok || k == "" {
						return fmt.Errorf("invalid --env %q (expected KEY=VALUE)", pair)
					}
					envMap[k] = v
				}
				req.Env = &envMap
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			if detach {
				var opts []rsibox.KeyedOption
				if idempotencyKey != "" {
					opts = append(opts, rsibox.WithIdempotencyKey(idempotencyKey))
				}
				created, err := c.ExecSandbox(cmd.Context(), boxID, req, opts...)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), created)
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), created.ExecId)
				return err
			}

			var runOpts []rsibox.RunOption
			if idempotencyKey != "" {
				runOpts = append(runOpts, rsibox.WithRunIdempotencyKey(idempotencyKey))
			}
			if !asJSON {
				runOpts = append(runOpts, rsibox.WithStdout(cmd.OutOrStdout()), rsibox.WithStderr(cmd.ErrOrStderr()))
			}
			res, err := c.RunCommand(cmd.Context(), boxID, req, runOpts...)
			if err != nil {
				return err
			}
			if asJSON {
				out := struct {
					ExecID    string `json:"exec_id"`
					RunID     string `json:"run_id"`
					State     string `json:"state"`
					ExitCode  *int   `json:"exit_code"`
					OOMKilled *bool  `json:"oom_killed"`
					Stdout    string `json:"stdout"`
					Stderr    string `json:"stderr"`
				}{
					ExecID:    res.ExecID,
					RunID:     res.RunID,
					State:     res.State,
					ExitCode:  res.ExitCode,
					OOMKilled: res.OOMKilled,
					Stdout:    res.Stdout,
					Stderr:    res.Stderr,
				}
				if err := writeJSON(cmd.OutOrStdout(), out); err != nil {
					return err
				}
			}
			if res.ExitCode != nil && *res.ExitCode != 0 {
				return &exitError{code: *res.ExitCode}
			}
			if res.State != string(gen.Done) && res.ExitCode == nil {
				return &exitError{code: 1}
			}
			return nil
		},
	}
	fs := cmd.Flags()
	fs.BoolVarP(&detach, "detach", "d", false, "Start execution and print exec ID without waiting")
	fs.StringVar(&cwd, "cwd", "", "Working directory inside the sandbox")
	fs.StringVar(&timeoutSpec, "timeout", "", "Command timeout (e.g. 60s, 10m)")
	fs.StringArrayVar(&envPairs, "env", nil, "Environment variable KEY=VALUE (repeatable)")
	fs.StringVar(&user, "user", "", "Guest OS username")
	fs.StringVar(&idempotencyKey, "idempotency-key", "", "Idempotency-Key for safe retries")
	fs.BoolVar(&asJSON, "json", false, "Output execution result as JSON")
	return cmd
}

func boxLogsCmd(a *app) *cobra.Command {
	var (
		follow bool
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "logs [flags] <EXEC_ID>",
		Short: "Fetch or follow stdout/stderr logs of an execution",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			execID := args[0]
			var stdoutSince, stderrSince int64
			var stdoutBuf, stderrBuf bytes.Buffer
			var last gen.ExecOutputResponse
			for {
				waitS := 0.0
				if follow {
					waitS = 25.0
				}
				page, err := c.GetExecOutput(cmd.Context(), execID, stdoutSince, stderrSince, waitS)
				if err != nil {
					return err
				}
				last = page
				for _, seg := range page.Stdout.Segments {
					if asJSON {
						stdoutBuf.WriteString(seg.Data)
					} else if _, err := io.WriteString(cmd.OutOrStdout(), seg.Data); err != nil {
						return err
					}
				}
				for _, seg := range page.Stderr.Segments {
					if asJSON {
						stderrBuf.WriteString(seg.Data)
					} else if _, err := io.WriteString(cmd.ErrOrStderr(), seg.Data); err != nil {
						return err
					}
				}
				advanced := page.Stdout.NextSince > stdoutSince || page.Stderr.NextSince > stderrSince
				stdoutSince = page.Stdout.NextSince
				stderrSince = page.Stderr.NextSince

				if page.OutputComplete || (!follow && !advanced) {
					break
				}
			}
			if asJSON {
				out := struct {
					Exec           gen.ExecResponse `json:"exec"`
					OutputComplete bool             `json:"output_complete"`
					Stdout         string           `json:"stdout"`
					Stderr         string           `json:"stderr"`
				}{
					Exec:           last.Exec,
					OutputComplete: last.OutputComplete,
					Stdout:         stdoutBuf.String(),
					Stderr:         stderrBuf.String(),
				}
				return writeJSON(cmd.OutOrStdout(), out)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Stream logs until the execution finishes")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output logs and execution metadata as JSON")
	return cmd
}

func boxUploadCmd(a *app) *cobra.Command {
	var (
		modeStr string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "upload [flags] <BOX> <LOCAL> <REMOTE>",
		Short: "Upload a local file to a sandbox with SHA-256 verification",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			boxID, localPath, remotePath := args[0], args[1], args[2]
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
			opts := []rsibox.UploadOption{
				rsibox.WithFileSize(info.Size()),
				rsibox.WithFilename(filepath.Base(localPath)),
			}
			if modeStr != "" {
				parsed, err := strconv.ParseInt(modeStr, 8, 32)
				if err != nil || parsed < 0 || parsed > 0o777 {
					return fmt.Errorf("invalid --mode %q (expected octal permissions like 0644 or 755)", modeStr)
				}
				opts = append(opts, rsibox.WithFileMode(int(parsed)))
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			receipt, err := c.UploadFile(cmd.Context(), boxID, remotePath, f, opts...)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), receipt)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Uploaded %d bytes (sha256=%s) -> %s\n", receipt.Size, receipt.Sha256, remotePath)
			return err
		},
	}
	cmd.Flags().StringVar(&modeStr, "mode", "", "POSIX octal file mode (e.g. 0644, 0755)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output upload receipt as JSON")
	return cmd
}

func boxDownloadCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "download <BOX> <REMOTE> <LOCAL>",
		Short: "Download a file from a sandbox with SHA-256 receipt verification",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			boxID, remotePath, localPath := args[0], args[1], args[2]
			dir := filepath.Dir(localPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			tmp, err := os.CreateTemp(dir, ".rsibox-download-*")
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
			receipt, err := c.DownloadFile(cmd.Context(), boxID, remotePath, tmp)
			if err != nil {
				_ = tmp.Close()
				return err
			}
			if err := tmp.Close(); err != nil {
				return err
			}
			if err := os.Rename(tmpPath, localPath); err != nil {
				return err
			}
			cleanup = false
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), receipt)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Downloaded %d bytes (sha256=%s) -> %s\n", receipt.Size, receipt.Sha256, localPath)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output download receipt as JSON")
	return cmd
}

func boxNetworkCmd(a *app) *cobra.Command {
	var (
		network    string
		allowHosts []string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "network <BOX>",
		Short: "Update live egress network policy for a running sandbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := gen.SandboxNetworkMode(network)
			if mode != gen.Gateway && mode != gen.None {
				return errors.New("--network must be gateway or none")
			}
			req := gen.SandboxNetworkRequest{Network: mode}
			if mode == gen.Gateway && cmd.Flags().Changed("allow-host") {
				req.AllowedHosts = &allowHosts
			} else if mode == gen.None {
				empty := []string{}
				req.AllowedHosts = &empty
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.SetSandboxNetwork(cmd.Context(), args[0], req, 25.0)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			hosts := "all"
			if res.Network == gen.None {
				hosts = "none"
			} else if len(res.AllowedHosts) > 0 {
				hosts = strings.Join(res.AllowedHosts, ", ")
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", res.SandboxId, res.Network, hosts)
			return err
		},
	}
	cmd.Flags().StringVar(&network, "network", "", "Target network mode: gateway or none (required)")
	_ = cmd.MarkFlagRequired("network")
	cmd.Flags().StringArrayVar(&allowHosts, "allow-host", nil, "Allowed egress hostname pattern (repeatable)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output network policy response as JSON")
	return cmd
}

func boxPackageSetCmd(a *app) *cobra.Command {
	var timeoutSpec string
	cmd := &cobra.Command{
		Use:       "package-set <BOX> <gpu|docker>",
		Short:     "Install a base package set inside a running sandbox-vm",
		Args:      cobra.ExactArgs(2),
		ValidArgs: []string{"gpu", "docker", "accelerator"},
		RunE: func(cmd *cobra.Command, args []string) error {
			boxID, preset := args[0], args[1]
			if preset != "gpu" && preset != "accelerator" && preset != "docker" {
				return fmt.Errorf("unsupported package set %q (expected gpu or docker)", preset)
			}
			timeoutS, err := parseTimeoutSeconds(timeoutSpec)
			if err != nil {
				return fmt.Errorf("--timeout: %w", err)
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.PackageSet(
				cmd.Context(),
				boxID,
				preset,
				rsibox.WithPackageSetTimeout(timeoutS),
				rsibox.WithPackageSetStdout(cmd.OutOrStdout()),
				rsibox.WithPackageSetStderr(cmd.ErrOrStderr()),
			)
			if err != nil {
				return err
			}
			if res.ExitCode != nil && *res.ExitCode != 0 {
				return &exitError{code: *res.ExitCode}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&timeoutSpec, "timeout", "30m", "Install timeout (e.g. 30m)")
	return cmd
}

func boxQuiesceCmd(a *app) *cobra.Command {
	var asJSON bool
	var key string
	cmd := &cobra.Command{
		Use:   "quiesce <BOX>",
		Short: "Stop managed commands and containers and verify GPU idleness, keeping the VM and disk",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			var opts []rsibox.KeyedOption
			if cmd.Flags().Changed("idempotency-key") {
				opts = append(opts, rsibox.WithIdempotencyKey(key))
			}
			res, err := c.QuiesceSandbox(cmd.Context(), args[0], opts...)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", res.SandboxId, res.State)
			return err
		},
	}
	cmd.Flags().StringVar(&key, "idempotency-key", "", "Reuse this key when retrying an uncertain quiesce")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output execution metadata as JSON")
	return cmd
}

func boxStopCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "stop <BOX>",
		Short: "Stop a sandbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.StopSandbox(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", res.SandboxId, res.State)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output stop response as JSON")
	return cmd
}
