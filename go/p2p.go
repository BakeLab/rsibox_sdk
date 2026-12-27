package rsibox

import (
	"bytes"
	"cmp"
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
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BakeLab/rsibox_sdk/go/gen"
	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/quic-go/quic-go"
)

const (
	p2pALPN                 = "bb-p2p/1"
	p2pMaxControlLineBytes  = 8192
	p2pInitialPacketSize    = 1200
	p2pDefaultGatherTimeout = 5 * time.Second
	p2pDefaultDialTimeout   = 20 * time.Second
	p2pDefaultOpenTimeout   = 8 * time.Second
	p2pQUICMaxIdleTimeout   = 60 * time.Second
	p2pQUICKeepAlivePeriod  = 15 * time.Second
)

type P2POption func(*p2pOptions)

type p2pOptions struct {
	dialTimeout   time.Duration
	allowLoopback bool
}

// WithP2PDialTimeout sets the timeout for ICE connect + QUIC handshake (0 < d <= 60s).
func WithP2PDialTimeout(d time.Duration) P2POption {
	return func(o *p2pOptions) { o.dialTimeout = d }
}

func (c *Client) SetSandboxExposedPorts(ctx context.Context, sandboxID string, ports []gen.SandboxExposedPort) (gen.SandboxResponse, error) {
	if !sandboxIDPattern.MatchString(sandboxID) {
		return gen.SandboxResponse{}, errors.New("sandbox_id must be a canonical sandbox ID")
	}
	if ports == nil {
		ports = []gen.SandboxExposedPort{}
	}
	var out gen.SandboxResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/exposed-ports"
	err := c.doJSONWithRetry(ctx, http.MethodPut, path, nil, gen.SetSandboxExposedPortsRequest{Ports: ports}, &out, true, "", 0, true)
	return out, err
}

func (c *Client) CreateSandboxP2PSession(ctx context.Context, sandboxID string) (gen.P2PSessionResponse, error) {
	if !sandboxIDPattern.MatchString(sandboxID) {
		return gen.P2PSessionResponse{}, errors.New("sandbox_id must be a canonical sandbox ID")
	}
	var out gen.P2PSessionResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/p2p-sessions"
	err := c.doJSONWithRetry(ctx, http.MethodPost, path, nil, struct{}{}, &out, true, "", 25*time.Second, false)
	return out, err
}

func (c *Client) ConnectSandboxP2PSession(ctx context.Context, sandboxID, sessionID string, clientICE gen.P2PICEDescription) error {
	if !sandboxIDPattern.MatchString(sandboxID) || !connectionIDPattern.MatchString(sessionID) {
		return errors.New("invalid sandbox_id or session_id")
	}
	var out gen.OkResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/p2p-sessions/" + url.PathEscape(sessionID) + "/connect"
	return c.doJSONWithRetry(ctx, http.MethodPost, path, nil, gen.P2PSessionConnectRequest{ClientIce: clientICE}, &out, true, "", 0, false)
}

func (c *Client) RenewSandboxP2PSession(ctx context.Context, sandboxID, sessionID, renewToken string) (gen.P2PSessionRenewResponse, error) {
	if !sandboxIDPattern.MatchString(sandboxID) || !connectionIDPattern.MatchString(sessionID) || !ValidToken(renewToken) {
		return gen.P2PSessionRenewResponse{}, errors.New("invalid P2P renewal parameters")
	}
	var out gen.P2PSessionRenewResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/p2p-sessions/" + url.PathEscape(sessionID) + "/renew"
	err := c.doJSONWithRetry(ctx, http.MethodPost, path, nil, gen.P2PSessionRenewRequest{Token: renewToken}, &out, true, "", 0, false)
	return out, err
}

// P2PSession multiplexes multiple sandbox ports over one direct ICE+QUIC connection.
type P2PSession struct {
	agent     *ice.Agent
	pktConn   net.PacketConn
	tr        *quic.Transport
	conn      *quic.Conn
	ctrl      *quic.Stream
	renew     func(context.Context, string) (gen.P2PSessionRenewResponse, error)
	ctx       context.Context
	cancel    context.CancelFunc
	ctrlMu    sync.Mutex
	stateMu   sync.Mutex
	allowed   []int
	leaseExp  time.Time
	lastErr   error
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// DialP2P negotiates ICE signaling, establishes a pinned TLS 1.3 QUIC session,
// and renews its lease until Close.
func (c *Client) DialP2P(ctx context.Context, sandboxID string, opts ...P2POption) (*P2PSession, error) {
	cfg := p2pOptions{dialTimeout: p2pDefaultDialTimeout}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.dialTimeout <= 0 || cfg.dialTimeout > maxPortConnectTimeout {
		return nil, errors.New("P2P dial timeout must be greater than zero and at most 60s")
	}
	offer, err := c.CreateSandboxP2PSession(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if !pinHexPattern.MatchString(offer.TlsCertSha256) || !ValidToken(offer.Token) || !ValidToken(offer.RenewToken) || len(offer.NodeIce.Candidates) == 0 {
		return nil, &PortConnectionError{Message: "invalid P2P session offer from server"}
	}
	pin, err := hex.DecodeString(offer.TlsCertSha256)
	if err != nil {
		return nil, err
	}
	agent, err := newClientICEAgent(offer.IceServers, p2pDefaultGatherTimeout, cfg.allowLoopback)
	if err != nil {
		return nil, err
	}
	localICE, err := gatherClientICE(ctx, agent, p2pDefaultGatherTimeout)
	if err != nil {
		_ = agent.Close()
		return nil, fmt.Errorf("gather local ICE candidates: %w", err)
	}
	if err := c.ConnectSandboxP2PSession(ctx, sandboxID, offer.SessionId, localICE); err != nil {
		_ = agent.Close()
		return nil, err
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, cfg.dialTimeout)
	defer cancelDial()
	pktConn, err := dialClientICE(dialCtx, agent, offer.NodeIce)
	if err != nil {
		_ = agent.Close()
		return nil, fmt.Errorf("P2P ICE connect failed: %w", err)
	}
	sess, err := dialP2PQUIC(ctx, dialCtx, agent, pktConn, pin, offer.Token, offer.RenewToken,
		func(rCtx context.Context, renewTok string) (gen.P2PSessionRenewResponse, error) {
			return c.RenewSandboxP2PSession(rCtx, sandboxID, offer.SessionId, renewTok)
		})
	if err != nil {
		_ = pktConn.Close()
		_ = agent.Close()
		return nil, err
	}
	return sess, nil
}

func dialP2PQUIC(
	parentCtx, dialCtx context.Context,
	agent *ice.Agent,
	pktConn *icePacketConn,
	pin []byte,
	token, renewToken string,
	renew func(context.Context, string) (gen.P2PSessionRenewResponse, error),
) (*P2PSession, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{p2pALPN}, ServerName: "breadboard-p2p",
		InsecureSkipVerify: true, //nolint:gosec // verified via constant-time DER SHA-256 pin below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return &PortConnectionError{Message: "node TLS certificate is missing"}
			}
			got := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(got[:], pin) != 1 {
				return &PortConnectionError{Message: "node TLS certificate does not match the authorized pin"}
			}
			return nil
		},
	}
	quicCfg := &quic.Config{
		InitialPacketSize: p2pInitialPacketSize, HandshakeIdleTimeout: p2pDefaultDialTimeout,
		MaxIdleTimeout: p2pQUICMaxIdleTimeout, KeepAlivePeriod: p2pQUICKeepAlivePeriod,
		MaxIncomingStreams: -1, MaxIncomingUniStreams: -1,
	}
	tr := &quic.Transport{Conn: pktConn}
	conn, err := tr.Dial(dialCtx, pktConn.RemoteAddr(), tlsCfg, quicCfg)
	if err != nil {
		_ = tr.Close()
		return nil, err
	}
	ctrl, err := conn.OpenStreamSync(dialCtx)
	if err != nil || ctrl.StreamID() != 0 {
		_ = conn.CloseWithError(4, "control stream failed")
		_ = tr.Close()
		return nil, cmp.Or(err, errors.New("control stream did not receive stream 0"))
	}
	var resp p2pControlResp
	if err := p2pStreamRPC(dialCtx, ctrl, p2pControlReq{Op: "auth", Token: token}, &resp); err != nil {
		_ = conn.CloseWithError(0, "auth failed")
		_ = tr.Close()
		return nil, err
	}
	if !resp.OK {
		_ = conn.CloseWithError(1, resp.Code)
		_ = tr.Close()
		return nil, &PortConnectionError{Message: "P2P session rejected: " + resp.Code}
	}

	sessCtx, cancel := context.WithCancel(parentCtx)
	sess := &P2PSession{
		agent: agent, pktConn: pktConn, tr: tr, conn: conn, ctrl: ctrl,
		renew: renew, ctx: sessCtx, cancel: cancel,
		allowed: slices.Clone(resp.AllowedPorts), leaseExp: time.Unix(resp.LeaseExpiresAt, 0),
	}
	if renew != nil && renewToken != "" {
		sess.wg.Add(1)
		go func() {
			defer sess.wg.Done()
			if err := sess.maintainLease(sessCtx, renewToken); err != nil && !errors.Is(err, context.Canceled) {
				sess.recordError(err)
			}
		}()
	}
	return sess, nil
}

func (s *P2PSession) AllowedPorts() []int {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return slices.Clone(s.allowed)
}

func (s *P2PSession) Done() <-chan struct{} { return s.conn.Context().Done() }

func (s *P2PSession) Check() error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.lastErr
}

func (s *P2PSession) recordError(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	s.stateMu.Lock()
	if s.ctx.Err() == nil {
		s.lastErr = err
	}
	s.stateMu.Unlock()
}

func (s *P2PSession) OpenPort(ctx context.Context, port int) (net.Conn, error) {
	if port < 1 || port > 65535 {
		return nil, errors.New("port must be an integer from 1 to 65535")
	}
	openCtx, cancel := context.WithTimeout(ctx, p2pDefaultOpenTimeout)
	defer cancel()
	stream, err := s.conn.OpenStreamSync(openCtx)
	if err != nil {
		return nil, err
	}
	qs := &p2pStreamConn{stream: stream, localAddr: s.conn.LocalAddr(), remoteAddr: s.conn.RemoteAddr()}
	var resp p2pOpenResp
	if err := p2pStreamRPC(openCtx, stream, p2pOpenReq{Op: "open", Port: port}, &resp); err != nil {
		qs.abort()
		return nil, err
	}
	if !resp.OK {
		qs.abort()
		return nil, &PortConnectionError{Message: "open port " + strconv.Itoa(port) + " rejected: " + resp.Code}
	}
	return qs, nil
}

// P2PPortForward forwards a local 127.0.0.1 TCP port over a shared P2PSession.
type P2PPortForward struct {
	sess                  *P2PSession
	ln                    net.Listener
	localPort, remotePort int
	ctx                   context.Context
	cancel                context.CancelFunc
	mu                    sync.Mutex
	active                int
	closed                bool
	closeOnce             sync.Once
	wg                    sync.WaitGroup
}

func (s *P2PSession) ForwardPort(ctx context.Context, localPort, remotePort int) (*P2PPortForward, error) {
	if localPort < 0 || localPort > 65535 || remotePort < 1 || remotePort > 65535 {
		return nil, errors.New("invalid local or remote port")
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort)))
	if err != nil {
		return nil, err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, errors.New("unexpected listener address type")
	}
	fwdCtx, cancel := context.WithCancel(ctx)
	f := &P2PPortForward{sess: s, ln: ln, localPort: tcpAddr.Port, remotePort: remotePort, ctx: fwdCtx, cancel: cancel}
	f.wg.Add(1)
	go f.acceptLoop()
	go func() {
		select {
		case <-fwdCtx.Done():
		case <-s.Done():
			cancel()
		}
		_ = ln.Close()
	}()
	return f, nil
}

func (f *P2PPortForward) Host() string { return "127.0.0.1" }
func (f *P2PPortForward) Port() int    { return f.localPort }
func (f *P2PPortForward) Addr() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(f.localPort))
}
func (f *P2PPortForward) URL() string { return "http://" + f.Addr() }

func (f *P2PPortForward) Close() error {
	var err error
	f.closeOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		f.cancel()
		err = f.ln.Close()
	})
	f.wg.Wait()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (f *P2PPortForward) acceptLoop() {
	defer f.wg.Done()
	for {
		local, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		if f.closed || f.active >= maxPortConnectionsLocal {
			f.mu.Unlock()
			_ = local.Close()
			continue
		}
		f.active++
		f.wg.Add(1)
		f.mu.Unlock()
		go f.relay(local)
	}
}

func (f *P2PPortForward) relay(local net.Conn) {
	defer func() {
		_ = local.Close()
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
		f.wg.Done()
	}()
	remote, err := f.sess.OpenPort(f.ctx, f.remotePort)
	if err != nil {
		f.sess.recordError(err)
		return
	}
	defer func() { _ = remote.Close() }()
	stop := context.AfterFunc(f.ctx, func() { _ = local.Close(); _ = remote.Close() })
	defer stop()

	copyHalf := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if hc, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = hc.CloseWrite()
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); copyHalf(remote, local) }()
	go func() { defer wg.Done(); copyHalf(local, remote) }()
	wg.Wait()
}

func (s *P2PSession) maintainLease(ctx context.Context, renewToken string) error {
	backoff := time.Second
	for {
		s.stateMu.Lock()
		remaining := time.Until(s.leaseExp)
		s.stateMu.Unlock()
		if remaining <= 0 {
			return &PortConnectionError{Message: "P2P session lease expired"}
		}
		if err := sleepContext(ctx, max(min(maxPortRenewInterval, remaining/3), time.Second)); err != nil {
			return err
		}
		renewCtx, cancel := context.WithTimeout(ctx, min(p2pDefaultDialTimeout, max(time.Until(s.leaseExp), time.Second)))
		next, err := s.renew(renewCtx, renewToken)
		if err == nil {
			s.ctrlMu.Lock()
			var resp p2pControlResp
			err = p2pStreamRPC(renewCtx, s.ctrl, p2pControlReq{Op: "renew", Token: next.Token}, &resp)
			s.ctrlMu.Unlock()
			if err == nil && !resp.OK {
				err = &PortConnectionError{Message: "P2P lease renewal rejected: " + resp.Code}
			} else if err == nil {
				s.stateMu.Lock()
				s.allowed, s.leaseExp = slices.Clone(resp.AllowedPorts), time.Unix(resp.LeaseExpiresAt, 0)
				s.stateMu.Unlock()
			}
		}
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isTransientPortError(err) {
				if err := sleepContext(ctx, backoff); err != nil {
					return err
				}
				backoff = min(backoff*2, 60*time.Second)
				continue
			}
			return err
		}
		renewToken, backoff = next.RenewToken, time.Second
	}
}

func (s *P2PSession) Close() error {
	var firstErr error
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.ctrl.Close()
		var agentErr error
		if s.agent != nil {
			agentErr = s.agent.Close()
		}
		firstErr = cmp.Or(s.conn.CloseWithError(0, "client closed"), s.tr.Close(), s.pktConn.Close(), agentErr)
	})
	s.wg.Wait()
	return firstErr
}

type p2pControlReq struct {
	Op    string `json:"op"`
	Token string `json:"token"`
}
type p2pControlResp struct {
	OK             bool   `json:"ok"`
	AllowedPorts   []int  `json:"allowed_ports,omitempty"`
	LeaseExpiresAt int64  `json:"lease_expires_at,omitempty"`
	Code           string `json:"code,omitempty"`
}
type p2pOpenReq struct {
	Op   string `json:"op"`
	Port int    `json:"port"`
}
type p2pOpenResp struct {
	OK   bool   `json:"ok"`
	Code string `json:"code,omitempty"`
}

func p2pStreamRPC(ctx context.Context, stream *quic.Stream, req, resp any) error {
	if d, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(d)
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.SetDeadline(time.Now()) })
	defer func() { stop(); _ = stream.SetDeadline(time.Time{}) }()
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := stream.Write(append(raw, '\n')); err != nil {
		return err
	}
	line := make([]byte, 0, 128)
	var b [1]byte
	for {
		n, rErr := stream.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				break
			}
			if len(line)+1 >= p2pMaxControlLineBytes {
				return errors.New("P2P control response too large")
			}
			line = append(line, b[0])
		}
		if rErr != nil {
			return rErr
		}
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	return dec.Decode(resp)
}

type p2pStreamConn struct {
	stream      *quic.Stream
	localAddr   net.Addr
	remoteAddr  net.Addr
	writeClosed atomic.Bool
	closeOnce   sync.Once
}

func (s *p2pStreamConn) Read(p []byte) (int, error)         { return s.stream.Read(p) }
func (s *p2pStreamConn) Write(p []byte) (int, error)        { return s.stream.Write(p) }
func (s *p2pStreamConn) LocalAddr() net.Addr                { return s.localAddr }
func (s *p2pStreamConn) RemoteAddr() net.Addr               { return s.remoteAddr }
func (s *p2pStreamConn) SetDeadline(t time.Time) error      { return s.stream.SetDeadline(t) }
func (s *p2pStreamConn) SetReadDeadline(t time.Time) error  { return s.stream.SetReadDeadline(t) }
func (s *p2pStreamConn) SetWriteDeadline(t time.Time) error { return s.stream.SetWriteDeadline(t) }
func (s *p2pStreamConn) CloseWrite() error                  { s.writeClosed.Store(true); return s.stream.Close() }
func (s *p2pStreamConn) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.stream.CancelRead(0)
		if !s.writeClosed.Swap(true) {
			err = s.stream.Close()
		}
	})
	return err
}
func (s *p2pStreamConn) abort() {
	s.writeClosed.Store(true)
	s.stream.CancelRead(0)
	s.stream.CancelWrite(0)
}

func newClientICEAgent(servers []gen.P2PICEServer, gatherTimeout time.Duration, allowLoopback bool) (*ice.Agent, error) {
	urls := make([]*stun.URI, 0, len(servers))
	for _, srv := range servers {
		for _, rawURL := range srv.Urls {
			u, err := stun.ParseURI(rawURL)
			if err != nil {
				return nil, fmt.Errorf("parse ICE URL %q: %w", rawURL, err)
			}
			if srv.Username != nil {
				u.Username = *srv.Username
			}
			if srv.Credential != nil {
				u.Password = *srv.Credential
			}
			urls = append(urls, u)
		}
	}
	opts := []ice.AgentOption{
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6}),
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
		ice.WithSTUNGatherTimeout(gatherTimeout),
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive, ice.CandidateTypeRelay}),
	}
	if len(urls) > 0 {
		opts = append(opts, ice.WithUrls(urls))
	}
	if allowLoopback {
		opts = append(opts, ice.WithIncludeLoopback())
	}
	return ice.NewAgentWithOptions(opts...)
}

func gatherClientICE(ctx context.Context, agent *ice.Agent, timeout time.Duration) (gen.P2PICEDescription, error) {
	var (
		mu        sync.Mutex
		collected []string
		doneOnce  sync.Once
		done      = make(chan struct{})
	)
	if err := agent.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			doneOnce.Do(func() { close(done) })
			return
		}
		mu.Lock()
		collected = append(collected, c.Marshal())
		mu.Unlock()
	}); err != nil {
		return gen.P2PICEDescription{}, err
	}
	if err := agent.GatherCandidates(); err != nil {
		return gen.P2PICEDescription{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-ctx.Done():
		return gen.P2PICEDescription{}, ctx.Err()
	case <-timer.C:
	}
	mu.Lock()
	cands := slices.Clone(collected)
	mu.Unlock()
	if len(cands) == 0 {
		return gen.P2PICEDescription{}, errors.New("no local ICE candidates gathered")
	}
	ufrag, pwd, err := agent.GetLocalUserCredentials()
	return gen.P2PICEDescription{Ufrag: ufrag, Pwd: pwd, Candidates: cands}, err
}

func dialClientICE(ctx context.Context, agent *ice.Agent, remote gen.P2PICEDescription) (*icePacketConn, error) {
	for _, raw := range remote.Candidates {
		cand, err := ice.UnmarshalCandidate(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid node ICE candidate: %w", err)
		}
		if err := agent.AddRemoteCandidate(cand); err != nil {
			return nil, err
		}
	}
	conn, err := agent.Dial(ctx, remote.Ufrag, remote.Pwd)
	if err != nil {
		return nil, err
	}
	return &icePacketConn{conn: conn}, nil
}

type icePacketConn struct{ conn *ice.Conn }

func (c *icePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := c.conn.Read(p)
	if err != nil {
		return 0, nil, err
	}
	return n, c.RemoteAddr(), nil
}
func (c *icePacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return c.conn.Write(p) }
func (c *icePacketConn) Close() error                              { return c.conn.Close() }
func (c *icePacketConn) SetDeadline(t time.Time) error             { return c.conn.SetDeadline(t) }
func (c *icePacketConn) SetReadDeadline(t time.Time) error         { return c.conn.SetReadDeadline(t) }
func (c *icePacketConn) SetWriteDeadline(t time.Time) error        { return c.conn.SetWriteDeadline(t) }
func (c *icePacketConn) LocalAddr() net.Addr {
	return cmp.Or(c.conn.LocalAddr(), net.Addr(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}))
}
func (c *icePacketConn) RemoteAddr() net.Addr {
	return cmp.Or(c.conn.RemoteAddr(), net.Addr(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}))
}
