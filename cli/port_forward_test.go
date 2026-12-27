package main

import (
	"bufio"
	"bytes"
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
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParsePortForwardSpec(t *testing.T) {
	for _, tc := range []struct {
		raw        string
		wantLocal  int
		wantRemote int
		wantErr    bool
	}{
		{"8888", 8888, 8888, false},
		{"0:8888", 0, 8888, false},
		{"18888:8888", 18888, 8888, false},
		{"", 0, 0, true},
		{"0", 0, 0, true},
		{"8888:0", 0, 0, true},
		{"70000:8888", 0, 0, true},
		{"1:2:3", 0, 0, true},
		{"abc:8888", 0, 0, true},
	} {
		lp, rp, err := parsePortForwardSpec(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Fatalf("parsePortForwardSpec(%q) err=%v, wantErr=%t", tc.raw, err, tc.wantErr)
		}
		if !tc.wantErr && (lp != tc.wantLocal || rp != tc.wantRemote) {
			t.Fatalf("parsePortForwardSpec(%q) = (%d, %d), want (%d, %d)", tc.raw, lp, rp, tc.wantLocal, tc.wantRemote)
		}
	}
}

func TestBoxPortForwardCLIEndToEnd(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "cli-mock-node"},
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
	pinSum := sha256.Sum256(der)
	pinHex := hex.EncodeToString(pinSum[:])

	nodeLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"http/1.1"},
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nodeLn.Close() }()

	go func() {
		for {
			c, err := nodeLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				br := bufio.NewReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimRight(line, "\r\n") == "" {
						break
					}
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				_, _ = io.Copy(conn, br)
			}(c)
		}
	}()

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/compute/v1/sandboxes/sb_cli_pf/port-connections" {
			http.NotFound(w, r)
			return
		}
		now := time.Now().UTC()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url":              "https://" + nodeLn.Addr().String(),
			"tls_cert_sha256":  pinHex,
			"authority":        "sb_cli_pf:8888",
			"token":            "tok_cli_pf",
			"renew_token":      "rtok_cli_pf",
			"connection_id":    "conn_cli_pf",
			"expires_at":       now.Add(5 * time.Minute).Format(time.RFC3339),
			"lease_expires_at": now.Add(30 * time.Minute).Format(time.RFC3339),
		})
	}))
	defer gw.Close()

	t.Setenv("RSIBOX_API_URL", gw.URL)
	t.Setenv("RSIBOX_API_KEY", testAPIKey)
	t.Setenv("RSIBOX_PROJECT", "default")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(pw)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"box", "port-forward", "sb_cli_pf", "0:8888", "--json"})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
		_ = pw.Close()
	}()

	var out portForwardOutput
	if err := json.NewDecoder(pr).Decode(&out); err != nil {
		t.Fatalf("decode json output: %v (stderr=%q)", err, stderr.String())
	}
	if out.BoxID != "sb_cli_pf" || out.RemotePort != 8888 || out.LocalPort <= 0 {
		t.Fatalf("unexpected output: %+v", out)
	}

	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(out.URL, "http://"), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "jupyter"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("jupyter"))
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "jupyter" {
		t.Fatalf("echo = %q, %v", string(buf), err)
	}
	_ = conn.Close()

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("command exited with error: %v", err)
	}
}
