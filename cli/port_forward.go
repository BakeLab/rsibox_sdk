package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	rsibox "github.com/BakeLab/inf_rsibox_sdk/go"
	"github.com/spf13/cobra"
)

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

func boxPortForwardCmd(a *app) *cobra.Command {
	var (
		connectTimeout time.Duration
		asJSON         bool
	)
	cmd := &cobra.Command{
		Use:     "port-forward <sandbox-id> <[local-port:]remote-port>",
		Aliases: []string{"pf", "forward"},
		Short:   "Forward a local loopback TCP port to a private sandbox port",
		Long: "Forward a local 127.0.0.1 TCP port to a guest loopback port inside a running\n" +
			"Linux sandbox via an authenticated, certificate-pinned node connection.\n" +
			"Works with both network=gateway and network=none without exposing public ingress.\n" +
			"Pass 0:<remote-port> to let the OS choose a free local port.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sandboxID := strings.TrimSpace(args[0])
			localPort, remotePort, err := parsePortForwardSpec(args[1])
			if err != nil {
				return err
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return runPortForward(ctx, cmd, c, sandboxID, localPort, remotePort, connectTimeout, asJSON)
		},
	}
	cmd.Flags().DurationVar(&connectTimeout, "connect-timeout", 10*time.Second, "per-connection ticket and TLS handshake timeout (up to 60s)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output listener metadata as a JSON line")
	return cmd
}

type portForwardOutput struct {
	BoxID      string `json:"box_id"`
	LocalHost  string `json:"local_host"`
	LocalPort  int    `json:"local_port"`
	RemotePort int    `json:"remote_port"`
	URL        string `json:"url"`
}

func runPortForward(
	ctx context.Context,
	cmd *cobra.Command,
	c *rsibox.Client,
	sandboxID string,
	localPort, remotePort int,
	connectTimeout time.Duration,
	asJSON bool,
) error {
	fwd, err := c.ConnectSandboxPort(
		ctx,
		sandboxID,
		remotePort,
		rsibox.WithLocalPort(localPort),
		rsibox.WithConnectTimeout(connectTimeout),
	)
	if err != nil {
		return err
	}
	defer func() { _ = fwd.Close() }()

	if asJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		if err := enc.Encode(portForwardOutput{
			BoxID:      sandboxID,
			LocalHost:  fwd.Host(),
			LocalPort:  fwd.Port(),
			RemotePort: remotePort,
			URL:        fwd.URL(),
		}); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Forwarding %s -> %s:%d (press Ctrl-C to stop)\n", fwd.URL(), sandboxID, remotePort); err != nil {
			return err
		}
	}

	<-ctx.Done()
	if err := fwd.Close(); err != nil {
		return err
	}
	if bgErr := fwd.Check(); bgErr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: last connection error: %v\n", bgErr)
	}
	return nil
}
