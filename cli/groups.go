package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	rsibox "github.com/BakeLab/inf_rsibox_sdk/go"
	"github.com/BakeLab/inf_rsibox_sdk/go/gen"
	"github.com/spf13/cobra"
)

func groupCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:     "group",
		Aliases: []string{"groups"},
		Short:   "Create and manage multi-node RSIBox sandbox groups",
	}
	root.AddCommand(
		groupCreateCmd(a),
		groupListCmd(a),
		groupGetCmd(a),
		groupExecCmd(a),
		groupStopCmd(a),
	)
	return root
}

func groupCreateCmd(a *app) *cobra.Command {
	var (
		name        string
		nodes       int
		role        string
		gpu         string
		accelerator string
		cores       int
		memorySpec  string
		diskSpec    string
		life        string
		region      string
		fabricGroup string
		failFast    bool
		specFile    string
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a multi-node sandbox group",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var req rsibox.CreateGroupRequest

			if specFile != "" {
				for _, conflict := range []string{"nodes", "role", "gpu", "accelerator", "cores", "memory", "disk", "life"} {
					if cmd.Flags().Changed(conflict) {
						return fmt.Errorf("cannot combine --spec-file with --%s", conflict)
					}
				}
				var raw []byte
				var err error
				if specFile == "-" {
					raw, err = io.ReadAll(cmd.InOrStdin())
				} else {
					raw, err = os.ReadFile(specFile)
				}
				if err != nil {
					return fmt.Errorf("read --spec-file: %w", err)
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return fmt.Errorf("parse --spec-file JSON: %w", err)
				}
				if cmd.Flags().Changed("name") {
					req.Name = name
				}
				if cmd.Flags().Changed("region") {
					req.Region = region
				}
				if cmd.Flags().Changed("fabric-group") {
					req.FabricGroup = fabricGroup
				}
				if cmd.Flags().Changed("fail-fast") {
					req.FailFast = rsibox.Ptr(failFast)
				}
				if len(req.Roles) == 0 {
					return errors.New("--spec-file must define at least one role")
				}
			} else {
				if nodes < 1 {
					return errors.New("--nodes must be at least 1 (or pass --spec-file)")
				}
				if cmd.Flags().Changed("gpu") && cmd.Flags().Changed("accelerator") {
					return errors.New("cannot specify both --gpu and --accelerator")
				}
				gpuSpec := gpu
				if gpuSpec == "" {
					gpuSpec = accelerator
				}

				spec := gen.SandboxSpecRequest{}
				if gpuSpec != "" {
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

				roleName := strings.TrimSpace(role)
				if roleName == "" {
					roleName = "worker"
				}

				req = rsibox.CreateGroupRequest{
					Name:        name,
					Region:      region,
					FabricGroup: fabricGroup,
					Roles: []rsibox.GroupRoleSpec{
						{
							Role:  roleName,
							Count: nodes,
							Spec:  spec,
						},
					},
				}
				if cmd.Flags().Changed("fail-fast") {
					req.FailFast = rsibox.Ptr(failFast)
				}
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			group, err := c.CreateGroup(cmd.Context(), req)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), group)
			}
			return printGroupSummary(cmd.OutOrStdout(), group)
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&name, "name", "", "Group name")
	fs.IntVar(&nodes, "nodes", 0, "Number of homogeneous nodes in the group")
	fs.StringVar(&role, "role", "worker", "Role name when creating a homogeneous group with --nodes")
	fs.StringVar(&gpu, "gpu", "", "GPU spec per node: MODEL[:COUNT] or class=cuda|rocm|xpu|mps[:COUNT]")
	fs.StringVar(&accelerator, "accelerator", "", "Alias for --gpu")
	fs.IntVar(&cores, "cores", 0, "Number of vCPUs per node")
	fs.StringVar(&memorySpec, "memory", "", "Memory capacity per node (e.g. 8GiB, 4096MiB)")
	fs.StringVar(&diskSpec, "disk", "", "Disk capacity per node (e.g. 50GiB, 100GB)")
	fs.StringVar(&life, "life", "", "Sandbox lifetime from first running state (e.g. 30m, 2h, 24h)")
	fs.StringVar(&region, "region", "", "Target region")
	fs.StringVar(&fabricGroup, "fabric-group", "", "Target fabric communication group")
	fs.BoolVar(&failFast, "fail-fast", false, "Stop all group members if any member fails")
	fs.StringVar(&specFile, "spec-file", "", "Path to heterogeneous multi-role group spec JSON file (or - for stdin)")
	fs.BoolVar(&asJSON, "json", false, "Output group record as JSON")
	return cmd
}

func groupListCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List multi-node sandbox groups",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.ListGroups(cmd.Context(), a.project)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			rows := make([][]string, 0, len(res.Items))
			for _, g := range res.Items {
				created := "-"
				if g.CreatedMs > 0 {
					created = time.UnixMilli(g.CreatedMs).UTC().Format(time.RFC3339)
				}
				rows = append(rows, []string{
					g.GroupID,
					dash(g.Name),
					dash(g.FabricGroup),
					strconv.Itoa(g.WorldSize),
					formatGroupMaster(g.MasterAddr, g.MasterPort),
					created,
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"GROUP ID", "NAME", "FABRIC GROUP", "WORLD SIZE", "MASTER", "CREATED"}, rows)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output groups as JSON")
	return cmd
}

func groupGetCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "get <GROUP_ID>",
		Short: "Show details and members for a sandbox group",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			group, err := c.GetGroup(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), group)
			}
			return printGroupSummary(cmd.OutOrStdout(), group)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output group record as JSON")
	return cmd
}

func groupExecCmd(a *app) *cobra.Command {
	var (
		all         bool
		rank        int
		role        string
		cwd         string
		timeoutSpec string
		envPairs    []string
		user        string
	)
	cmd := &cobra.Command{
		Use:   "exec [flags] <GROUP_ID> -- <CMD...>",
		Short: "Execute a command in parallel across selected group members",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			groupID := args[0]
			command := args[1:]

			hasAll := cmd.Flags().Changed("all") && all
			hasRank := cmd.Flags().Changed("rank")
			hasRole := cmd.Flags().Changed("role") && strings.TrimSpace(role) != ""
			selectorCount := 0
			if hasAll {
				selectorCount++
			}
			if hasRank {
				selectorCount++
			}
			if hasRole {
				selectorCount++
			}
			if selectorCount > 1 {
				return errors.New("specify at most one of --all, --rank, or --role")
			}
			if hasRank && rank < 0 {
				return errors.New("--rank must be non-negative")
			}

			var timeoutS *int
			if cmd.Flags().Changed("timeout") {
				t, err := parseTimeoutSeconds(timeoutSpec)
				if err != nil {
					return fmt.Errorf("--timeout: %w", err)
				}
				timeoutS = &t
			}

			extraEnv := make(map[string]string, len(envPairs))
			for _, pair := range envPairs {
				k, v, ok := strings.Cut(pair, "=")
				if !ok || k == "" {
					return fmt.Errorf("invalid --env %q (expected KEY=VALUE)", pair)
				}
				extraEnv[k] = v
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			group, err := c.GetGroup(cmd.Context(), groupID)
			if err != nil {
				return err
			}

			selected := selectGroupPeers(group.Peers, hasRank, rank, hasRole, role)
			if len(selected) == 0 {
				return fmt.Errorf("no group members matched selector in group %s", groupID)
			}

			masterAddr := resolveGroupMasterAddr(group)
			masterPort := group.MasterPort
			if masterPort <= 0 {
				masterPort = 29500
			}

			type memberOutcome struct {
				peer     rsibox.GroupPeer
				exitCode int
				err      error
			}
			outcomes := make([]memberOutcome, len(selected))

			var outMu sync.Mutex
			var wg sync.WaitGroup
			for i, peer := range selected {
				wg.Add(1)
				go func(idx int, p rsibox.GroupPeer) {
					defer wg.Done()

					envMap := map[string]string{
						"RSIBOX_GROUP_ID":   group.GroupID,
						"RSIBOX_ROLE":       p.Role,
						"RSIBOX_RANK":       strconv.Itoa(p.Rank),
						"RSIBOX_WORLD_SIZE": strconv.Itoa(group.WorldSize),
						"MASTER_PORT":       strconv.Itoa(masterPort),
					}
					if masterAddr != "" {
						envMap["MASTER_ADDR"] = masterAddr
					}
					maps.Copy(envMap, extraEnv)

					req := gen.ExecSandboxRequest{
						Cmd: command,
						Env: &envMap,
					}
					if cwd != "" {
						req.Cwd = &cwd
					}
					if timeoutS != nil {
						req.TimeoutS = timeoutS
					}
					if user != "" {
						req.User = &user
					}

					prefix := fmt.Sprintf("[rank-%d] ", p.Rank)
					outW := newPrefixLineWriter(&outMu, cmd.OutOrStdout(), prefix)
					errW := newPrefixLineWriter(&outMu, cmd.ErrOrStderr(), prefix)

					res, runErr := c.RunCommand(
						cmd.Context(),
						p.SandboxID,
						req,
						rsibox.WithStdout(outW),
						rsibox.WithStderr(errW),
					)
					_ = outW.Flush()
					_ = errW.Flush()

					if runErr != nil {
						outcomes[idx] = memberOutcome{peer: p, exitCode: 1, err: runErr}
						return
					}
					code := 0
					if res.ExitCode != nil {
						code = *res.ExitCode
					} else if res.State != string(gen.Done) {
						code = 1
					}
					outcomes[idx] = memberOutcome{peer: p, exitCode: code}
				}(i, peer)
			}
			wg.Wait()

			var firstCode int
			var errMsgs []string
			for _, o := range outcomes {
				if o.err != nil {
					errMsgs = append(errMsgs, fmt.Sprintf("rank-%d (%s): %v", o.peer.Rank, o.peer.SandboxID, o.err))
					if firstCode == 0 {
						firstCode = 1
					}
					continue
				}
				if o.exitCode != 0 && firstCode == 0 {
					firstCode = o.exitCode
				}
			}
			if len(errMsgs) > 0 {
				return &exitError{
					code: firstCode,
					err:  errors.New(strings.Join(errMsgs, "; ")),
				}
			}
			if firstCode != 0 {
				return &exitError{code: firstCode}
			}
			return nil
		},
	}
	fs := cmd.Flags()
	fs.BoolVar(&all, "all", false, "Run on all group members (default when neither --rank nor --role is set)")
	fs.IntVar(&rank, "rank", -1, "Run only on the member with this rank")
	fs.StringVar(&role, "role", "", "Run only on members with this role")
	fs.StringVar(&cwd, "cwd", "", "Working directory inside each sandbox")
	fs.StringVar(&timeoutSpec, "timeout", "", "Command timeout (e.g. 60s, 10m)")
	fs.StringArrayVar(&envPairs, "env", nil, "Additional environment variable KEY=VALUE (repeatable)")
	fs.StringVar(&user, "user", "", "Guest OS username")
	return cmd
}

func groupStopCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "stop <GROUP_ID>",
		Short: "Stop all members of a sandbox group",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.DeleteGroup(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Results) == 0 {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Stopped group %s\n", res.GroupID)
				return err
			}
			rows := make([][]string, 0, len(res.Results))
			for _, r := range res.Results {
				errDetail := r.Error
				if r.Code != "" && r.Error != "" {
					errDetail = r.Code + ": " + r.Error
				} else if r.Code != "" {
					errDetail = r.Code
				}
				rows = append(rows, []string{
					r.SandboxID,
					dash(r.State),
					dash(errDetail),
				})
			}
			return writeTable(cmd.OutOrStdout(), []string{"BOX ID", "STATE", "ERROR"}, rows)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output stop results as JSON")
	return cmd
}

func formatGroupMaster(addr *string, port int) string {
	host := strings.TrimSpace(derefStr(addr))
	if host != "" && port > 0 {
		return fmt.Sprintf("%s:%d", host, port)
	}
	if host != "" {
		return host
	}
	if port > 0 {
		return fmt.Sprintf("-:%d", port)
	}
	return "-"
}

func resolveGroupMasterAddr(group rsibox.GroupResponse) string {
	if addr := strings.TrimSpace(derefStr(group.MasterAddr)); addr != "" {
		return addr
	}
	for _, p := range group.Peers {
		if p.Rank == 0 {
			if ip := strings.TrimSpace(derefStr(p.FabricIP)); ip != "" {
				return ip
			}
		}
	}
	return ""
}

func selectGroupPeers(peers []rsibox.GroupPeer, hasRank bool, rank int, hasRole bool, role string) []rsibox.GroupPeer {
	selected := make([]rsibox.GroupPeer, 0, len(peers))
	for _, p := range peers {
		if hasRank && p.Rank != rank {
			continue
		}
		if hasRole && p.Role != role {
			continue
		}
		selected = append(selected, p)
	}
	slices.SortFunc(selected, func(a, b rsibox.GroupPeer) int {
		if a.Rank != b.Rank {
			return a.Rank - b.Rank
		}
		return strings.Compare(a.SandboxID, b.SandboxID)
	})
	return selected
}

func printGroupSummary(w io.Writer, group rsibox.GroupResponse) error {
	pairs := [][2]string{
		{"Group ID", group.GroupID},
		{"Name", dash(group.Name)},
		{"Fabric Group", dash(group.FabricGroup)},
		{"World Size", strconv.Itoa(group.WorldSize)},
		{"Master", formatGroupMaster(group.MasterAddr, group.MasterPort)},
		{"Fail Fast", strconv.FormatBool(group.FailFast)},
	}
	if group.CreatedMs > 0 {
		pairs = append(pairs, [2]string{"Created", time.UnixMilli(group.CreatedMs).UTC().Format(time.RFC3339)})
	}
	if err := writeKeyValues(w, pairs); err != nil {
		return err
	}

	stateByID := make(map[string]string, len(group.Members))
	for _, m := range group.Members {
		stateByID[m.Id] = m.State
	}

	peers := slices.Clone(group.Peers)
	slices.SortFunc(peers, func(a, b rsibox.GroupPeer) int {
		if a.Rank != b.Rank {
			return a.Rank - b.Rank
		}
		return strings.Compare(a.SandboxID, b.SandboxID)
	})

	rows := make([][]string, 0, max(len(peers), len(group.Members)))
	if len(peers) > 0 {
		for _, p := range peers {
			rows = append(rows, []string{
				strconv.Itoa(p.Rank),
				dash(p.Role),
				p.SandboxID,
				dash(derefStr(p.FabricIP)),
				dash(stateByID[p.SandboxID]),
			})
		}
	} else {
		for _, m := range group.Members {
			rows = append(rows, []string{
				"-",
				"-",
				m.Id,
				"-",
				dash(m.State),
			})
		}
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}
	return writeTable(w, []string{"RANK", "ROLE", "BOX ID", "FABRIC IP", "STATE"}, rows)
}

// prefixLineWriter prefixes each line written to it with a fixed prefix and
// synchronizes writes across goroutines using a shared mutex.
type prefixLineWriter struct {
	mu     *sync.Mutex
	dst    io.Writer
	prefix []byte
	buf    bytes.Buffer
}

func newPrefixLineWriter(mu *sync.Mutex, dst io.Writer, prefix string) *prefixLineWriter {
	return &prefixLineWriter{
		mu:     mu,
		dst:    dst,
		prefix: []byte(prefix),
	}
}

func (w *prefixLineWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := make([]byte, idx+1)
		copy(line, data[:idx+1])
		w.buf.Next(idx + 1)

		w.mu.Lock()
		_, err := w.dst.Write(append(slices.Clone(w.prefix), line...))
		w.mu.Unlock()
		if err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (w *prefixLineWriter) Flush() error {
	if w.buf.Len() == 0 {
		return nil
	}
	rest := slices.Clone(w.buf.Bytes())
	w.buf.Reset()
	line := append(slices.Clone(w.prefix), rest...)
	line = append(line, '\n')

	w.mu.Lock()
	_, err := w.dst.Write(line)
	w.mu.Unlock()
	return err
}
