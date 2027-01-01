package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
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

var acceleratorArchRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

func parseAcceleratorSpec(raw string) (*gen.AcceleratorRequest, error) {
	return parseAcceleratorSpecWithMinCount(raw, 1)
}

func parseAcceleratorSpecWithMinCount(raw string, minCount int) (*gen.AcceleratorRequest, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	count := 1
	target := s
	if idx := strings.LastIndex(s, ":"); idx != -1 {
		n, err := strconv.Atoi(s[idx+1:])
		if err != nil || n < minCount {
			return nil, fmt.Errorf("invalid GPU count in %q", raw)
		}
		count = n
		target = s[:idx]
	}
	if strings.Contains(target, "=") || strings.Contains(target, ",") {
		var (
			cls   gen.AcceleratorClass
			arch  string
			model string
		)
		for _, part := range strings.Split(target, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, fmt.Errorf("invalid GPU spec %q", raw)
			}
			k, v, ok := strings.Cut(part, "=")
			if !ok {
				return nil, fmt.Errorf("invalid GPU spec %q (expected key=value pairs such as class=cuda,arch=sm120:1)", raw)
			}
			key := strings.ToLower(strings.TrimSpace(k))
			val := strings.TrimSpace(v)
			switch key {
			case "class":
				if cls != "" {
					return nil, fmt.Errorf("duplicate class in GPU spec %q", raw)
				}
				c := gen.AcceleratorClass(strings.ToLower(val))
				switch c {
				case gen.Cuda, gen.Rocm, gen.Xpu, gen.Mps:
					cls = c
				default:
					return nil, fmt.Errorf("unsupported GPU class %q (expected cuda, rocm, xpu, or mps)", c)
				}
			case "arch":
				if arch != "" {
					return nil, fmt.Errorf("duplicate arch in GPU spec %q", raw)
				}
				a := strings.ToLower(val)
				if !acceleratorArchRe.MatchString(a) {
					return nil, fmt.Errorf("invalid GPU arch %q (expected lowercase alphanumeric pattern like sm120, sm89, gfx1201, or xe2)", val)
				}
				arch = a
			case "model":
				if model != "" {
					return nil, fmt.Errorf("duplicate model in GPU spec %q", raw)
				}
				if val == "" {
					return nil, fmt.Errorf("invalid GPU spec %q: model cannot be empty", raw)
				}
				model = val
			default:
				return nil, fmt.Errorf("unsupported GPU spec key %q in %q (expected class, arch, or model)", key, raw)
			}
		}
		if model != "" && (cls != "" || arch != "") {
			return nil, fmt.Errorf("invalid GPU spec %q: model is mutually exclusive with class and arch", raw)
		}
		if arch != "" && cls == "" {
			return nil, fmt.Errorf("invalid GPU spec %q: arch requires class (e.g. class=cuda,arch=%s:%d)", raw, arch, count)
		}
		if model != "" {
			return &gen.AcceleratorRequest{Model: &model, Count: &count}, nil
		}
		if cls == "" {
			return nil, fmt.Errorf("invalid GPU spec %q", raw)
		}
		req := &gen.AcceleratorRequest{Class: &cls, Count: &count}
		if arch != "" {
			req.Arch = &arch
		}
		return req, nil
	}
	if target == "" {
		return nil, fmt.Errorf("invalid GPU spec %q", raw)
	}
	return &gen.AcceleratorRequest{Model: &target, Count: &count}, nil
}

type s3MountSpec struct {
	Bucket    string
	Prefix    string
	MountPath string
	ReadOnly  bool
}

func (m s3MountSpec) SourceURI() string {
	if m.Prefix != "" {
		return "s3://" + m.Bucket + "/" + m.Prefix
	}
	return "s3://" + m.Bucket
}

type s3MountOptions struct {
	Endpoint string
	Region   string
	CacheDir string
}

var (
	s3BucketPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	s3RegionPattern   = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)
	volumeIDPattern   = regexp.MustCompile(`^vol_[A-Za-z0-9]{8,48}$`)
	snapshotIDPattern = regexp.MustCompile(`^snp_[A-Za-z0-9]{8,48}$`)
)

func parseVolumeMountSpec(raw string) (gen.SandboxVolumeMount, error) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return gen.SandboxVolumeMount{}, fmt.Errorf("invalid --storage %q (expected VOLUME_ID:MOUNT_PATH[:ro|rw|shared_rw])", raw)
	}
	volID := strings.TrimSpace(parts[0])
	if !volumeIDPattern.MatchString(volID) {
		return gen.SandboxVolumeMount{}, fmt.Errorf("invalid storage ID %q in --storage %q (expected vol_...)", volID, raw)
	}
	mountPath, err := validateGuestAbsPath(strings.TrimSpace(parts[1]), "--storage mount path")
	if err != nil {
		return gen.SandboxVolumeMount{}, err
	}
	mount := gen.SandboxVolumeMount{
		VolumeId:  volID,
		MountPath: mountPath,
	}
	if len(parts) == 3 {
		switch strings.TrimSpace(parts[2]) {
		case "ro":
			mount.ReadOnly = rsibox.Ptr(true)
		case "rw":
			// Default is read-write.
		case "shared_rw":
			mount.ReadOnly = rsibox.Ptr(false)
			mount.SharedRw = rsibox.Ptr(true)
		default:
			return gen.SandboxVolumeMount{}, fmt.Errorf("invalid --storage mode %q in %q (expected ro, rw, or shared_rw)", parts[2], raw)
		}
	}
	return mount, nil
}

func hasUnsafeShellChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return true
		}
		switch c {
		case ';', '&', '|', '$', '`', '(', ')', '<', '>', '\'', '"', '\\', '!', '*', '?', '[', ']', '{', '}', '~', '#':
			return true
		}
	}
	return false
}

func validateGuestAbsPath(raw, label string) (string, error) {
	if raw == "" || !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%s %q must be an absolute guest path", label, raw)
	}
	if hasUnsafeShellChars(raw) {
		return "", fmt.Errorf("%s %q contains invalid characters", label, raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%s %q must be a clean absolute path without . or .. segments", label, raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" {
		return "", fmt.Errorf("%s cannot be \"/\"", label)
	}
	return cleaned, nil
}

func parseS3MountSpec(raw string) (s3MountSpec, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "s3://") {
		return s3MountSpec{}, fmt.Errorf("invalid --s3-mount %q (expected s3://<bucket>[/<prefix>]:<guest_mount_path>[:ro|rw])", raw)
	}
	rest := strings.TrimPrefix(s, "s3://")
	parts := strings.Split(rest, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return s3MountSpec{}, fmt.Errorf("invalid --s3-mount %q (expected s3://<bucket>[/<prefix>]:<guest_mount_path>[:ro|rw])", raw)
	}
	source, mountRaw := parts[0], parts[1]
	readOnly := true
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			readOnly = true
		case "rw":
			readOnly = false
		default:
			return s3MountSpec{}, fmt.Errorf("invalid --s3-mount mode %q in %q (expected ro or rw)", parts[2], raw)
		}
	}

	bucket, prefix, _ := strings.Cut(source, "/")
	if !s3BucketPattern.MatchString(bucket) || strings.Contains(bucket, "..") {
		return s3MountSpec{}, fmt.Errorf("invalid S3 bucket name %q in --s3-mount %q", bucket, raw)
	}
	if prefix != "" {
		if strings.HasPrefix(prefix, "/") || hasUnsafeShellChars(prefix) {
			return s3MountSpec{}, fmt.Errorf("invalid S3 prefix %q in --s3-mount %q", prefix, raw)
		}
		for _, seg := range strings.Split(prefix, "/") {
			if seg == "." || seg == ".." {
				return s3MountSpec{}, fmt.Errorf("invalid S3 prefix %q in --s3-mount %q", prefix, raw)
			}
		}
	}

	mountPath, err := validateGuestAbsPath(mountRaw, "--s3-mount path")
	if err != nil {
		return s3MountSpec{}, err
	}

	return s3MountSpec{
		Bucket:    bucket,
		Prefix:    prefix,
		MountPath: mountPath,
		ReadOnly:  readOnly,
	}, nil
}

func validateS3MountOptions(endpoint, region, cacheDir string) (s3MountOptions, error) {
	opts := s3MountOptions{}
	endpoint = strings.TrimSpace(endpoint)
	if endpoint != "" {
		if hasUnsafeShellChars(endpoint) {
			return s3MountOptions{}, fmt.Errorf("invalid --s3-endpoint %q", endpoint)
		}
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return s3MountOptions{}, fmt.Errorf("invalid --s3-endpoint %q (expected http:// or https:// URL)", endpoint)
		}
		if u.User != nil {
			return s3MountOptions{}, errors.New("--s3-endpoint must not embed credentials; set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY in the environment")
		}
		opts.Endpoint = endpoint
	}

	region = strings.TrimSpace(region)
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	}
	if region != "" {
		if !s3RegionPattern.MatchString(region) {
			return s3MountOptions{}, fmt.Errorf("invalid --s3-region %q", region)
		}
		opts.Region = region
	}

	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir != "" {
		cleaned, err := validateGuestAbsPath(cacheDir, "--s3-cache")
		if err != nil {
			return s3MountOptions{}, err
		}
		opts.CacheDir = cleaned
	}
	return opts, nil
}

func s3CredentialsFromEnv() (map[string]string, error) {
	accessKey := os.Getenv("AWS_ACCESS_KEY_ID")
	secretKey := os.Getenv("AWS_SECRET_ACCESS_KEY")
	sessionToken := os.Getenv("AWS_SESSION_TOKEN")
	if (accessKey == "") != (secretKey == "") {
		return nil, errors.New("incomplete AWS credentials: both AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY must be set (or unset both for public buckets)")
	}
	if accessKey == "" {
		return nil, nil
	}
	env := map[string]string{
		"AWS_ACCESS_KEY_ID":     accessKey,
		"AWS_SECRET_ACCESS_KEY": secretKey,
	}
	if sessionToken != "" {
		env["AWS_SESSION_TOKEN"] = sessionToken
	}
	return env, nil
}

func buildS3MountExecRequest(m s3MountSpec, opts s3MountOptions, env map[string]string) gen.ExecSandboxRequest {
	mountArgs := []string{"mount-s3"}
	if m.ReadOnly {
		mountArgs = append(mountArgs, "--read-only")
	} else {
		mountArgs = append(mountArgs, "--allow-delete", "--allow-overwrite")
	}
	if m.Prefix != "" {
		mountArgs = append(mountArgs, "--prefix", m.Prefix)
	}
	if opts.Endpoint != "" {
		mountArgs = append(mountArgs, "--endpoint-url", opts.Endpoint)
	}
	if opts.Region != "" {
		mountArgs = append(mountArgs, "--region", opts.Region)
	}
	if opts.CacheDir != "" {
		mountArgs = append(mountArgs, "--cache", opts.CacheDir)
	}
	if len(env) == 0 {
		mountArgs = append(mountArgs, "--no-sign-request")
	}
	mountArgs = append(mountArgs, m.Bucket, m.MountPath)

	var cmd []string
	if opts.CacheDir != "" {
		cmd = append([]string{
			"sh", "-c",
			`mkdir -p "$1" "$2" && shift 2 && "$@"`,
			"rsibox-s3-mount",
			m.MountPath,
			opts.CacheDir,
		}, mountArgs...)
	} else {
		cmd = append([]string{
			"sh", "-c",
			`mkdir -p "$1" && shift && "$@"`,
			"rsibox-s3-mount",
			m.MountPath,
		}, mountArgs...)
	}

	timeoutS := 60
	req := gen.ExecSandboxRequest{
		Cmd:      cmd,
		TimeoutS: &timeoutS,
	}
	if len(env) > 0 {
		envCopy := make(map[string]string, len(env))
		for k, v := range env {
			envCopy[k] = v
		}
		req.Env = &envCopy
	}
	return req
}

func mountS3InSandbox(ctx context.Context, c *rsibox.Client, boxID string, mounts []s3MountSpec, opts s3MountOptions, env map[string]string) error {
	for _, m := range mounts {
		req := buildS3MountExecRequest(m, opts, env)
		res, err := c.RunCommand(ctx, boxID, req)
		if err != nil {
			return fmt.Errorf("sandbox %s created, but failed to mount %s at %s: %w", boxID, m.SourceURI(), m.MountPath, err)
		}
		if res.ExitCode != nil && *res.ExitCode != 0 {
			detail := strings.TrimSpace(res.Stderr)
			if detail == "" {
				detail = strings.TrimSpace(res.Stdout)
			}
			if *res.ExitCode == 127 || strings.Contains(detail, "mount-s3: not found") || strings.Contains(detail, "mount-s3: command not found") {
				return fmt.Errorf("sandbox %s created, but mount-s3 is not installed in the sandbox image (cannot mount %s at %s): install Mountpoint for Amazon S3 (mount-s3) in the guest image", boxID, m.SourceURI(), m.MountPath)
			}
			if detail != "" {
				return fmt.Errorf("sandbox %s created, but failed to mount %s at %s (exit %d): %s", boxID, m.SourceURI(), m.MountPath, *res.ExitCode, detail)
			}
			return fmt.Errorf("sandbox %s created, but failed to mount %s at %s (exit %d)", boxID, m.SourceURI(), m.MountPath, *res.ExitCode)
		}
		if res.State != string(gen.Done) && res.ExitCode == nil {
			return fmt.Errorf("sandbox %s created, but mount %s at %s ended in state %q", boxID, m.SourceURI(), m.MountPath, res.State)
		}
	}
	return nil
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
		boxExtendCmd(a),
		boxPackageSetCmd(a),
		boxExposeCmd(a),
		boxPortForwardCmd(a),
		boxQuiesceCmd(a),
		boxSnapshotCmd(a),
		boxStopCmd(a),
	)
	return root
}

func boxCreateCmd(a *app) *cobra.Command {
	var (
		name                      string
		snapshotID                string
		gpu                       string
		accelerator               string
		allowGPUDynamicAllocation bool
		recursive                 bool
		cores                     int
		memorySpec                string
		diskSpec                  string
		life                      string
		network                   string
		allowHosts                []string
		ingressPorts              []int
		ingressCIDRs              []string
		exposeSpecs               []string
		storageMounts             []string
		volumeMounts              []string
		s3Mounts                  []string
		s3Endpoint                string
		s3Region                  string
		s3Cache                   string
		idempotencyKey            string
		noWait                    bool
		asJSON                    bool
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new sandbox and wait until it is running",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec := &gen.SandboxSpecRequest{}
			if recursive {
				if network == string(gen.None) {
					return errors.New("--recursive requires network access to rsibox.ai")
				}
				spec.Recursive = rsibox.Ptr(true)
			}

			if cmd.Flags().Changed("gpu") && cmd.Flags().Changed("accelerator") {
				return errors.New("cannot specify both --gpu and --accelerator")
			}
			gpuSpec := gpu
			if gpuSpec == "" {
				gpuSpec = accelerator
			}
			interactiveGPU := isInteractiveGPUSelect(gpuSpec)
			if gpuSpec != "" && !interactiveGPU {
				minGPUCount := 1
				if allowGPUDynamicAllocation {
					minGPUCount = 0
				}
				acc, err := parseAcceleratorSpecWithMinCount(gpuSpec, minGPUCount)
				if err != nil {
					return err
				}
				spec.Accelerator = acc
			}
			if allowGPUDynamicAllocation {
				spec.AllowGpuDynamicAllocation = rsibox.Ptr(true)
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

			if len(exposeSpecs) > 0 {
				exposed, err := parseExposeSpecs(exposeSpecs)
				if err != nil {
					return err
				}
				spec.ExposedPorts = &exposed
			}

			allVolumeMounts := append(append([]string(nil), storageMounts...), volumeMounts...)
			if len(allVolumeMounts) > 0 {
				parsedVolumes := make([]gen.SandboxVolumeMount, 0, len(allVolumeMounts))
				seenVolIDs := make(map[string]struct{}, len(allVolumeMounts))
				seenPaths := make(map[string]struct{}, len(allVolumeMounts))
				for _, raw := range allVolumeMounts {
					m, err := parseVolumeMountSpec(raw)
					if err != nil {
						return err
					}
					if _, dup := seenVolIDs[m.VolumeId]; dup {
						return fmt.Errorf("duplicate --storage ID %q", m.VolumeId)
					}
					if _, dup := seenPaths[m.MountPath]; dup {
						return fmt.Errorf("duplicate --storage mount path %q", m.MountPath)
					}
					seenVolIDs[m.VolumeId] = struct{}{}
					seenPaths[m.MountPath] = struct{}{}
					parsedVolumes = append(parsedVolumes, m)
				}
				spec.VolumeMounts = &parsedVolumes
			}

			var (
				parsedS3Mounts []s3MountSpec
				s3Opts         s3MountOptions
				s3Env          map[string]string
			)
			if len(s3Mounts) > 0 {
				if noWait {
					return errors.New("--s3-mount cannot be used with --no-wait (sandbox must be running to mount S3)")
				}
				seenPaths := make(map[string]struct{}, len(s3Mounts))
				for _, raw := range s3Mounts {
					m, err := parseS3MountSpec(raw)
					if err != nil {
						return err
					}
					if _, dup := seenPaths[m.MountPath]; dup {
						return fmt.Errorf("duplicate --s3-mount guest path %q", m.MountPath)
					}
					seenPaths[m.MountPath] = struct{}{}
					parsedS3Mounts = append(parsedS3Mounts, m)
				}
				var err error
				s3Opts, err = validateS3MountOptions(s3Endpoint, s3Region, s3Cache)
				if err != nil {
					return err
				}
				s3Env, err = s3CredentialsFromEnv()
				if err != nil {
					return err
				}
			}

			if network == "" && (len(allowHosts) > 0 || len(ingressPorts) > 0 || len(parsedS3Mounts) > 0) {
				network = string(gen.Gateway)
			}
			if network != "" {
				mode := gen.SandboxNetworkMode(network)
				if mode != gen.Gateway && mode != gen.None {
					return fmt.Errorf("invalid --network %q (expected gateway or none)", network)
				}
				if len(parsedS3Mounts) > 0 && mode == gen.None {
					return errors.New("--s3-mount requires network access and cannot be used with --network none")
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
			if s := strings.TrimSpace(snapshotID); s != "" {
				if !snapshotIDPattern.MatchString(s) {
					return fmt.Errorf("invalid --snapshot %q (expected snp_...)", snapshotID)
				}
				req.SnapshotId = &s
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
			if len(parsedS3Mounts) > 0 {
				if err := mountS3InSandbox(cmd.Context(), c, box.Id, parsedS3Mounts, s3Opts, s3Env); err != nil {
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
	fs.StringVar(&snapshotID, "snapshot", "", "Restore sandbox disk from a ready snapshot ID (snp_...)")
	fs.StringVar(&gpu, "gpu", "", "GPU spec: MODEL[:COUNT], class=cuda|rocm|xpu|mps[,arch=ARCH][:COUNT], or select (interactive)")
	fs.StringVar(&accelerator, "accelerator", "", "Alias for --gpu")
	fs.BoolVar(&recursive, "recursive", false, "Allow trusted processes in this Box to manage project compute and create billable Boxes as you")
	fs.BoolVar(&allowGPUDynamicAllocation, "allow-gpu-dynamic-allocation", false, "Allow attaching and detaching GPUs dynamically after the sandbox starts (fixed at creation)")
	fs.IntVar(&cores, "cores", 0, "Number of vCPUs")
	fs.StringVar(&memorySpec, "memory", "", "Memory capacity (e.g. 8GiB, 4096MiB)")
	fs.StringVar(&diskSpec, "disk", "", "Disk capacity (e.g. 50GiB, 100GB)")
	fs.StringVar(&life, "life", "", "Sandbox lifetime from first running state (e.g. 30m, 2h, 24h)")
	fs.StringVar(&network, "network", "", "Network mode: gateway or none")
	fs.StringArrayVar(&allowHosts, "allow-host", nil, "Allowed egress hostname pattern (repeatable)")
	fs.IntSliceVar(&ingressPorts, "ingress-port", nil, "Guest loopback TCP port exposed via TLS tunnel (repeatable)")
	fs.StringArrayVar(&ingressCIDRs, "ingress-allow-cidr", nil, "IPv4 CIDR allowed to access ingress ports (repeatable)")
	fs.StringArrayVar(&exposeSpecs, "expose", nil, "Expose guest TCP port for direct P2P access: PORT[:NAME][:tcp|http] (repeatable)")
	fs.StringArrayVar(&storageMounts, "storage", nil, "Mount persistent storage inside the guest: ID:MOUNT_PATH[:ro|rw|shared_rw] (repeatable)")
	fs.StringArrayVar(&volumeMounts, "volume", nil, "Alias for --storage")
	fs.StringArrayVar(&s3Mounts, "s3-mount", nil, "Mount an S3 bucket inside the guest via mount-s3: s3://<bucket>[/<prefix>]:<guest_mount_path>[:ro|rw] (repeatable)")
	fs.StringVar(&s3Endpoint, "s3-endpoint", "", "Custom S3-compatible endpoint URL for --s3-mount (e.g. Cloudflare R2, Aliyun OSS, MinIO)")
	fs.StringVar(&s3Region, "s3-region", "", "S3 region for --s3-mount (defaults to AWS_REGION / AWS_DEFAULT_REGION)")
	fs.StringVar(&s3Cache, "s3-cache", "", "Optional guest local cache directory passed as --cache to mount-s3")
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
		if arch := derefStr(acc.Arch); arch != "" {
			label += ",arch=" + arch
		}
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
				rsibox.WithFilename(filepath.Base(localPath)),
			}
			if info.Mode().IsRegular() {
				opts = append(opts, rsibox.WithFileSize(info.Size()))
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

func boxExtendCmd(a *app) *cobra.Command {
	var (
		duration          string
		expectedExpiresMs int64
		idempotencyKey    string
		asJSON            bool
	)
	cmd := &cobra.Command{
		Use:   "extend <BOX> [DURATION]",
		Short: "Extend the lifetime of a running sandbox",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			boxID := args[0]
			hasFlagDuration := cmd.Flags().Changed("duration")
			if len(args) == 2 && hasFlagDuration {
				return errors.New("cannot specify duration both as a positional argument and via --duration")
			}
			dur := duration
			if len(args) == 2 {
				dur = args[1]
			}
			dur = strings.TrimSpace(dur)
			if dur == "" {
				return errors.New("duration is required (pass a positional argument like '2h' or --duration)")
			}

			req := rsibox.ExtendSandboxRequest{Duration: dur}
			if cmd.Flags().Changed("expected-expires-ms") {
				if expectedExpiresMs <= 0 {
					return errors.New("--expected-expires-ms must be a positive Unix timestamp in milliseconds")
				}
				req.ExpectedExpiresMs = &expectedExpiresMs
			}

			var opts []rsibox.KeyedOption
			if cmd.Flags().Changed("idempotency-key") {
				opts = append(opts, rsibox.WithIdempotencyKey(idempotencyKey))
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			box, err := c.ExtendSandbox(cmd.Context(), boxID, req, opts...)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), box)
			}
			pairs := [][2]string{
				{"ID", box.Id},
				{"Name", dash(box.Name)},
				{"State", box.State},
			}
			if box.Spec.Life != nil && *box.Spec.Life != "" {
				pairs = append(pairs, [2]string{"Life", *box.Spec.Life})
			}
			if box.Spec.ExpiresMs != nil && *box.Spec.ExpiresMs > 0 {
				pairs = append(pairs, [2]string{"Expires", time.UnixMilli(*box.Spec.ExpiresMs).UTC().Format(time.RFC3339)})
			}
			return writeKeyValues(cmd.OutOrStdout(), pairs)
		},
	}
	fs := cmd.Flags()
	fs.StringVar(&duration, "duration", "", "Lifetime extension duration (e.g. 30m, 2h, 1d)")
	fs.Int64Var(&expectedExpiresMs, "expected-expires-ms", 0, "Expected current expiration timestamp in Unix milliseconds")
	fs.StringVar(&idempotencyKey, "idempotency-key", "", "Idempotency-Key for safe retries")
	fs.BoolVar(&asJSON, "json", false, "Output updated sandbox record as JSON")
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
