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

func TestParseJupyterReadyOutput(t *testing.T) {
	tok := strings.Repeat("a", 64)
	got, err := parseJupyterReadyOutput("booting...\nRSIBOX_JUPYTER_READY {\"token\":\"" + tok + "\",\"reused\":true}\n")
	if err != nil {
		t.Fatalf("parseJupyterReadyOutput = %v", err)
	}
	if got.Token != tok || !got.Reused {
		t.Fatalf("got = %+v", got)
	}

	for _, bad := range []string{
		"no marker here",
		"RSIBOX_JUPYTER_READY {bad-json}",
		"RSIBOX_JUPYTER_READY {\"token\":\"short\",\"reused\":false}",
	} {
		if _, err := parseJupyterReadyOutput(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestJupyterCLIFlagValidation(t *testing.T) {
	t.Setenv("RSIBOX_API_KEY", testAPIKey)
	for _, tc := range []struct {
		args    []string
		wantErr string
	}{
		{[]string{"jupyter", "sb_1", "--gpu", "class=cuda:1"}, "only applies when creating"},
		{[]string{"jupyter", "--port", "0"}, "--port must be between"},
		{[]string{"jupyter", "--workspace", "relative/dir"}, "absolute POSIX path"},
		{[]string{"jupyter", "--python", "python3"}, "absolute POSIX path"},
		{[]string{"jupyter", "--gpu", "class=mps:1"}, "class=mps requires macOS"},
		{[]string{"jupyter", "--network", "public"}, "invalid --network"},
	} {
		cmd := newRootCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(tc.args)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("args=%v err=%v, want %q", tc.args, err, tc.wantErr)
		}
	}
}

func TestJupyterCLIAttachOverPrivatePort(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "jupyter-mock-node"},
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

	// Mock node port_connect TLS endpoint serving a simulated Jupyter /api/status HTTP response.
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
				// Read tunneled HTTP request from client and reply as Jupyter /api/status.
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				_ = req.Body.Close()
				body := `{"started":"2026-12-27T00:00:00Z"}`
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 34\r\nConnection: close\r\n\r\n"+body)
			}(c)
		}
	}()

	readyTok := strings.Repeat("b", 64)
	var gotExecCmd []string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_jup_1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               "sb_jup_1",
				"name":             "jup-box",
				"project_id":       "default",
				"state":            "running",
				"lifecycle_seq":    2,
				"state_changed_ms": 1700000001000,
				"created_ms":       1700000000000,
				"retry_count":      0,
				"network":          "none",
				"region":           "sjc",
				"spec": map[string]any{
					"runtime": "sandbox-vm",
					"cpu":     map[string]any{"vcpus": 2, "memory_mb": 4096},
					"disk_mb": 51200,
					"network": "none",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_jup_1/exec":
			var body struct {
				Cmd []string `json:"cmd"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotExecCmd = body.Cmd
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exec_id": "ex_jup_1",
				"run_id":  "run_jup_1",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/execs/ex_jup_1/output":
			line := "RSIBOX_JUPYTER_READY {\"token\":\"" + readyTok + "\",\"reused\":false}\n"
			exitCode := 0
			_ = json.NewEncoder(w).Encode(map[string]any{
				"output_complete": true,
				"exec": map[string]any{
					"exec_id":    "ex_jup_1",
					"run_id":     "run_jup_1",
					"sandbox_id": "sb_jup_1",
					"state":      "done",
					"exit_code":  exitCode,
				},
				"stdout": map[string]any{
					"segments":   []map[string]any{{"offset": 0, "data": line}},
					"next_since": len(line),
				},
				"stderr": map[string]any{"segments": []map[string]any{}, "next_since": 0},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_jup_1/port-connections":
			now := time.Now().UTC()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"url":              "https://" + nodeLn.Addr().String(),
				"tls_cert_sha256":  pinHex,
				"authority":        "sb_jup_1:8888",
				"token":            "tok_jup_pf",
				"renew_token":      "rtok_jup_pf",
				"connection_id":    "conn_jup_pf",
				"expires_at":       now.Add(5 * time.Minute).Format(time.RFC3339),
				"lease_expires_at": now.Add(30 * time.Minute).Format(time.RFC3339),
			})
		default:
			http.NotFound(w, r)
		}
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
	cmd.SetArgs([]string{"jupyter", "sb_jup_1", "--lab", "--python", "/opt/venv/bin/python", "--json"})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
		_ = pw.Close()
	}()

	var out jupyterOutput
	if err := json.NewDecoder(pr).Decode(&out); err != nil {
		cmdErr := <-errCh
		t.Fatalf("decode output: %v (cmdErr=%v stderr=%q)", err, cmdErr, stderr.String())
	}
	if out.BoxID != "sb_jup_1" || out.Token != readyTok || out.Mode != "lab" || !strings.HasSuffix(out.BrowserURL, "/lab?token="+readyTok) {
		t.Fatalf("unexpected jupyter output: %+v", out)
	}
	if len(gotExecCmd) < 9 || gotExecCmd[7] != "lab" || gotExecCmd[8] != "/opt/venv/bin/python" {
		t.Fatalf("unexpected bootstrap args: %v", gotExecCmd)
	}

	// Hit the forwarded local loopback URL and verify it reaches the mocked remote Jupyter server.
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(out.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET forwarded /api/status = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "started") {
		t.Fatalf("status=%d body=%q", resp.StatusCode, string(body))
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("jupyter command returned error: %v", err)
	}
}
