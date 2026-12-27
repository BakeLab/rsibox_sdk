package rsibox_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
)

type mockPortNode struct {
	ln               net.Listener
	certPin          string
	connectCalls     atomic.Int32
	renewCalls       atomic.Int32
	sawToken         atomic.Bool
	rejectRenew      atomic.Bool
	eofFirstRenew    atomic.Bool
	oversizedConnect atomic.Bool
	badStatusConnect atomic.Bool
	preloadBanner    string

	mu    sync.Mutex
	conns []net.Conn
}

func startMockPortNode(t *testing.T, preloadBanner string) *mockPortNode {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mock-port-node"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	node := &mockPortNode{
		ln:            ln,
		certPin:       hex.EncodeToString(sum[:]),
		preloadBanner: preloadBanner,
	}
	go node.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		node.mu.Lock()
		for _, c := range node.conns {
			_ = c.Close()
		}
		node.mu.Unlock()
	})
	return node
}

func (n *mockPortNode) url() string {
	return "https://" + n.ln.Addr().String()
}

func (n *mockPortNode) serve() {
	for {
		c, err := n.ln.Accept()
		if err != nil {
			return
		}
		n.mu.Lock()
		n.conns = append(n.conns, c)
		n.mu.Unlock()
		go n.handle(c)
	}
}

func (n *mockPortNode) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	reqLine, err := br.ReadString('\n')
	if err != nil {
		return
	}
	headers := map[string]string{}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		if k, v, ok := strings.Cut(trimmed, ":"); ok {
			headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	if headers["proxy-authorization"] != "" || headers["authorization"] != "" {
		n.sawToken.Store(true)
	}

	parts := strings.Fields(reqLine)
	if len(parts) < 2 {
		return
	}
	switch parts[0] {
	case http.MethodConnect:
		n.connectCalls.Add(1)
		if n.oversizedConnect.Load() {
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nX-Pad: "+strings.Repeat("a", 9000)+"\r\n\r\n")
			return
		}
		if n.badStatusConnect.Load() {
			_, _ = io.WriteString(c, "HTTP/1.1 +20 OK\r\n\r\n")
			return
		}
		if !strings.HasPrefix(headers["proxy-authorization"], "Bearer tok_") {
			_, _ = io.WriteString(c, "HTTP/1.1 401 Unauthorized\r\n\r\n")
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\nCache-Control: no-store\r\n\r\n"+n.preloadBanner)
		_, _ = io.Copy(c, br)
	case http.MethodPost:
		call := n.renewCalls.Add(1)
		if n.eofFirstRenew.Load() && call == 1 {
			return
		}
		if n.rejectRenew.Load() {
			_, _ = io.WriteString(c, "HTTP/1.1 409 Conflict\r\n\r\n")
			return
		}
		if !strings.HasPrefix(headers["authorization"], "Bearer tok_renew_") {
			_, _ = io.WriteString(c, "HTTP/1.1 401 Unauthorized\r\n\r\n")
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\n")
	default:
		_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
	}
}

func TestConnectSandboxPortEndToEndAndPreloadedBanner(t *testing.T) {
	node := startMockPortNode(t, "HELLO:")
	var cpCalls atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/compute/v1/sandboxes/sb_demo/port-connections" {
			http.NotFound(w, r)
			return
		}
		cpCalls.Add(1)
		var req gen.PortConnectionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Port != 8888 {
			http.Error(w, "bad req", http.StatusBadRequest)
			return
		}
		now := time.Now().UTC()
		resp := gen.PortConnectionResponse{
			Url:            node.url(),
			TlsCertSha256:  node.certPin,
			Authority:      "sb_demo:8888",
			Token:          "tok_initial",
			RenewToken:     "rtok_1",
			ConnectionId:   "conn_1",
			ExpiresAt:      now.Add(5 * time.Minute),
			LeaseExpiresAt: now.Add(30 * time.Minute),
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer gw.Close()

	client, err := rsibox.NewClient(
		rsibox.WithBaseURL(gw.URL),
		rsibox.WithAPIKey("rsi_test_port_key"),
		rsibox.WithProject("default"),
	)
	if err != nil {
		t.Fatal(err)
	}

	fwd, err := client.ConnectSandboxPort(t.Context(), "sb_demo", 8888)
	if err != nil {
		t.Fatalf("ConnectSandboxPort = %v", err)
	}
	defer func() { _ = fwd.Close() }()

	if !strings.HasPrefix(fwd.URL(), "http://127.0.0.1:") || fwd.Port() <= 0 {
		t.Fatalf("unexpected forward URL %q", fwd.URL())
	}

	conn, err := net.DialTimeout("tcp", fwd.Addr(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := io.WriteString(conn, "world"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("HELLO:world"))
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("ReadFull = %v", err)
	}
	if string(buf) != "HELLO:world" {
		t.Fatalf("got %q, want %q", string(buf), "HELLO:world")
	}
	if err := fwd.Check(); err != nil {
		t.Fatalf("Check() = %v", err)
	}
	if cpCalls.Load() != 1 || node.connectCalls.Load() != 1 {
		t.Fatalf("cpCalls=%d connectCalls=%d", cpCalls.Load(), node.connectCalls.Load())
	}
}

func TestConnectSandboxPortRejectsPinMismatchBeforeSendingToken(t *testing.T) {
	node := startMockPortNode(t, "")
	wrongPin := strings.Repeat("0", 64)
	if wrongPin == node.certPin {
		wrongPin = strings.Repeat("1", 64)
	}

	fwd, err := rsibox.NewSandboxPortConnection(
		t.Context(),
		"sb_demo:8888",
		func(context.Context) (gen.PortConnectionResponse, error) {
			now := time.Now().UTC()
			return gen.PortConnectionResponse{
				Url:            node.url(),
				TlsCertSha256:  wrongPin,
				Authority:      "sb_demo:8888",
				Token:          "tok_secret_must_not_send",
				RenewToken:     "rtok_1",
				ConnectionId:   "conn_1",
				ExpiresAt:      now.Add(5 * time.Minute),
				LeaseExpiresAt: now.Add(30 * time.Minute),
			}, nil
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fwd.Close() }()

	conn, err := net.DialTimeout("tcp", fwd.Addr(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var b [1]byte
	if _, err := conn.Read(b[:]); err == nil {
		t.Fatal("expected peer close on pin mismatch")
	}
	deadline := time.Now().Add(2 * time.Second)
	var checkErr error
	for time.Now().Before(deadline) {
		checkErr = fwd.Check()
		if checkErr != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var portErr *rsibox.PortConnectionError
	if !errors.As(checkErr, &portErr) || !strings.Contains(checkErr.Error(), "pin") {
		t.Fatalf("Check() = %v, want PortConnectionError mentioning pin", checkErr)
	}
	if node.sawToken.Load() {
		t.Fatal("node received authorization token despite TLS pin mismatch")
	}
}

func TestConnectSandboxPortRenewsLeaseAndClosesOnFailure(t *testing.T) {
	node := startMockPortNode(t, "")
	var renewCount atomic.Int32
	fwd, err := rsibox.NewSandboxPortConnection(
		t.Context(),
		"sb_demo:8888",
		func(context.Context) (gen.PortConnectionResponse, error) {
			now := time.Now().UTC()
			return gen.PortConnectionResponse{
				Url:            node.url(),
				TlsCertSha256:  node.certPin,
				Authority:      "sb_demo:8888",
				Token:          "tok_initial",
				RenewToken:     "rtok_0",
				ConnectionId:   "conn_renew",
				ExpiresAt:      now.Add(5 * time.Minute),
				LeaseExpiresAt: now.Add(600 * time.Millisecond),
			}, nil
		},
		func(_ context.Context, prev gen.PortConnectionResponse) (gen.PortConnectionResponse, error) {
			n := renewCount.Add(1)
			now := time.Now().UTC()
			return gen.PortConnectionResponse{
				Url:            prev.Url,
				TlsCertSha256:  prev.TlsCertSha256,
				Authority:      prev.Authority,
				Token:          fmt.Sprintf("tok_renew_%d", n),
				RenewToken:     fmt.Sprintf("rtok_%d", n),
				ConnectionId:   prev.ConnectionId,
				ExpiresAt:      now.Add(5 * time.Minute),
				LeaseExpiresAt: now.Add(600 * time.Millisecond),
			}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fwd.Close() }()

	conn, err := net.DialTimeout("tcp", fwd.Addr(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	// Wait for at least one node-acknowledged lease renewal while connection stays open.
	deadline := time.Now().Add(3 * time.Second)
	for node.renewCalls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if node.renewCalls.Load() < 1 {
		t.Fatalf("expected lease renewal call, got %d (err=%v)", node.renewCalls.Load(), fwd.Check())
	}

	// Verify connection is still alive after renewal.
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo after renewal = %q, %v", string(buf), err)
	}

	// Now reject next renewal (409) and verify the stream closes and Check() surfaces the error.
	node.rejectRenew.Store(true)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var b [1]byte
	if _, err := conn.Read(b[:]); err == nil {
		t.Fatal("expected stream closure after non-transient 409 renewal refusal")
	}
	if err := fwd.Check(); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("Check() = %v, want 409 error", err)
	}
}

func TestPortConnectionHardeningAndErrorHygiene(t *testing.T) {
	// 1. Oversized header and non-3-digit status code are rejected safely.
	for _, tc := range []struct {
		name      string
		oversized bool
		badStatus bool
		wantSub   string
	}{
		{"oversized-header", true, false, "too large"},
		{"non-3-digit-status", false, true, "invalid node HTTP response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := startMockPortNode(t, "")
			node.oversizedConnect.Store(tc.oversized)
			node.badStatusConnect.Store(tc.badStatus)
			fwd, err := rsibox.NewSandboxPortConnection(
				t.Context(),
				"sb_demo:8888",
				func(context.Context) (gen.PortConnectionResponse, error) {
					now := time.Now().UTC()
					return gen.PortConnectionResponse{
						Url:            node.url(),
						TlsCertSha256:  node.certPin,
						Authority:      "sb_demo:8888",
						Token:          "tok_hdr",
						RenewToken:     "rtok_hdr",
						ConnectionId:   "conn_hdr",
						ExpiresAt:      now.Add(5 * time.Minute),
						LeaseExpiresAt: now.Add(30 * time.Minute),
					}, nil
				},
				nil,
			)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = fwd.Close() }()
			conn, err := net.DialTimeout("tcp", fwd.Addr(), 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			var b [1]byte
			_, _ = conn.Read(b[:])
			deadline := time.Now().Add(2 * time.Second)
			for fwd.Check() == nil && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if err := fwd.Check(); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Check() = %v, want substring %q", err, tc.wantSub)
			}
		})
	}

	// 2. Empty renew_token is rejected.
	t.Run("missing-renew-token", func(t *testing.T) {
		node := startMockPortNode(t, "")
		fwd, err := rsibox.NewSandboxPortConnection(
			t.Context(),
			"sb_demo:8888",
			func(context.Context) (gen.PortConnectionResponse, error) {
				now := time.Now().UTC()
				return gen.PortConnectionResponse{
					Url:            node.url(),
					TlsCertSha256:  node.certPin,
					Authority:      "sb_demo:8888",
					Token:          "tok_valid",
					RenewToken:     "",
					ConnectionId:   "conn_1",
					ExpiresAt:      now.Add(5 * time.Minute),
					LeaseExpiresAt: now.Add(30 * time.Minute),
				}, nil
			},
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = fwd.Close() }()
		conn, err := net.DialTimeout("tcp", fwd.Addr(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		var b [1]byte
		_, _ = conn.Read(b[:])
		deadline := time.Now().Add(2 * time.Second)
		for fwd.Check() == nil && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if fwd.Check() == nil {
			t.Fatal("expected error for empty renew_token")
		}
		if node.connectCalls.Load() != 0 {
			t.Fatal("node should not be dialed when ticket validation fails")
		}
	})

	// 3. Close() and local RST do not poison Check(); transient EOF during renewal recovers.
	t.Run("close-rst-and-eof-renew-retry", func(t *testing.T) {
		node := startMockPortNode(t, "")
		node.eofFirstRenew.Store(true)
		var renewCount atomic.Int32
		fwd, err := rsibox.NewSandboxPortConnection(
			t.Context(),
			"sb_demo:8888",
			func(context.Context) (gen.PortConnectionResponse, error) {
				now := time.Now().UTC()
				return gen.PortConnectionResponse{
					Url:            node.url(),
					TlsCertSha256:  node.certPin,
					Authority:      "sb_demo:8888",
					Token:          "tok_initial",
					RenewToken:     "rtok_0",
					ConnectionId:   "conn_eof",
					ExpiresAt:      now.Add(5 * time.Minute),
					LeaseExpiresAt: now.Add(2500 * time.Millisecond),
				}, nil
			},
			func(_ context.Context, prev gen.PortConnectionResponse) (gen.PortConnectionResponse, error) {
				n := renewCount.Add(1)
				now := time.Now().UTC()
				return gen.PortConnectionResponse{
					Url:            prev.Url,
					TlsCertSha256:  prev.TlsCertSha256,
					Authority:      prev.Authority,
					Token:          fmt.Sprintf("tok_renew_%d", n),
					RenewToken:     fmt.Sprintf("rtok_%d", n),
					ConnectionId:   prev.ConnectionId,
					ExpiresAt:      now.Add(5 * time.Minute),
					LeaseExpiresAt: now.Add(5 * time.Minute),
				}, nil
			},
		)
		if err != nil {
			t.Fatal(err)
		}

		// Local client abruptly resets connection (SO_LINGER=0) -> Check() stays nil.
		rstConn, err := net.DialTimeout("tcp", fwd.Addr(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if tc, ok := rstConn.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_, _ = io.WriteString(rstConn, "hi")
		_ = rstConn.Close()

		// Second connection survives transient EOF on first renewal and succeeds on second.
		conn, err := net.DialTimeout("tcp", fwd.Addr(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		deadline := time.Now().Add(4 * time.Second)
		for node.renewCalls.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		if node.renewCalls.Load() < 2 {
			t.Fatalf("expected retry after EOF renewal, renewCalls=%d err=%v", node.renewCalls.Load(), fwd.Check())
		}
		if err := fwd.Close(); err != nil {
			t.Fatalf("Close() = %v", err)
		}
		if err := fwd.Check(); err != nil {
			t.Fatalf("Check() after clean Close() and local RST = %v, want nil", err)
		}
	})
}
