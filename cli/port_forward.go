package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
	"github.com/spf13/cobra"
)

var exposePortNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

func parseExposeSpec(raw string) (gen.SandboxExposedPort, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) < 1 || len(parts) > 3 {
		return gen.SandboxExposedPort{}, fmt.Errorf("invalid expose spec %q (expected PORT[:NAME][:tcp|http])", raw)
	}
	port, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || port < 1 || port > 65535 {
		return gen.SandboxExposedPort{}, fmt.Errorf("invalid expose port %q (expected 1-65535)", parts[0])
	}
	entry := gen.SandboxExposedPort{Port: port}
	if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
		name := strings.TrimSpace(parts[1])
		if !exposePortNameRe.MatchString(name) {
			return gen.SandboxExposedPort{}, fmt.Errorf("invalid expose name %q", name)
		}
		entry.Name = &name
	}
	if len(parts) == 3 && strings.TrimSpace(parts[2]) != "" {
		proto := gen.SandboxExposedPortProtocol(strings.TrimSpace(parts[2]))
		if proto != gen.Tcp && proto != gen.Http {
			return gen.SandboxExposedPort{}, fmt.Errorf("invalid expose protocol %q (expected tcp or http)", parts[2])
		}
		entry.Protocol = &proto
	}
	return entry, nil
}

func parseExposeSpecs(raws []string) ([]gen.SandboxExposedPort, error) {
	seen := make(map[int]struct{}, len(raws))
	out := make([]gen.SandboxExposedPort, 0, len(raws))
	for _, raw := range raws {
		entry, err := parseExposeSpec(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[entry.Port]; dup {
			return nil, fmt.Errorf("duplicate exposed port %d", entry.Port)
		}
		seen[entry.Port] = struct{}{}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b gen.SandboxExposedPort) int { return a.Port - b.Port })
	return out, nil
}

func sandboxExposedPorts(box gen.SandboxResponse) []gen.SandboxExposedPort {
	if box.ExposedPorts != nil {
		return *box.ExposedPorts
	}
	if box.Spec.ExposedPorts != nil {
		return *box.Spec.ExposedPorts
	}
	return nil
}

func ensureSandboxPortsExposed(ctx context.Context, c *rsibox.Client, box gen.SandboxResponse, add []gen.SandboxExposedPort) error {
	existing := slices.Clone(sandboxExposedPorts(box))
	have := make(map[int]struct{}, len(existing))
	for _, e := range existing {
		have[e.Port] = struct{}{}
	}
	changed := false
	for _, e := range add {
		if _, ok := have[e.Port]; !ok {
			existing = append(existing, e)
			have[e.Port] = struct{}{}
			changed = true
		}
	}
	if !changed {
		return nil
	}
	slices.SortFunc(existing, func(a, b gen.SandboxExposedPort) int { return a.Port - b.Port })
	_, err := c.SetSandboxExposedPorts(ctx, box.Id, existing)
	return err
}

func boxExposeCmd(a *app) *cobra.Command {
	var clear, asJSON bool
	cmd := &cobra.Command{
		Use:   "expose <sandbox-id> [port[:name][:tcp|http] ...]",
		Short: "View or replace exposed ports on a sandbox for direct P2P access",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sandboxID := strings.TrimSpace(args[0])
			if clear && len(args) > 1 {
				return errors.New("--clear cannot be combined with port arguments")
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			var box gen.SandboxResponse
			switch {
			case clear:
				box, err = c.SetSandboxExposedPorts(cmd.Context(), sandboxID, []gen.SandboxExposedPort{})
			case len(args) == 1:
				box, err = c.GetSandbox(cmd.Context(), sandboxID)
			default:
				ports, pErr := parseExposeSpecs(args[1:])
				if pErr != nil {
					return pErr
				}
				box, err = c.SetSandboxExposedPorts(cmd.Context(), sandboxID, ports)
			}
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), box)
			}
			ports := sandboxExposedPorts(box)
			if len(ports) == 0 {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s: no exposed ports\n", box.Id)
				return err
			}
			for _, p := range ports {
				name, proto := "-", "tcp"
				if p.Name != nil && *p.Name != "" {
					name = *p.Name
				}
				if p.Protocol != nil && *p.Protocol != "" {
					proto = string(*p.Protocol)
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%d\t%s\t%s\n", p.Port, name, proto); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&clear, "clear", false, "Unexpose all ports on the sandbox")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output sandbox record as JSON")
	return cmd
}

type portMapping struct{ localPort, remotePort int }

func parsePortForwardSpec(raw string) (localPort, remotePort int, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, errors.New("port specification is required (e.g. 8888 or 18888:8888)")
	}
	if localStr, remoteStr, hasColon := strings.Cut(s, ":"); hasColon {
		if strings.Contains(remoteStr, ":") {
			return 0, 0, fmt.Errorf("invalid port mapping %q (expected [LOCAL_PORT:]REMOTE_PORT)", raw)
		}
		lp, lerr := strconv.Atoi(strings.TrimSpace(localStr))
		rp, rerr := strconv.Atoi(strings.TrimSpace(remoteStr))
		if lerr != nil || lp < 0 || lp > 65535 || rerr != nil || rp < 1 || rp > 65535 {
			return 0, 0, fmt.Errorf("invalid port mapping %q (local 0-65535, remote 1-65535)", raw)
		}
		return lp, rp, nil
	}
	rp, rerr := strconv.Atoi(s)
	if rerr != nil || rp < 1 || rp > 65535 {
		return 0, 0, fmt.Errorf("invalid port %q (expected 1-65535)", raw)
	}
	return rp, rp, nil
}

type portForwardOutput struct {
	BoxID      string `json:"box_id"`
	LocalHost  string `json:"local_host"`
	LocalPort  int    `json:"local_port"`
	RemotePort int    `json:"remote_port"`
	URL        string `json:"url"`
	Transport  string `json:"transport,omitempty"`
}

type activeForwards struct {
	items     []portForwardOutput
	transport string
	done      <-chan struct{}
	closeFn   func() error
	checkFn   func() error
}

func validateTransportFlag(transport string) error {
	if transport != "auto" && transport != "p2p" && transport != "private" {
		return fmt.Errorf("invalid --transport %q (expected auto, p2p, or private)", transport)
	}
	return nil
}

func canFallbackFromP2P(err error) bool {
	var apiErr *rsibox.APIError
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || (apiErr.Status == http.StatusConflict && apiErr.Code != "no_exposed_ports"))
}

// openSandboxForwards establishes either a multiplexed P2P session or a private
// port-connect forward, reused by both `rsibox box port-forward` and `rsibox jupyter`.
func openSandboxForwards(
	ctx context.Context,
	c *rsibox.Client,
	sandboxID string,
	mappings []portMapping,
	timeout time.Duration,
	transport string,
) (*activeForwards, error) {
	if transport != "private" {
		sess, err := c.DialP2P(ctx, sandboxID, rsibox.WithP2PDialTimeout(timeout))
		if err == nil {
			fws := make([]*rsibox.P2PPortForward, 0, len(mappings))
			items := make([]portForwardOutput, 0, len(mappings))
			for _, m := range mappings {
				f, fErr := sess.ForwardPort(ctx, m.localPort, m.remotePort)
				if fErr != nil {
					for _, prev := range fws {
						_ = prev.Close()
					}
					_ = sess.Close()
					return nil, fErr
				}
				fws = append(fws, f)
				items = append(items, portForwardOutput{
					BoxID: sandboxID, LocalHost: f.Host(), LocalPort: f.Port(),
					RemotePort: m.remotePort, URL: f.URL(), Transport: "p2p",
				})
			}
			return &activeForwards{
				items: items, transport: "p2p", done: sess.Done(), checkFn: sess.Check,
				closeFn: func() error {
					for _, f := range fws {
						_ = f.Close()
					}
					return sess.Close()
				},
			}, nil
		}
		if transport == "p2p" || len(mappings) > 1 || !canFallbackFromP2P(err) {
			var apiErr *rsibox.APIError
			if errors.As(err, &apiErr) && apiErr.Code == "no_exposed_ports" {
				return nil, fmt.Errorf("%w (run: %s box expose %s %d)", err, invokedName(), sandboxID, mappings[0].remotePort)
			}
			return nil, err
		}
	}
	fwd, err := c.ConnectSandboxPort(ctx, sandboxID, mappings[0].remotePort, rsibox.WithLocalPort(mappings[0].localPort), rsibox.WithConnectTimeout(timeout))
	if err != nil {
		return nil, err
	}
	return &activeForwards{
		items: []portForwardOutput{{
			BoxID: sandboxID, LocalHost: fwd.Host(), LocalPort: fwd.Port(),
			RemotePort: mappings[0].remotePort, URL: fwd.URL(), Transport: "private",
		}},
		transport: "private", closeFn: fwd.Close, checkFn: fwd.Check,
	}, nil
}

func boxPortForwardCmd(a *app) *cobra.Command {
	var (
		connectTimeout time.Duration
		transport      string
		autoExpose     bool
		asJSON         bool
	)
	cmd := &cobra.Command{
		Use:     "port-forward <sandbox-id> <[local-port:]remote-port> [...]",
		Aliases: []string{"pf", "forward"},
		Short:   "Forward local loopback TCP port(s) to a sandbox over P2P ICE+QUIC or private port-connect",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sandboxID := strings.TrimSpace(args[0])
			mappings := make([]portMapping, 0, len(args)-1)
			for _, raw := range args[1:] {
				lp, rp, err := parsePortForwardSpec(raw)
				if err != nil {
					return err
				}
				mappings = append(mappings, portMapping{lp, rp})
			}
			if err := validateTransportFlag(transport); err != nil {
				return err
			}
			if transport == "private" && len(mappings) > 1 {
				return errors.New("--transport private supports one port mapping; use --transport p2p for multiple ports")
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			if autoExpose && transport != "private" {
				box, err := c.GetSandbox(ctx, sandboxID)
				if err != nil {
					return err
				}
				add := make([]gen.SandboxExposedPort, 0, len(mappings))
				for _, m := range mappings {
					add = append(add, gen.SandboxExposedPort{Port: m.remotePort})
				}
				if err := ensureSandboxPortsExposed(ctx, c, box, add); err != nil {
					return err
				}
			}
			active, err := openSandboxForwards(ctx, c, sandboxID, mappings, connectTimeout, transport)
			if err != nil {
				return err
			}
			defer func() { _ = active.closeFn() }()

			enc := json.NewEncoder(cmd.OutOrStdout())
			for _, item := range active.items {
				if asJSON {
					if err := enc.Encode(item); err != nil {
						return err
					}
				} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Forwarding %s -> %s:%d via %s (press Ctrl-C to stop)\n", item.URL, sandboxID, item.RemotePort, active.transport); err != nil {
					return err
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
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: last connection error: %v\n", bgErr)
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&connectTimeout, "connect-timeout", 20*time.Second, "per-connection ticket and handshake timeout (up to 60s)")
	cmd.Flags().StringVar(&transport, "transport", "auto", "transport mode: auto, p2p, or private")
	cmd.Flags().BoolVar(&autoExpose, "expose", false, "automatically add requested remote ports to sandbox exposed_ports")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output listener metadata as JSON line(s)")
	return cmd
}
