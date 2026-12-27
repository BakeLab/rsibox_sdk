package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"os/signal"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
	"github.com/spf13/cobra"
)

//go:embed jupyter_remote.sh
var jupyterRemoteScript string

const (
	defaultJupyterPort       = 8888
	defaultJupyterWorkspace  = "/root/workspace"
	defaultJupyterCores      = 2
	defaultJupyterMemoryMiB  = 4096
	defaultJupyterDiskMiB    = 51200
	defaultJupyterLife       = "24h"
	jupyterBootstrapTimeoutS = 600
	jupyterReadyPrefix       = "RSIBOX_JUPYTER_READY "
)

var (
	jupyterTokenRe         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	jupyterQueryTokenRe    = regexp.MustCompile(`(?i)([?&]token=)([^&\s"']+)`)
	jupyterKVTokenRe       = regexp.MustCompile(`(?i)(token["']?\s*[:=]\s*["']?)([A-Za-z0-9._-]{8,})`)
	jupyterAuthHeaderTokRe = regexp.MustCompile(`(?i)(Authorization:\s*(?:Bearer|token)\s+)(\S+)`)
	jupyterBrowserOp       = openLocalBrowser
)

type jupyterReadyPayload struct {
	Token  string `json:"token"`
	Reused bool   `json:"reused"`
}

type jupyterOutput struct {
	BoxID      string `json:"box_id"`
	URL        string `json:"url"`
	WSURL      string `json:"ws_url"`
	BrowserURL string `json:"browser_url"`
	Token      string `json:"token"`
	LocalPort  int    `json:"local_port"`
	RemotePort int    `json:"remote_port"`
	Region     string `json:"region,omitempty"`
	Workspace  string `json:"workspace"`
	Mode       string `json:"mode"`
	Transport  string `json:"transport,omitempty"`
	Created    bool   `json:"created"`
	Reused     bool   `json:"reused"`
}

var jupyterCreateOnlyFlags = []string{
	"name", "gpu", "accelerator", "cores", "memory", "disk", "life", "network", "idempotency-key",
}

func jupyterCommand(a *app) *cobra.Command {
	var (
		name           string
		gpu            string
		accelerator    string
		cores          int
		memorySpec     string
		diskSpec       string
		life           string
		network        string
		idempotencyKey string
		port           int
		localPort      int
		workspace      string
		pythonPath     string
		labUI          bool
		noInstall      bool
		noBrowser      bool
		asJSON         bool
		transport      string
		connectTimeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "jupyter [sandbox-id]",
		Short: "Start or attach to a Jupyter server in a sandbox over a private port",
		Long: "Create a Linux sandbox or attach to an existing running sandbox, bootstrap\n" +
			"Jupyter (headless jupyter-server or full --lab UI), and forward it to a\n" +
			"local 127.0.0.1 port over an authenticated, certificate-pinned node\n" +
			"connection. Works with both network=gateway and network=none. Exiting\n" +
			"closes the local forward without stopping the sandbox.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if port < 1 || port > 65535 {
				return fmt.Errorf("--port must be between 1 and 65535 (got %d)", port)
			}
			if localPort < 0 || localPort > 65535 {
				return fmt.Errorf("--local-port must be between 0 and 65535 (got %d)", localPort)
			}
			if connectTimeout <= 0 || connectTimeout > 60*time.Second {
				return fmt.Errorf("--connect-timeout must be greater than 0 and at most 60s (got %s)", connectTimeout)
			}
			if err := validateTransportFlag(transport); err != nil {
				return err
			}
			cleanedWorkspace, err := cleanJupyterAbsPath(workspace, "--workspace")
			if err != nil {
				return err
			}
			cleanedPython := ""
			if strings.TrimSpace(pythonPath) != "" {
				cleanedPython, err = cleanJupyterAbsPath(pythonPath, "--python")
				if err != nil {
					return err
				}
			}

			created := len(args) == 0
			var createReq gen.CreateSandboxRequest
			if !created {
				for _, f := range jupyterCreateOnlyFlags {
					if cmd.Flags().Changed(f) {
						return fmt.Errorf("--%s only applies when creating a new sandbox; omit sandbox-id", f)
					}
				}
			} else {
				if cmd.Flags().Changed("gpu") && cmd.Flags().Changed("accelerator") {
					return errors.New("cannot specify both --gpu and --accelerator")
				}
				gpuSpec := gpu
				if gpuSpec == "" {
					gpuSpec = accelerator
				}
				var acc *gen.AcceleratorRequest
				if gpuSpec != "" {
					acc, err = parseAcceleratorSpec(gpuSpec)
					if err != nil {
						return err
					}
					if acc.Class != nil && *acc.Class == gen.Mps {
						return errors.New("jupyter requires Linux; class=mps requires macOS")
					}
				}
				if cores < 1 {
					return errors.New("--cores must be positive")
				}
				memMiB := int64(defaultJupyterMemoryMiB)
				if memorySpec != "" {
					memMiB, err = parseSizeMiB(memorySpec)
					if err != nil {
						return fmt.Errorf("--memory: %w", err)
					}
				}
				diskMiB := int64(defaultJupyterDiskMiB)
				if diskSpec != "" {
					diskMiB, err = parseSizeMiB(diskSpec)
					if err != nil {
						return fmt.Errorf("--disk: %w", err)
					}
				}
				netMode := gen.SandboxNetworkMode(network)
				if netMode != gen.Gateway && netMode != gen.None {
					return fmt.Errorf("invalid --network %q (expected gateway or none)", network)
				}
				rt := gen.SandboxVm
				boxName := strings.TrimSpace(name)
				if boxName == "" {
					boxName = "jupyter"
				}
				jName := "jupyter"
				jProto := gen.Http
				exposedPorts := []gen.SandboxExposedPort{{Port: port, Name: &jName, Protocol: &jProto}}
				createReq = gen.CreateSandboxRequest{
					Name: &boxName,
					Spec: &gen.SandboxSpecRequest{
						Runtime:      &rt,
						Network:      &netMode,
						Life:         &life,
						Cpu:          &gen.CpuRequest{Vcpus: &cores, MemoryMb: &memMiB},
						DiskMb:       &diskMiB,
						Accelerator:  acc,
						ExposedPorts: &exposedPorts,
					},
				}
			}

			c, err := a.client()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			diag := cmd.ErrOrStderr()
			var box gen.SandboxResponse
			if created {
				if !asJSON {
					_, _ = fmt.Fprintln(diag, "Creating sandbox…")
				}
				var keyOpts []rsibox.KeyedOption
				if idempotencyKey != "" {
					keyOpts = append(keyOpts, rsibox.WithIdempotencyKey(idempotencyKey))
				}
				box, err = c.CreateSandbox(ctx, createReq, keyOpts...)
				if err != nil {
					return err
				}
				if box.State != "running" {
					if !asJSON {
						_, _ = fmt.Fprintf(diag, "Waiting for sandbox %s…\n", box.Id)
					}
					box, err = c.WaitUntilRunning(ctx, box.Id)
					if err != nil {
						return err
					}
				}
			} else {
				boxID := strings.TrimSpace(args[0])
				box, err = c.GetSandbox(ctx, boxID)
				if err != nil {
					return err
				}
				if slices.Contains([]string{"requested", "queued", "scheduled", "creating", "starting"}, box.State) {
					if !asJSON {
						_, _ = fmt.Fprintf(diag, "Waiting for sandbox %s…\n", box.Id)
					}
					box, err = c.WaitUntilRunning(ctx, box.Id)
					if err != nil {
						return err
					}
				}
			}

			if box.State != "running" {
				return fmt.Errorf("sandbox %s is %s; jupyter requires a running sandbox", box.Id, box.State)
			}
			if box.Spec.Runtime != gen.SandboxVm {
				return errors.New("jupyter requires a Linux sandbox-vm sandbox")
			}

			if !asJSON {
				_, _ = fmt.Fprintf(diag, "Preparing Jupyter on %s…\n", box.Id)
			}
			installMode := "auto"
			if noInstall {
				installMode = "no-install"
			}
			serverKind := "server"
			if labUI {
				serverKind = "lab"
			}
			ready, err := bootstrapRemoteJupyter(ctx, c, box.Id, port, cleanedWorkspace, installMode, serverKind, cleanedPython)
			if err != nil {
				return fmt.Errorf("jupyter setup for %s: %w (sandbox remains running; stop with '%s box stop %s')",
					box.Id, err, invokedName(), box.Id)
			}

			if transport != "private" {
				jName, jProto := "jupyter", gen.Http
				if err := ensureSandboxPortsExposed(ctx, c, box, []gen.SandboxExposedPort{{Port: port, Name: &jName, Protocol: &jProto}}); err != nil && transport == "p2p" {
					return fmt.Errorf("expose jupyter port on %s: %w (sandbox remains running)", box.Id, err)
				}
			}

			active, err := openSandboxForwards(ctx, c, box.Id, []portMapping{{localPort, port}}, connectTimeout, transport)
			if err != nil {
				return fmt.Errorf("connect jupyter port on %s: %w (sandbox remains running)", box.Id, err)
			}
			defer func() { _ = active.closeFn() }()
			fwd := active.items[0]

			baseURL := fwd.URL
			wsURL := "ws://" + strings.TrimPrefix(fwd.URL, "http://")
			browserPath := "/?token=" + ready.Token
			if labUI {
				browserPath = "/lab?token=" + ready.Token
			}
			browserURL := baseURL + browserPath

			region := ""
			if box.Region != nil {
				region = strings.TrimSpace(*box.Region)
			}
			outPayload := jupyterOutput{
				BoxID:      box.Id,
				URL:        baseURL,
				WSURL:      wsURL,
				BrowserURL: browserURL,
				Token:      ready.Token,
				LocalPort:  fwd.LocalPort,
				RemotePort: port,
				Region:     region,
				Workspace:  cleanedWorkspace,
				Mode:       serverKind,
				Transport:  active.transport,
				Created:    created,
				Reused:     ready.Reused,
			}

			if asJSON {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(outPayload); err != nil {
					return err
				}
			} else {
				statusMsg := "Jupyter ready"
				if ready.Reused {
					statusMsg = "Jupyter ready (reused existing server)"
				}
				_, _ = fmt.Fprintf(diag, "%s on %s (forwarding %s -> %s:%d via %s)\n", statusMsg, box.Id, baseURL, box.Id, port, active.transport)
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), browserURL); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(diag, "Press Ctrl-C to disconnect. The sandbox keeps running.\nStop: %s box stop %s\n", invokedName(), box.Id)
				if !noBrowser {
					if err := jupyterBrowserOp(browserURL); err != nil {
						_, _ = fmt.Fprintf(diag, "Could not open browser: %v. Open the printed URL manually.\n", err)
					}
				}
			}

			select {
			case <-ctx.Done():
			case <-active.done:
			}
			if err := active.closeFn(); err != nil {
				return err
			}
			if bgErr := active.checkFn(); bgErr != nil {
				_, _ = fmt.Fprintf(diag, "warning: last connection error: %v\n", bgErr)
			}
			return nil
		},
	}

	fs := cmd.Flags()
	fs.StringVar(&name, "name", "jupyter", "name for a new sandbox")
	fs.StringVar(&gpu, "gpu", "", "GPU specification for a new sandbox (e.g. class=cuda:1 or model:1)")
	fs.StringVar(&accelerator, "accelerator", "", "alias for --gpu")
	fs.IntVar(&cores, "cores", defaultJupyterCores, "vCPU count for a new sandbox")
	fs.StringVar(&memorySpec, "memory", "", "memory size for a new sandbox (e.g. 4GiB, 16GiB; default 4GiB)")
	fs.StringVar(&diskSpec, "disk", "", "disk size for a new sandbox (e.g. 50GiB, 100GB; default 50GiB)")
	fs.StringVar(&life, "life", defaultJupyterLife, "lifetime for a new sandbox")
	fs.StringVar(&network, "network", string(gen.Gateway), "network mode for a new sandbox (gateway or none)")
	fs.StringVar(&idempotencyKey, "idempotency-key", "", "idempotency key for creating a new sandbox")
	fs.IntVar(&port, "port", defaultJupyterPort, "guest loopback TCP port for Jupyter")
	fs.IntVar(&localPort, "local-port", 0, "local 127.0.0.1 TCP port (0 selects a free port)")
	fs.StringVar(&workspace, "workspace", defaultJupyterWorkspace, "Jupyter root directory inside the sandbox")
	fs.StringVar(&pythonPath, "python", "", "absolute guest Python interpreter path (e.g. /root/.venv/bin/python)")
	fs.BoolVar(&labUI, "lab", false, "install and run full JupyterLab web UI instead of headless jupyter-server")
	fs.BoolVar(&noInstall, "no-install", false, "fail instead of installing Jupyter packages when missing")
	fs.BoolVar(&noBrowser, "no-browser", false, "print the local Jupyter URL without opening a browser")
	fs.BoolVar(&asJSON, "json", false, "print connection metadata as a JSON line")
	fs.StringVar(&transport, "transport", "auto", "transport mode: auto, p2p, or private")
	fs.DurationVar(&connectTimeout, "connect-timeout", 20*time.Second, "per-connection ticket and handshake timeout (up to 60s)")
	return cmd
}

func cleanJupyterAbsPath(raw, flagName string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\\\x00\r\n") {
		return "", fmt.Errorf("%s must be a clean absolute POSIX path", flagName)
	}
	cleaned := path.Clean(raw)
	if !strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%s must be an absolute POSIX path", flagName)
	}
	return cleaned, nil
}

func generateJupyterToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate jupyter token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func redactJupyterTokens(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	s = jupyterQueryTokenRe.ReplaceAllString(s, "${1}[REDACTED]")
	s = jupyterAuthHeaderTokRe.ReplaceAllString(s, "${1}[REDACTED]")
	s = jupyterKVTokenRe.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

func bootstrapRemoteJupyter(
	ctx context.Context,
	c *rsibox.Client,
	sandboxID string,
	port int,
	workspace, installMode, serverKind, pythonPath string,
) (jupyterReadyPayload, error) {
	token, err := generateJupyterToken()
	if err != nil {
		return jupyterReadyPayload{}, err
	}
	timeoutS := jupyterBootstrapTimeoutS
	user := "root"
	cwd := "/"
	env := map[string]string{
		"HOME":                 "/root",
		"NO_COLOR":             "1",
		"RSIBOX_JUPYTER_TOKEN": token,
	}
	req := gen.ExecSandboxRequest{
		Cmd: []string{
			"sh", "-c", jupyterRemoteScript, "rsibox-jupyter",
			strconv.Itoa(port), workspace, installMode, serverKind, pythonPath,
		},
		User:     &user,
		Cwd:      &cwd,
		Env:      &env,
		TimeoutS: &timeoutS,
	}
	res, err := c.RunCommand(ctx, sandboxID, req)
	if err != nil {
		return jupyterReadyPayload{}, err
	}
	if res.ExitCode != nil && *res.ExitCode != 0 {
		detail := redactJupyterTokens(strings.TrimSpace(res.Stderr), token)
		if detail != "" {
			return jupyterReadyPayload{}, fmt.Errorf("jupyter bootstrap exited with code %d: %s", *res.ExitCode, detail)
		}
		return jupyterReadyPayload{}, fmt.Errorf("jupyter bootstrap exited with code %d", *res.ExitCode)
	}
	if res.State != string(gen.Done) {
		return jupyterReadyPayload{}, fmt.Errorf("jupyter bootstrap ended in state %q", res.State)
	}
	return parseJupyterReadyOutput(res.Stdout)
}

func parseJupyterReadyOutput(raw string) (jupyterReadyPayload, error) {
	var (
		found   bool
		payload jupyterReadyPayload
	)
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) > 64*1024 {
			return jupyterReadyPayload{}, errors.New("jupyter setup output line is too long")
		}
		body, ok := strings.CutPrefix(line, jupyterReadyPrefix)
		if !ok {
			continue
		}
		var parsed jupyterReadyPayload
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			return jupyterReadyPayload{}, fmt.Errorf("invalid jupyter readiness response: %w", err)
		}
		if !jupyterTokenRe.MatchString(parsed.Token) {
			return jupyterReadyPayload{}, errors.New("invalid jupyter authentication token in readiness response")
		}
		payload = parsed
		found = true
	}
	if !found {
		return jupyterReadyPayload{}, errors.New("jupyter server did not report readiness")
	}
	return payload, nil
}

func openLocalBrowser(rawURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	cmd.Env = sanitizedChildEnv()
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
