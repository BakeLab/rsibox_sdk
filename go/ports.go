package rsibox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BakeLab/inf_rsibox_sdk/go/gen"
)

const (
	defaultPortConnectTimeout = 10 * time.Second
	maxPortConnectTimeout     = 60 * time.Second
	maxPortLeaseRemaining     = 1805 * time.Second
	maxPortRenewInterval      = 10 * time.Minute
	maxPortConnectionsLocal   = 32
	maxNodeHeaderBytes        = 8192
)

var (
	sandboxIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	connectionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	pinHexPattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// PortConnectionError indicates a private sandbox port connection failed safely.
type PortConnectionError struct {
	Message string
	Status  int
	Err     error
}

func (e *PortConnectionError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "sandbox port connection failed"
}

func (e *PortConnectionError) Unwrap() error { return e.Err }

// PortConnectOption configures ConnectSandboxPort.
type PortConnectOption func(*portConnectOptions)

type portConnectOptions struct {
	connectTimeout time.Duration
	localPort      int
}

// WithConnectTimeout sets the per-connection handshake/ticket timeout (0 < d <= 60s).
func WithConnectTimeout(d time.Duration) PortConnectOption {
	return func(o *portConnectOptions) { o.connectTimeout = d }
}

// WithLocalPort sets the local 127.0.0.1 TCP port (0 selects an ephemeral port).
func WithLocalPort(port int) PortConnectOption {
	return func(o *portConnectOptions) { o.localPort = port }
}

// CreateSandboxPortConnection calls POST /compute/v1/sandboxes/{sandbox_id}/port-connections.
// Pass an empty renewToken for an initial connection, or the previous ticket's RenewToken to renew.
func (c *Client) CreateSandboxPortConnection(
	ctx context.Context,
	sandboxID string,
	port int,
	renewToken string,
) (gen.PortConnectionResponse, error) {
	if port < 1 || port > 65535 {
		return gen.PortConnectionResponse{}, errors.New("port must be an integer from 1 to 65535")
	}
	if !sandboxIDPattern.MatchString(sandboxID) {
		return gen.PortConnectionResponse{}, errors.New("sandbox_id must be a canonical sandbox ID")
	}
	reqBody := gen.PortConnectionRequest{Port: port}
	if renewToken != "" {
		reqBody.Token = &renewToken
	}
	var out gen.PortConnectionResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/port-connections"
	if err := c.doJSONNoRetry(ctx, http.MethodPost, path, reqBody, &out, true); err != nil {
		return gen.PortConnectionResponse{}, err
	}
	return out, nil
}

func (c *Client) doJSONNoRetry(
	ctx context.Context,
	method, path string,
	body any,
	out any,
	compute bool,
) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "rsibox-go/1.6.0")
	if compute && c.project != "" {
		req.Header.Set("X-Breadboard-Project", c.project)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if out == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			return nil
		}
		return json.NewDecoder(res.Body).Decode(out)
	}
	return parseAPIError(res, "")
}

// ConnectSandboxPort starts a loopback TCP listener forwarding each accepted
// connection over a certificate-pinned, authenticated node TLS CONNECT tunnel.
// Closing the returned connection stops forwarding without stopping the sandbox.
func (c *Client) ConnectSandboxPort(
	ctx context.Context,
	sandboxID string,
	port int,
	opts ...PortConnectOption,
) (*SandboxPortConnection, error) {
	if port < 1 || port > 65535 {
		return nil, errors.New("port must be an integer from 1 to 65535")
	}
	if !sandboxIDPattern.MatchString(sandboxID) {
		return nil, errors.New("sandbox_id must be a canonical sandbox ID")
	}
	authority := net.JoinHostPort(sandboxID, strconv.Itoa(port))
	return NewSandboxPortConnection(
		ctx,
		authority,
		func(reqCtx context.Context) (gen.PortConnectionResponse, error) {
			return c.CreateSandboxPortConnection(reqCtx, sandboxID, port, "")
		},
		func(reqCtx context.Context, prev gen.PortConnectionResponse) (gen.PortConnectionResponse, error) {
			return c.CreateSandboxPortConnection(reqCtx, sandboxID, port, prev.RenewToken)
		},
		opts...,
	)
}

// SandboxPortConnection manages a local 127.0.0.1 TCP listener forwarding traffic
// directly to a sandbox's node port-connect endpoint without relaying through the CP.
type SandboxPortConnection struct {
	authority string
	timeout   time.Duration
	mint      func(context.Context) (gen.PortConnectionResponse, error)
	renew     func(context.Context, gen.PortConnectionResponse) (gen.PortConnectionResponse, error)

	ln     net.Listener
	host   string
	port   int
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	active    int
	lastErr   error
	closed    bool
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewSandboxPortConnection constructs and starts a loopback port forwarder using
// custom ticket minting and renewal callbacks.
func NewSandboxPortConnection(
	parentCtx context.Context,
	authority string,
	mint func(context.Context) (gen.PortConnectionResponse, error),
	renew func(context.Context, gen.PortConnectionResponse) (gen.PortConnectionResponse, error),
	opts ...PortConnectOption,
) (*SandboxPortConnection, error) {
	cfg := portConnectOptions{connectTimeout: defaultPortConnectTimeout}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.connectTimeout <= 0 || cfg.connectTimeout > maxPortConnectTimeout {
		return nil, errors.New("connect timeout must be greater than zero and at most 60s")
	}
	if cfg.localPort < 0 || cfg.localPort > 65535 {
		return nil, errors.New("local port must be between 0 and 65535")
	}
	if err := validatePortAuthority(authority); err != nil {
		return nil, err
	}
	if mint == nil {
		return nil, errors.New("ticket mint callback is required")
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	lc := net.ListenConfig{}
	ln, err := lc.Listen(parentCtx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.localPort)))
	if err != nil {
		return nil, err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, errors.New("unexpected listener address type")
	}

	ctx, cancel := context.WithCancel(parentCtx)
	p := &SandboxPortConnection{
		authority: authority,
		timeout:   cfg.connectTimeout,
		mint:      mint,
		renew:     renew,
		ln:        ln,
		host:      "127.0.0.1",
		port:      tcpAddr.Port,
		ctx:       ctx,
		cancel:    cancel,
	}
	p.wg.Add(1)
	go p.acceptLoop()
	go func() {
		<-ctx.Done()
		_ = p.ln.Close()
	}()
	return p, nil
}

// Host returns the loopback bind address ("127.0.0.1").
func (p *SandboxPortConnection) Host() string { return p.host }

// Port returns the bound local TCP port.
func (p *SandboxPortConnection) Port() int { return p.port }

// Addr returns "127.0.0.1:<port>".
func (p *SandboxPortConnection) Addr() string {
	return net.JoinHostPort(p.host, strconv.Itoa(p.port))
}

// URL returns "http://127.0.0.1:<port>".
func (p *SandboxPortConnection) URL() string {
	return "http://" + p.Addr()
}

// Check returns the latest background connection error, if any.
func (p *SandboxPortConnection) Check() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastErr
}

// Close stops accepting local connections and closes all active tunnels.
func (p *SandboxPortConnection) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		p.cancel()
		closeErr = p.ln.Close()
	})
	p.wg.Wait()
	if errors.Is(closeErr, net.ErrClosed) {
		return nil
	}
	return closeErr
}

func (p *SandboxPortConnection) recordError(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	p.lastErr = err
	p.mu.Unlock()
}

func (p *SandboxPortConnection) acceptLoop() {
	defer p.wg.Done()
	for {
		local, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed || p.active >= maxPortConnectionsLocal {
			exceeded := !p.closed && p.active >= maxPortConnectionsLocal
			p.mu.Unlock()
			_ = local.Close()
			if exceeded {
				p.recordError(&PortConnectionError{Message: "too many concurrent local port connections"})
			}
			continue
		}
		p.active++
		p.wg.Add(1)
		p.mu.Unlock()
		go p.handleLocal(local)
	}
}

func (p *SandboxPortConnection) handleLocal(local net.Conn) {
	defer func() {
		_ = local.Close()
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
		p.wg.Done()
	}()

	connCtx, cancel := context.WithCancel(p.ctx)
	defer cancel()

	remoteConn, remoteReader, ticket, err := p.connectRemote(connCtx)
	if err != nil {
		p.recordError(wrapPortError(err))
		return
	}
	defer func() { _ = remoteConn.Close() }()

	stop := context.AfterFunc(connCtx, func() {
		_ = local.Close()
		_ = remoteConn.Close()
	})
	defer stop()

	done := make(chan error, 3)
	go func() {
		_, copyErr := io.Copy(remoteConn, local)
		done <- copyErr
	}()
	go func() {
		_, copyErr := io.Copy(local, remoteReader)
		done <- copyErr
	}()
	go func() {
		done <- p.maintainLease(connCtx, ticket)
	}()

	firstErr := <-done
	cancel()
	_ = local.Close()
	_ = remoteConn.Close()
	<-done
	<-done
	if firstErr != nil && !errors.Is(firstErr, context.Canceled) && !errors.Is(firstErr, net.ErrClosed) && !errors.Is(firstErr, io.EOF) {
		p.recordError(wrapPortError(firstErr))
	}
}

func (p *SandboxPortConnection) connectRemote(parent context.Context) (net.Conn, *bufio.Reader, gen.PortConnectionResponse, error) {
	ctx, cancel := context.WithTimeout(parent, p.timeout)
	defer cancel()

	ticket, err := p.mint(ctx)
	if err != nil {
		return nil, nil, gen.PortConnectionResponse{}, err
	}
	parsed, err := validatePortTicket(ticket, p.authority, time.Now())
	if err != nil {
		return nil, nil, gen.PortConnectionResponse{}, err
	}
	conn, err := dialPinnedTLS(ctx, parsed.hostPort, parsed.host, parsed.pinBytes, p.timeout)
	if err != nil {
		return nil, nil, gen.PortConnectionResponse{}, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Bearer %s\r\n\r\n",
		p.authority, p.authority, ticket.Token)
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		return nil, nil, gen.PortConnectionResponse{}, err
	}
	br := bufio.NewReaderSize(conn, 65536)
	if err := readNodeHTTPStatus(br, http.StatusOK); err != nil {
		_ = conn.Close()
		return nil, nil, gen.PortConnectionResponse{}, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, br, ticket, nil
}

func (p *SandboxPortConnection) renewOnce(parent context.Context, prev gen.PortConnectionResponse) (gen.PortConnectionResponse, error) {
	if p.renew == nil {
		return gen.PortConnectionResponse{}, &PortConnectionError{Message: "no lease renewal callback is configured"}
	}
	ctx, cancel := context.WithTimeout(parent, p.timeout)
	defer cancel()

	next, err := p.renew(ctx, prev)
	if err != nil {
		return gen.PortConnectionResponse{}, err
	}
	if next.Url != prev.Url || next.TlsCertSha256 != prev.TlsCertSha256 ||
		next.Authority != prev.Authority || next.ConnectionId != prev.ConnectionId {
		return gen.PortConnectionResponse{}, &PortConnectionError{Message: "connection identity changed during renewal"}
	}
	parsed, err := validatePortTicket(next, p.authority, time.Now())
	if err != nil {
		return gen.PortConnectionResponse{}, err
	}
	conn, err := dialPinnedTLS(ctx, parsed.hostPort, parsed.host, parsed.pinBytes, p.timeout)
	if err != nil {
		return gen.PortConnectionResponse{}, err
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	req := fmt.Sprintf("POST /v1/port-connections/%s/renew HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
		next.ConnectionId, parsed.hostPort, next.Token)
	if _, err := io.WriteString(conn, req); err != nil {
		return gen.PortConnectionResponse{}, err
	}
	br := bufio.NewReaderSize(conn, maxNodeHeaderBytes)
	if err := readNodeHTTPStatus(br, http.StatusNoContent); err != nil {
		return gen.PortConnectionResponse{}, err
	}
	return next, nil
}

func (p *SandboxPortConnection) maintainLease(ctx context.Context, ticket gen.PortConnectionResponse) error {
	remaining, err := leaseRemaining(ticket, time.Now())
	if err != nil {
		return err
	}
	deadline := time.Now().Add(remaining)
	delay := min(maxPortRenewInterval, remaining/3)
	backoff := time.Second

	for {
		remaining = time.Until(deadline)
		if remaining <= 0 {
			return &PortConnectionError{Message: "connection lease expired before renewal succeeded"}
		}
		if err := sleepContext(ctx, min(delay, remaining)); err != nil {
			return err
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			continue
		}
		renewCtx, cancel := context.WithTimeout(ctx, min(p.timeout, remaining))
		renewed, err := p.renewOnce(renewCtx, ticket)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isTransientPortError(err) {
				delay = min(backoff, 60*time.Second)
				backoff = min(backoff*2, 60*time.Second)
				continue
			}
			return err
		}
		nextRemaining, err := leaseRemaining(renewed, time.Now())
		if err != nil {
			return err
		}
		ticket = renewed
		deadline = time.Now().Add(nextRemaining)
		delay = min(maxPortRenewInterval, nextRemaining/3)
		backoff = time.Second
	}
}

type parsedPortTicket struct {
	host     string
	hostPort string
	pinBytes []byte
}

func validatePortAuthority(authority string) error {
	host, portStr, err := net.SplitHostPort(authority)
	if err != nil || !sandboxIDPattern.MatchString(host) {
		return errors.New("invalid sandbox port authority")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("invalid sandbox port authority")
	}
	return nil
}

func leaseRemaining(ticket gen.PortConnectionResponse, now time.Time) (time.Duration, error) {
	if ticket.LeaseExpiresAt.IsZero() {
		return 0, &PortConnectionError{Message: "invalid or expired connection lease"}
	}
	remaining := ticket.LeaseExpiresAt.Sub(now)
	if remaining <= 0 || remaining > maxPortLeaseRemaining {
		return 0, &PortConnectionError{Message: "invalid or expired connection lease"}
	}
	return remaining, nil
}

func validatePortTicket(ticket gen.PortConnectionResponse, authority string, now time.Time) (parsedPortTicket, error) {
	invalid := &PortConnectionError{Message: "invalid or expired node connection ticket"}
	u, err := url.Parse(ticket.Url)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() == "" ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil {
		return parsedPortTicket{}, invalid
	}
	portNum, err := strconv.Atoi(u.Port())
	if err != nil || portNum < 1 || portNum > 65535 {
		return parsedPortTicket{}, invalid
	}
	if ticket.Authority != authority || !pinHexPattern.MatchString(ticket.TlsCertSha256) ||
		!ValidToken(ticket.Token) || !connectionIDPattern.MatchString(ticket.ConnectionId) ||
		ticket.ExpiresAt.IsZero() || !ticket.ExpiresAt.After(now) {
		return parsedPortTicket{}, invalid
	}
	if _, err := leaseRemaining(ticket, now); err != nil {
		return parsedPortTicket{}, invalid
	}
	pinBytes, err := hex.DecodeString(ticket.TlsCertSha256)
	if err != nil || len(pinBytes) != sha256.Size {
		return parsedPortTicket{}, invalid
	}
	return parsedPortTicket{
		host:     u.Hostname(),
		hostPort: net.JoinHostPort(u.Hostname(), u.Port()),
		pinBytes: pinBytes,
	}, nil
}

func dialPinnedTLS(ctx context.Context, hostPort, serverName string, expectedPin []byte, timeout time.Duration) (net.Conn, error) {
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: timeout},
		Config: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			NextProtos:         []string{"http/1.1"},
			ServerName:         serverName,
			InsecureSkipVerify: true, //nolint:gosec // verified against CP-authenticated DER SHA-256 pin below
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return &PortConnectionError{Message: "node TLS certificate is missing"}
				}
				actual := sha256.Sum256(cs.PeerCertificates[0].Raw)
				if subtle.ConstantTimeCompare(actual[:], expectedPin) != 1 {
					return &PortConnectionError{Message: "node TLS certificate does not match the authorized pin"}
				}
				if cs.NegotiatedProtocol != "" && cs.NegotiatedProtocol != "http/1.1" {
					return &PortConnectionError{Message: "node did not negotiate HTTP/1.1"}
				}
				return nil
			},
		},
	}
	return dialer.DialContext(ctx, "tcp", hostPort)
}

func readNodeHTTPStatus(br *bufio.Reader, expected int) error {
	var total int
	firstLine := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return &PortConnectionError{Message: "invalid node HTTP response", Err: err}
		}
		total += len(line)
		if total > maxNodeHeaderBytes {
			return &PortConnectionError{Message: "node HTTP response header too large"}
		}
		if !strings.HasSuffix(line, "\r\n") {
			return &PortConnectionError{Message: "invalid node HTTP response"}
		}
		trimmed := strings.TrimSuffix(line, "\r\n")
		if firstLine == "" {
			firstLine = trimmed
			if trimmed == "" {
				return &PortConnectionError{Message: "invalid node HTTP response"}
			}
			continue
		}
		if trimmed == "" {
			break
		}
	}
	parts := strings.SplitN(firstLine, " ", 3)
	if len(parts) < 2 || parts[0] != "HTTP/1.1" {
		return &PortConnectionError{Message: "invalid node HTTP response"}
	}
	status, err := strconv.Atoi(parts[1])
	if err != nil {
		return &PortConnectionError{Message: "invalid node HTTP response"}
	}
	if status != expected {
		return &PortConnectionError{
			Message: fmt.Sprintf("node refused the port connection request (HTTP %d)", status),
			Status:  status,
		}
	}
	return nil
}

func isTransientPortError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests,
			http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	var portErr *PortConnectionError
	if errors.As(err, &portErr) && portErr.Status != 0 {
		switch portErr.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests,
			http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func wrapPortError(err error) error {
	if err == nil {
		return nil
	}
	var portErr *PortConnectionError
	if errors.As(err, &portErr) {
		return err
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return err
	}
	return &PortConnectionError{
		Message: "sandbox port connection failed; check node reachability and authorization",
		Err:     err,
	}
}
