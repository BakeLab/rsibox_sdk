package rsibox

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BakeLab/rsibox_sdk/go/gen"
	"github.com/pion/ice/v4"
	"github.com/quic-go/quic-go"
)

func testP2PCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "breadboard-p2p"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, hex.EncodeToString(sum[:])
}

func TestDialP2PMultiplexForwardAndRenew(t *testing.T) {
	t.Parallel()
	cert, pin := testP2PCert(t)

	// Start loopback node-side ICE + QUIC echo server.
	nodeAgent, err := newClientICEAgent(nil, 3*time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nodeAgent.Close() })
	nodeICE, err := gatherClientICE(t.Context(), nodeAgent, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	clientICECh := make(chan gen.P2PICEDescription, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/compute/v1/sandboxes/sb_p2p/exposed-ports":
			var req gen.SetSandboxExposedPortsRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(gen.SandboxResponse{Id: "sb_p2p", ExposedPorts: &req.Ports})
		case "/compute/v1/sandboxes/sb_p2p/p2p-sessions":
			_ = json.NewEncoder(w).Encode(gen.P2PSessionResponse{
				SessionId: "p2p_1", IceServers: []gen.P2PICEServer{}, NodeIce: nodeICE,
				TlsCertSha256: pin, Token: "tok_connect", RenewToken: "rt_1",
				AllowedPorts: []int{6006, 8888},
				ExpiresAt:    time.Now().Add(5 * time.Minute), LeaseExpiresAt: time.Now().Add(30 * time.Minute),
			})
		case "/compute/v1/sandboxes/sb_p2p/p2p-sessions/p2p_1/connect":
			var req gen.P2PSessionConnectRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			clientICECh <- req.ClientIce
			_ = json.NewEncoder(w).Encode(gen.OkResponse{Ok: true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	// Node-side accept + minimal bb-p2p/1 server echoing "<port>:<data>".
	go func() {
		cliICE := <-clientICECh
		for _, raw := range cliICE.Candidates {
			if c, err := ice.UnmarshalCandidate(raw); err == nil {
				_ = nodeAgent.AddRemoteCandidate(c)
			}
		}
		conn, err := nodeAgent.Accept(t.Context(), cliICE.Ufrag, cliICE.Pwd)
		if err != nil {
			return
		}
		pkt := &icePacketConn{conn: conn}
		defer func() { _ = pkt.Close() }()
		tr := &quic.Transport{Conn: pkt}
		defer func() { _ = tr.Close() }()
		ln, err := tr.Listen(&tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{p2pALPN}, Certificates: []tls.Certificate{cert}}, nil)
		if err != nil {
			return
		}
		defer func() { _ = ln.Close() }()
		qConn, err := ln.Accept(t.Context())
		if err != nil {
			return
		}
		ctrl, err := qConn.AcceptStream(t.Context())
		if err != nil {
			return
		}
		var authReq p2pControlReq
		_ = json.NewDecoder(ctrl).Decode(&authReq)
		raw, _ := json.Marshal(p2pControlResp{OK: true, AllowedPorts: []int{6006, 8888}, LeaseExpiresAt: time.Now().Add(30 * time.Minute).Unix()})
		_, _ = ctrl.Write(append(raw, '\n'))
		for {
			s, err := qConn.AcceptStream(t.Context())
			if err != nil {
				return
			}
			go func(st *quic.Stream) {
				defer func() { _ = st.Close() }()
				line := make([]byte, 0, 64)
				var b [1]byte
				for {
					n, err := st.Read(b[:])
					if n > 0 && b[0] == '\n' {
						break
					}
					if n > 0 {
						line = append(line, b[0])
					}
					if err != nil {
						return
					}
				}
				var oReq p2pOpenReq
				_ = json.Unmarshal(line, &oReq)
				okLine, _ := json.Marshal(p2pOpenResp{OK: true})
				_, _ = st.Write(append(okLine, '\n'))
				data, _ := io.ReadAll(st)
				_, _ = st.Write(append([]byte(strings.TrimSpace(string(line))+":"), data...))
			}(s)
		}
	}()

	client, err := NewClient(WithBaseURL(api.URL), WithAPIKey("rsi_test_token"))
	if err != nil {
		t.Fatal(err)
	}
	if box, err := client.SetSandboxExposedPorts(t.Context(), "sb_p2p", []gen.SandboxExposedPort{{Port: 8888}, {Port: 6006}}); err != nil || box.ExposedPorts == nil || len(*box.ExposedPorts) != 2 {
		t.Fatalf("SetSandboxExposedPorts = (%+v, %v)", box, err)
	}

	sess, err := client.DialP2P(t.Context(), "sb_p2p", func(o *p2pOptions) { o.allowLoopback = true })
	if err != nil {
		t.Fatalf("DialP2P: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// Forward two distinct ports simultaneously over the single P2P QUIC session.
	f8888, err := sess.ForwardPort(t.Context(), 0, 8888)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f8888.Close() }()
	f6006, err := sess.ForwardPort(t.Context(), 0, 6006)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f6006.Close() }()

	for _, tc := range []struct {
		addr, want string
	}{
		{f8888.Addr(), `"port":8888`},
		{f6006.Addr(), `"port":6006`},
	} {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", tc.addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write([]byte("hi"))
		if tcp, ok := c.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		got, err := io.ReadAll(c)
		_ = c.Close()
		if err != nil || !strings.Contains(string(got), tc.want) || !strings.HasSuffix(string(got), ":hi") {
			t.Fatalf("forward %s got %q (%v)", tc.addr, got, err)
		}
	}
}
