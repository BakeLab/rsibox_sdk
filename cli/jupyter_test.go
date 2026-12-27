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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		{[]string{"jupyter", "--connect-timeout", "0s"}, "--connect-timeout"},
		{[]string{"jupyter", "--connect-timeout", "61s"}, "--connect-timeout"},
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
	var gotExecEnv map[string]string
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
				Cmd []string          `json:"cmd"`
				Env map[string]string `json:"env"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotExecCmd = body.Cmd
			gotExecEnv = body.Env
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
	if !jupyterTokenRe.MatchString(gotExecEnv["RSIBOX_JUPYTER_TOKEN"]) {
		t.Fatalf("expected 64-hex RSIBOX_JUPYTER_TOKEN in env, got %q", gotExecEnv["RSIBOX_JUPYTER_TOKEN"])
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

func TestJupyterTokenRedactionAndScriptContract(t *testing.T) {
	tok := strings.Repeat("c", 64)
	raw := "http://127.0.0.1:8888/lab?token=" + tok + "\nAuthorization: token abcdef123456\n" + `{"token":"secret_val_999"}` + "\nbare " + tok
	redacted := redactJupyterTokens(raw, tok)
	for _, secret := range []string{tok, "abcdef123456", "secret_val_999"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("secret %q leaked in redacted output: %s", secret, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in %s", redacted)
	}
	for _, mustHave := range []string{
		"umask 077",
		"mkdir -m 700 -p \"$STATE_DIR\"",
		"--noproxy '*'",
		"ProxyHandler({})",
		"jupyter-server>=2.14.0,<3",
		"port-${PORT}.meta",
		"mktemp \"$STATE_DIR/.port-${PORT}.token.XXXXXX\"",
		"RSIBOX_JUPYTER_TOKEN",
	} {
		if !strings.Contains(jupyterRemoteScript, mustHave) {
			t.Fatalf("embedded jupyter_remote.sh missing hardened invariant %q", mustHave)
		}
	}
}

func TestJupyterRemoteScriptFreshStartReattachAndMismatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("jupyter_remote.sh targets POSIX shell")
	}
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	wsA := filepath.Join(dir, "ws-a")
	wsB := filepath.Join(dir, "ws-b")
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	healthyFlag := filepath.Join(dir, "healthy")
	fakePy := filepath.Join(binDir, "fake-python")
	fakePy2 := filepath.Join(binDir, "fake-python2")
	pyBody := `#!/bin/sh
if [ "${1:-}" = "-c" ]; then
  exit 0
fi
touch "$TEST_HEALTHY_FLAG"
sleep 30
`
	for _, p := range []string{fakePy, fakePy2} {
		if err := os.WriteFile(p, []byte(pyBody), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fakeCurl := filepath.Join(binDir, "curl")
	curlBody := `#!/bin/sh
cat >/dev/null
if [ -f "$TEST_HEALTHY_FLAG" ]; then
  printf '200'
else
  printf '000'
fi
`
	if err := os.WriteFile(fakeCurl, []byte(curlBody), 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(jupyterRemoteScript, `STATE_DIR="/run/rsibox-jupyter"`, `STATE_DIR="`+stateDir+`"`, 1)
	cliTok := strings.Repeat("d", 64)

	runScript := func(ws, kind, py, tokEnv string) (string, error) {
		cmd := exec.Command("sh", "-c", script, "rsibox-jupyter", "8899", ws, "no-install", kind, py)
		cmd.Env = []string{
			"PATH=" + binDir + ":/usr/bin:/bin",
			"TEST_HEALTHY_FLAG=" + healthyFlag,
			"RSIBOX_JUPYTER_TOKEN=" + tokEnv,
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(stateDir, "port-8899.pid")); err == nil {
			_ = exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	})

	// 1. Fresh start honors RSIBOX_JUPYTER_TOKEN and writes .token + .meta with 0600 perms.
	out, err := runScript(wsA, "server", fakePy, cliTok)
	if err != nil {
		t.Fatalf("fresh start failed: %v\n%s", err, out)
	}
	payload, err := parseJupyterReadyOutput(out)
	if err != nil || payload.Token != cliTok || payload.Reused {
		t.Fatalf("fresh start payload = %+v, err = %v", payload, err)
	}
	info, err := os.Stat(filepath.Join(stateDir, "port-8899.token"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file stat = %v, err = %v", info, err)
	}

	// 2. Re-attach with matching mode/workspace/python reuses original token (ignores new RSIBOX_JUPYTER_TOKEN).
	out, err = runScript(wsA, "server", fakePy, strings.Repeat("e", 64))
	if err != nil {
		t.Fatalf("re-attach failed: %v\n%s", err, out)
	}
	reused, err := parseJupyterReadyOutput(out)
	if err != nil || reused.Token != cliTok || !reused.Reused {
		t.Fatalf("re-attach payload = %+v, err = %v", reused, err)
	}

	// 3. Re-attach with mismatched mode, workspace, or explicit python exits 1 with actionable message.
	for _, tc := range []struct {
		name, ws, kind, py string
	}{
		{"mode-mismatch", wsA, "lab", fakePy},
		{"workspace-mismatch", wsB, "server", fakePy},
		{"python-mismatch", wsA, "server", fakePy2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runScript(tc.ws, tc.kind, tc.py, "")
			if err == nil || !strings.Contains(out, "--port") {
				t.Fatalf("expected mismatch error suggesting --port, got err=%v out=%q", err, out)
			}
		})
	}
}
