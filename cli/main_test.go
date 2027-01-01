package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testAPIKey = "rsi_test_cli_unit_0123456789abcdef"

type mockGateway struct {
	mu                  sync.Mutex
	server              *httptest.Server
	devicePolls         int
	signedOut           bool
	lastProjectHdr      string
	lastIdempKey        string
	lastCreateBody      []byte
	lastExecCmd         []string
	lastExecTimeoutS    *int
	lastNetworkWaitS    string
	lastNodesProject    string
	lastEnrollProject   string
	sandboxNetwork      string
	allowedHosts        []string
	uploadedFiles       map[string][]byte
	execCalls           int
	sandboxWaitDone     bool
	availableGPUs       []map[string]any
	acceleratorArches   []map[string]any
	lastGroupCreate     []byte
	lastGroupsProject   string
	lastGroupDeleted    string
	execSandboxes       map[string]string
	execEnvsBySandbox   map[string]map[string]string
	execExitBySandbox   map[string]int
	execStderrBySandbox map[string]string
	execCmds            [][]string
	execEnvs            []map[string]string
}

func newMockGateway(t *testing.T) *mockGateway {
	t.Helper()
	mg := &mockGateway{
		sandboxNetwork:      "gateway",
		uploadedFiles:       make(map[string][]byte),
		execSandboxes:       make(map[string]string),
		execEnvsBySandbox:   make(map[string]map[string]string),
		execExitBySandbox:   make(map[string]int),
		execStderrBySandbox: make(map[string]string),
	}
	mg.server = httptest.NewServer(http.HandlerFunc(mg.handle))
	t.Cleanup(mg.server.Close)
	return mg
}

func (mg *mockGateway) handle(w http.ResponseWriter, r *http.Request) {
	mg.mu.Lock()
	if p := r.Header.Get("X-Breadboard-Project"); p != "" {
		mg.lastProjectHdr = p
	}
	if k := r.Header.Get("Idempotency-Key"); k != "" {
		mg.lastIdempKey = k
	}
	mg.mu.Unlock()

	writeResp := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}

	sampleBox := func(id, state, network string) map[string]any {
		return map[string]any{
			"id":               id,
			"name":             "demo-box",
			"project_id":       "default",
			"state":            state,
			"lifecycle_seq":    2,
			"state_changed_ms": 1700000001000,
			"created_ms":       1700000000000,
			"retry_count":      0,
			"network":          network,
			"allowed_hosts":    mg.allowedHosts,
			"region":           "sg",
			"hardware": map[string]any{
				"cpu": map[string]any{"arch": "x86_64"},
			},
			"tunnels": []map[string]any{
				{"port": 8888, "host": "demo0123456789abcdefghijkl.tunnel.example.net", "tls_port": 443},
			},
			"spec": map[string]any{
				"runtime": "sandbox-vm",
				"cpu":     map[string]any{"vcpus": 2, "memory_mb": 4096},
				"disk_mb": 51200,
				"network": network,
				"ingress": map[string]any{"ports": []int{8888}, "allow_cidrs": []string{"0.0.0.0/0"}},
			},
		}
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/auth/device/code":
		writeResp(http.StatusOK, map[string]any{
			"device_code":      "dev-code-123",
			"user_code":        "ABCD-1234",
			"verification_uri": mg.server.URL + "/device",
			"expires_in":       300,
			"interval":         0,
		})

	case r.Method == http.MethodPost && r.URL.Path == "/api/auth/device/token":
		mg.mu.Lock()
		mg.devicePolls++
		poll := mg.devicePolls
		mg.mu.Unlock()
		if poll == 1 {
			writeResp(http.StatusBadRequest, map[string]any{"error": "authorization_pending"})
			return
		}
		writeResp(http.StatusOK, map[string]any{
			"access_token": "sess_browser_token_abcdef",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})

	case r.Method == http.MethodPost && r.URL.Path == "/api/auth/sign-out":
		mg.mu.Lock()
		mg.signedOut = true
		mg.mu.Unlock()
		writeResp(http.StatusOK, map[string]any{"ok": true})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/me":
		if r.Header.Get("Authorization") == "" {
			writeResp(http.StatusUnauthorized, map[string]any{"error": "unauthorized", "message": "missing token"})
			return
		}
		writeResp(http.StatusOK, map[string]any{
			"via": "api_key",
			"user": map[string]any{
				"id":    "usr_01",
				"email": "dev@example.com",
				"name":  "Dev User",
			},
			"organization": map[string]any{
				"id":   "org_01",
				"slug": "bakelab",
				"name": "BakeLab",
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/compute/healthz":
		writeResp(http.StatusOK, map[string]any{"ok": true, "sandbox_features": []string{"ingress"}})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
		writeResp(http.StatusOK, map[string]any{
			"items": []map[string]any{
				{"id": "proj_1", "slug": "default", "name": "Default Project"},
				{"id": "proj_2", "slug": "ml-lab", "name": "ML Lab"},
			},
		})

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/projects/") && strings.HasSuffix(r.URL.Path, "/offers"):
		slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/projects/"), "/offers")
		gpusResp := map[string]any{
			"classes": []string{"cuda"},
			"models":  []string{"rtx5080"},
			"offered": []string{"rtx5080"},
			"per_gpu_limits": []map[string]any{
				{"vcpus": 16, "memory_mb": 65536, "disk_mb": 204800},
			},
		}
		mg.mu.Lock()
		avail := mg.availableGPUs
		arches := mg.acceleratorArches
		mg.mu.Unlock()
		if avail != nil {
			gpusResp["available"] = avail
		}
		resp := map[string]any{
			"project": slug,
			"gpus":    gpusResp,
			"limits": map[string]any{
				"max_sandboxes":    10,
				"max_accelerators": 4,
				"max_vcpus":        64,
				"max_memory_mb":    262144,
				"max_life_seconds": 86400,
			},
		}
		if arches != nil {
			resp["accelerator_arches"] = arches
		}
		writeResp(http.StatusOK, resp)

	case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes":
		body, _ := io.ReadAll(r.Body)
		mg.mu.Lock()
		mg.lastCreateBody = body
		mg.mu.Unlock()
		writeResp(http.StatusCreated, sampleBox("sb_new_1", "creating", "gateway"))

	case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes":
		writeResp(http.StatusOK, map[string]any{
			"items": []map[string]any{sampleBox("sb_123", "running", "gateway")},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_new_1/wait":
		mg.mu.Lock()
		mg.sandboxWaitDone = true
		mg.mu.Unlock()
		writeResp(http.StatusOK, sampleBox("sb_new_1", "running", "gateway"))

	case r.Method == http.MethodGet && (r.URL.Path == "/compute/v1/sandboxes/sb_123" || r.URL.Path == "/compute/v1/sandboxes/sb_new_1"):
		id := filepath.Base(r.URL.Path)
		state := "running"
		if id == "sb_new_1" {
			mg.mu.Lock()
			if !mg.sandboxWaitDone {
				state = "creating"
			}
			mg.mu.Unlock()
		}
		writeResp(http.StatusOK, sampleBox(id, state, mg.sandboxNetwork))

	case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_123/gpu":
		util := 0.75
		used := int64(8 * 1024 * 1024 * 1024)
		total := int64(16 * 1024 * 1024 * 1024)
		writeResp(http.StatusOK, map[string]any{
			"observed_ms": 1700000002000,
			"devices": []map[string]any{
				{"model": "rtx5080", "utilization_ratio": util, "memory_used_bytes": used, "memory_total_bytes": total},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_123/events":
		writeResp(http.StatusOK, map[string]any{
			"truncated": false,
			"items": []map[string]any{
				{"seq": 1, "state": "creating", "ts_ms": 1700000000000},
				{"seq": 2, "state": "running", "ts_ms": 1700000001000},
			},
		})

	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec"):
		var body struct {
			Cmd      []string          `json:"cmd"`
			TimeoutS *int              `json:"timeout_s"`
			Env      map[string]string `json:"env"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sandboxID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/compute/v1/sandboxes/"), "/exec")
		mg.mu.Lock()
		mg.execCalls++
		callNum := mg.execCalls
		mg.lastExecCmd = body.Cmd
		mg.lastExecTimeoutS = body.TimeoutS
		mg.execCmds = append(mg.execCmds, slices.Clone(body.Cmd))
		execID := "exec_1"
		if sandboxID != "sb_123" {
			execID = fmt.Sprintf("exec_%d", callNum)
		}
		mg.execSandboxes[execID] = sandboxID
		if body.Env != nil {
			envCopy := make(map[string]string, len(body.Env))
			for k, v := range body.Env {
				envCopy[k] = v
			}
			mg.execEnvsBySandbox[sandboxID] = envCopy
			mg.execEnvs = append(mg.execEnvs, envCopy)
		} else {
			mg.execEnvs = append(mg.execEnvs, nil)
		}
		mg.mu.Unlock()
		writeResp(http.StatusAccepted, map[string]any{"exec_id": execID, "run_id": "run_1"})

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/compute/v1/execs/") && strings.HasSuffix(r.URL.Path, "/output"):
		execID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/compute/v1/execs/"), "/output")
		mg.mu.Lock()
		sandboxID := mg.execSandboxes[execID]
		if sandboxID == "" {
			sandboxID = "sb_123"
		}
		exitCode := mg.execExitBySandbox[sandboxID]
		stderrData := mg.execStderrBySandbox[sandboxID]
		mg.mu.Unlock()
		stdoutData := "hello from sandbox\n"
		if sandboxID != "sb_123" {
			stdoutData = fmt.Sprintf("hello from %s\n", sandboxID)
		}
		stderrSegments := []map[string]any{}
		stderrNext := 0
		if stderrData != "" {
			stderrSegments = []map[string]any{
				{"id": 1, "data": stderrData, "ts_ms": 1700000003000, "timestamp": time.UnixMilli(1700000003000).UTC()},
			}
			stderrNext = 1
		}
		writeResp(http.StatusOK, map[string]any{
			"exec": map[string]any{
				"exec_id":    execID,
				"run_id":     "run_1",
				"sandbox_id": sandboxID,
				"state":      "done",
				"exit_code":  exitCode,
				"oom_killed": false,
			},
			"output_complete": true,
			"stdout": map[string]any{
				"next_since": 1,
				"segments": []map[string]any{
					{"id": 1, "data": stdoutData, "ts_ms": 1700000003000, "timestamp": time.UnixMilli(1700000003000).UTC()},
				},
			},
			"stderr": map[string]any{
				"next_since": stderrNext,
				"segments":   stderrSegments,
			},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_123/files":
		mr, err := r.MultipartReader()
		if err != nil {
			writeResp(http.StatusBadRequest, map[string]any{"error": "bad_multipart"})
			return
		}
		part, err := mr.NextPart()
		if err != nil {
			writeResp(http.StatusBadRequest, map[string]any{"error": "missing_file"})
			return
		}
		data, _ := io.ReadAll(part)
		sum := sha256.Sum256(data)
		mg.mu.Lock()
		mg.uploadedFiles[r.Header.Get("X-BB-File-Path")] = data
		mg.mu.Unlock()
		writeResp(http.StatusOK, map[string]any{
			"size":   len(data),
			"sha256": hex.EncodeToString(sum[:]),
		})

	case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_123/files":
		mg.mu.Lock()
		data := mg.uploadedFiles[r.URL.Query().Get("path")]
		mg.mu.Unlock()
		if data == nil {
			data = []byte("downloaded content\n")
		}
		sum := sha256.Sum256(data)
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		p1, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
		_, _ = p1.Write(data)
		p2, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json"}})
		_ = json.NewEncoder(p2).Encode(map[string]any{"size": len(data), "sha256": hex.EncodeToString(sum[:])})
		_ = mw.Close()
		w.Header().Set("Content-Type", "multipart/mixed; boundary="+mw.Boundary())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())

	case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_123/network":
		var req struct {
			Network      string   `json:"network"`
			AllowedHosts []string `json:"allowed_hosts"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mg.mu.Lock()
		mg.lastNetworkWaitS = r.URL.Query().Get("wait_s")
		mg.sandboxNetwork = req.Network
		mg.allowedHosts = req.AllowedHosts
		mg.mu.Unlock()
		writeResp(http.StatusOK, map[string]any{
			"sandbox_id":    "sb_123",
			"network":       req.Network,
			"allowed_hosts": req.AllowedHosts,
		})

	case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_123/stop":
		writeResp(http.StatusOK, map[string]any{"sandbox_id": "sb_123", "state": "terminating"})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/nodes/enroll-ticket":
		var req struct {
			Name    string `json:"name"`
			Project string `json:"project"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mg.mu.Lock()
		mg.lastEnrollProject = req.Project
		mg.mu.Unlock()
		proj := req.Project
		if proj == "" {
			proj = "default"
		}
		writeResp(http.StatusOK, map[string]any{
			"node_id":       "node_01",
			"name":          req.Name,
			"organization":  "bakelab",
			"project":       proj,
			"zone":          "sg",
			"endpoint":      "https://node.example.net",
			"enroll_ticket": "bbe_test_ticket_0123456789",
			"expires_at_ms": 1800000000000,
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/nodes":
		mg.mu.Lock()
		mg.lastNodesProject = r.URL.Query().Get("project")
		mg.mu.Unlock()
		writeResp(http.StatusOK, map[string]any{
			"items": []map[string]any{
				{
					"node_id":      "node_01",
					"name":         "gpu-worker-1",
					"organization": "bakelab",
					"zone":         "sg",
					"online":       true,
					"vcpus":        64,
					"memory_mb":    262144,
					"projects":     []string{"default"},
					"gpus":         []map[string]any{{"model": "rtx5080", "count": 4}},
					"boxes":        []map[string]any{},
				},
			},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/groups":
		body, _ := io.ReadAll(r.Body)
		mg.mu.Lock()
		mg.lastGroupCreate = body
		mg.mu.Unlock()
		var parsed struct {
			Name     string `json:"name"`
			FailFast bool   `json:"fail_fast"`
			Roles    []struct {
				Role  string `json:"role"`
				Count int    `json:"count"`
			} `json:"roles"`
		}
		_ = json.Unmarshal(body, &parsed)
		peers := make([]map[string]any, 0)
		members := make([]map[string]any, 0)
		rank := 0
		for _, role := range parsed.Roles {
			for range role.Count {
				sbID := fmt.Sprintf("sb_grp_%d", rank)
				peers = append(peers, map[string]any{
					"rank":       rank,
					"role":       role.Role,
					"sandbox_id": sbID,
				})
				members = append(members, sampleBox(sbID, "running", "gateway"))
				rank++
			}
		}
		writeResp(http.StatusOK, map[string]any{
			"group_id":    "grp_123",
			"project_id":  "proj_1",
			"name":        parsed.Name,
			"fail_fast":   parsed.FailFast,
			"created_ms":  1700000000000,
			"world_size":  rank,
			"master_addr": "198.51.100.10",
			"master_port": 29500,
			"peers":       peers,
			"members":     members,
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/groups":
		mg.mu.Lock()
		mg.lastGroupsProject = r.URL.Query().Get("project")
		mg.mu.Unlock()
		writeResp(http.StatusOK, map[string]any{
			"items": []map[string]any{
				{
					"group_id":    "grp_123",
					"project_id":  "proj_1",
					"name":        "train-2n",
					"fail_fast":   true,
					"created_ms":  1700000000000,
					"world_size":  2,
					"master_addr": "198.51.100.10",
					"master_port": 29500,
					"peers": []map[string]any{
						{"rank": 0, "role": "head", "sandbox_id": "sb_grp_0"},
						{"rank": 1, "role": "worker", "sandbox_id": "sb_grp_1"},
					},
					"members": []map[string]any{
						sampleBox("sb_grp_0", "running", "gateway"),
						sampleBox("sb_grp_1", "running", "gateway"),
					},
				},
			},
		})

	case r.Method == http.MethodGet && r.URL.Path == "/v1/groups/grp_123":
		writeResp(http.StatusOK, map[string]any{
			"group_id":    "grp_123",
			"project_id":  "proj_1",
			"name":        "train-2n",
			"fail_fast":   true,
			"created_ms":  1700000000000,
			"world_size":  2,
			"master_addr": "198.51.100.10",
			"master_port": 29500,
			"peers": []map[string]any{
				{"rank": 0, "role": "head", "sandbox_id": "sb_grp_0"},
				{"rank": 1, "role": "worker", "sandbox_id": "sb_grp_1"},
			},
			"members": []map[string]any{
				sampleBox("sb_grp_0", "running", "gateway"),
				sampleBox("sb_grp_1", "running", "gateway"),
			},
		})

	case r.Method == http.MethodDelete && r.URL.Path == "/v1/groups/grp_123":
		mg.mu.Lock()
		mg.lastGroupDeleted = "grp_123"
		mg.mu.Unlock()
		writeResp(http.StatusOK, map[string]any{
			"group_id": "grp_123",
			"results": []map[string]any{
				{"sandbox_id": "sb_grp_0", "state": "terminating"},
				{"sandbox_id": "sb_grp_1", "state": "terminating"},
			},
		})

	default:
		writeResp(http.StatusNotFound, map[string]any{"error": "not_found", "message": r.Method + " " + r.URL.Path})
	}
}

func runCLI(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newRootCmd()
	var outBuf, errBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return outBuf.String(), errBuf.String(), err
}

func runCLIWithInput(t *testing.T, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newRootCmd()
	var outBuf, errBuf bytes.Buffer
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&outBuf)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return outBuf.String(), errBuf.String(), err
}

func setupCLIEnv(t *testing.T, baseURL, apiKey string) string {
	t.Helper()
	cfgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("RSIBOX_API_URL", baseURL)
	t.Setenv("RSIBOX_API_KEY", apiKey)
	t.Setenv("RSIBOX_PROJECT", "")
	return cfgDir
}

func TestVersionAndInvokedAs(t *testing.T) {
	t.Setenv("RSIBOX_INVOKED_AS", "rsi")
	out, _, err := runCLI(t, "version")
	if err != nil {
		t.Fatalf("version error: %v", err)
	}
	if strings.TrimSpace(out) != version {
		t.Fatalf("version = %q, want %q", strings.TrimSpace(out), version)
	}

	out, _, err = runCLI(t, "--version")
	if err != nil {
		t.Fatalf("--version error: %v", err)
	}
	if strings.TrimSpace(out) != version {
		t.Fatalf("--version = %q, want %q", strings.TrimSpace(out), version)
	}

	cmd := newRootCmd()
	if cmd.Use != "rsi" {
		t.Fatalf("root Use = %q, want rsi", cmd.Use)
	}
}

func TestDeviceLoginLogoutAndDoctor(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, "")

	prevDef := deviceDefaultPollInterval
	prevMin := devicePollMinInterval
	deviceDefaultPollInterval = 5 * time.Millisecond
	devicePollMinInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		deviceDefaultPollInterval = prevDef
		devicePollMinInterval = prevMin
	})

	out, errOut, err := runCLI(t, "login")
	if err != nil {
		t.Fatalf("login failed: %v (stderr=%s)", err, errOut)
	}
	if !strings.Contains(errOut, "ABCD-1234") {
		t.Fatalf("expected user code on stderr, got: %q", errOut)
	}
	if !strings.Contains(out, "Signed in to "+mg.server.URL) {
		t.Fatalf("unexpected login stdout: %q", out)
	}

	// Verify session saved & doctor --json passes.
	docOut, _, err := runCLI(t, "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor --json failed: %v (out=%s)", err, docOut)
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(docOut), &report); err != nil {
		t.Fatalf("parse doctor JSON: %v", err)
	}
	if !report.OK {
		t.Fatalf("expected doctor OK=true, got %+v", report)
	}

	// Logout revokes and removes session.
	out, _, err = runCLI(t, "logout")
	if err != nil {
		t.Fatalf("logout failed: %v", err)
	}
	if !strings.Contains(out, "Signed out") {
		t.Fatalf("unexpected logout output: %q", out)
	}
	mg.mu.Lock()
	signedOut := mg.signedOut
	mg.mu.Unlock()
	if !signedOut {
		t.Fatal("expected /api/auth/sign-out to be called")
	}

	// Doctor without credentials fails with exit code 1.
	_, _, err = runCLI(t, "doctor", "--json")
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 1 {
		t.Fatalf("expected doctor exit code 1 when logged out, got: %v", err)
	}
}

func TestProjectsCommands(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	out, _, err := runCLI(t, "project", "list", "--json")
	if err != nil {
		t.Fatalf("project list failed: %v", err)
	}
	if !strings.Contains(out, `"ml-lab"`) {
		t.Fatalf("unexpected project list JSON: %s", out)
	}

	out, _, err = runCLI(t, "project", "use", "ml-lab")
	if err != nil {
		t.Fatalf("project use failed: %v", err)
	}
	if !strings.Contains(out, "ml-lab") {
		t.Fatalf("unexpected project use output: %q", out)
	}

	// Offers should pick up saved default project ml-lab.
	out, _, err = runCLI(t, "project", "offers", "--json")
	if err != nil {
		t.Fatalf("project offers failed: %v", err)
	}
	var offers map[string]any
	if err := json.Unmarshal([]byte(out), &offers); err != nil {
		t.Fatalf("parse offers JSON: %v", err)
	}
	if offers["project"] != "ml-lab" {
		t.Fatalf("offers.project = %v, want ml-lab", offers["project"])
	}
}

func TestBoxLifecycleAndFileTransfer(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	// Create + wait
	out, _, err := runCLI(t, "box", "create", "--name", "demo-box", "--accelerator", "rtx5080:1",
		"--cores", "2", "--memory", "4GiB", "--disk", "50GiB", "--life", "2h",
		"--ingress-port", "8888", "--idempotency-key", "create-key-1", "--json")
	if err != nil {
		t.Fatalf("box create failed: %v", err)
	}
	if !strings.Contains(out, `"sb_new_1"`) || !strings.Contains(out, `"running"`) {
		t.Fatalf("unexpected box create JSON: %s", out)
	}

	// List
	out, _, err = runCLI(t, "box", "ls", "--state", "running", "--limit", "10", "--json")
	if err != nil {
		t.Fatalf("box ls failed: %v", err)
	}
	if !strings.Contains(out, `"sb_123"`) {
		t.Fatalf("unexpected box ls JSON: %s", out)
	}

	// Get (human summary default + --json raw JSON)
	out, _, err = runCLI(t, "box", "get", "sb_123")
	if err != nil {
		t.Fatalf("box get summary failed: %v", err)
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("box get without --json should output summary, got JSON:\n%s", out)
	}
	for _, want := range []string{"ID:", "sb_123", "Name:", "demo-box", "State:", "running", "Region:", "sg", "Resources:", "2 vCPUs, 4 GiB memory, 50 GiB disk", "Network:", "gateway", "Created:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("box get summary missing %q:\n%s", want, out)
		}
	}
	out, _, err = runCLI(t, "box", "get", "sb_123", "--json=false")
	if err != nil {
		t.Fatalf("box get --json=false failed: %v", err)
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, "ID:") {
		t.Fatalf("box get --json=false should output summary, got:\n%s", out)
	}
	out, _, err = runCLI(t, "box", "get", "sb_123", "--json")
	if err != nil {
		t.Fatalf("box get --json failed: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, `"sb_123"`) {
		t.Fatalf("unexpected box get JSON: %s", out)
	}

	// GPU & events
	out, _, err = runCLI(t, "box", "gpu", "sb_123", "--json")
	if err != nil || !strings.Contains(out, `"rtx5080"`) {
		t.Fatalf("box gpu failed: err=%v out=%s", err, out)
	}
	out, _, err = runCLI(t, "box", "events", "sb_123", "--json")
	if err != nil || !strings.Contains(out, `"running"`) {
		t.Fatalf("box events failed: err=%v out=%s", err, out)
	}

	// Exec foreground + detached + logs
	out, _, err = runCLI(t, "box", "exec", "--cwd", "/tmp", "--env", "FOO=bar", "sb_123", "--", "echo", "hi")
	if err != nil || !strings.Contains(out, "hello from sandbox") {
		t.Fatalf("box exec failed: err=%v out=%q", err, out)
	}
	out, _, err = runCLI(t, "box", "exec", "-d", "--json", "sb_123", "--", "sleep", "1")
	if err != nil || !strings.Contains(out, `"exec_1"`) {
		t.Fatalf("box exec -d failed: err=%v out=%s", err, out)
	}
	out, _, err = runCLI(t, "box", "logs", "-f", "--json", "exec_1")
	if err != nil || !strings.Contains(out, "hello from sandbox") {
		t.Fatalf("box logs failed: err=%v out=%s", err, out)
	}

	// Upload + Download roundtrip
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "in.txt")
	dstFile := filepath.Join(tmpDir, "out.txt")
	payload := []byte("rsibox cli transfer test payload\n")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = runCLI(t, "box", "upload", "--mode", "0644", "sb_123", srcFile, "tmp/in.txt")
	if err != nil || !strings.Contains(out, "Uploaded") {
		t.Fatalf("box upload failed: err=%v out=%q", err, out)
	}
	out, _, err = runCLI(t, "box", "download", "sb_123", "tmp/in.txt", dstFile)
	if err != nil || !strings.Contains(out, "Downloaded") {
		t.Fatalf("box download failed: err=%v out=%q", err, out)
	}
	got, err := os.ReadFile(dstFile)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded bytes = %q, want %q (err=%v)", got, payload, err)
	}

	// Network (always confirms with wait_s=25) + Stop
	out, _, err = runCLI(t, "box", "network", "sb_123", "--network", "gateway", "--allow-host", "pypi.org", "--json")
	if err != nil || !strings.Contains(out, `"pypi.org"`) {
		t.Fatalf("box network failed: err=%v out=%s", err, out)
	}
	mg.mu.Lock()
	gotWaitS := mg.lastNetworkWaitS
	mg.mu.Unlock()
	if gotWaitS != "25" {
		t.Fatalf("box network wait_s = %q, want 25", gotWaitS)
	}
	out, _, err = runCLI(t, "box", "stop", "sb_123", "--json")
	if err != nil || !strings.Contains(out, `"terminating"`) {
		t.Fatalf("box stop failed: err=%v out=%s", err, out)
	}
}

func TestEnrollAndNodesList(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)
	t.Setenv("RSIBOX_PROJECT", "default")

	// Persistent --project works after subcommand...
	out, _, err := runCLI(t, "enroll", "gpu-worker-1", "--project", "ml-lab")
	if err != nil {
		t.Fatalf("enroll failed: %v", err)
	}
	if !strings.Contains(out, "node_01") || !strings.Contains(out, "bbe_test_ticket_0123456789") || !strings.Contains(out, "--enroll-ticket-stdin") {
		t.Fatalf("unexpected enroll output:\n%s", out)
	}
	if strings.Contains(out, "enroll --endpoint") || strings.Contains(out, "--ticket ") {
		t.Fatal("enrollment output invokes unsupported CLI flags")
	}
	mg.mu.Lock()
	enrollProj := mg.lastEnrollProject
	mg.mu.Unlock()
	if enrollProj != "ml-lab" {
		t.Fatalf("enroll project = %q, want ml-lab", enrollProj)
	}

	// ...and before subcommand, and with -p shorthand.
	_, _, err = runCLI(t, "--project", "ml-lab", "enroll", "gpu-worker-1")
	if err != nil {
		t.Fatalf("--project enroll failed: %v", err)
	}
	_, _, err = runCLI(t, "enroll", "-p", "ml-lab", "gpu-worker-1")
	if err != nil {
		t.Fatalf("enroll -p failed: %v", err)
	}

	// nodes list without explicit --project must NOT over-filter by RSIBOX_PROJECT.
	out, _, err = runCLI(t, "nodes", "list", "--json")
	if err != nil {
		t.Fatalf("nodes list --json failed: %v", err)
	}
	if !strings.Contains(out, `"gpu-worker-1"`) || !strings.Contains(out, `"rtx5080"`) {
		t.Fatalf("unexpected nodes list JSON:\n%s", out)
	}
	mg.mu.Lock()
	nodesProj := mg.lastNodesProject
	mg.mu.Unlock()
	if nodesProj != "" {
		t.Fatalf("nodes list without --project sent project=%q, want empty", nodesProj)
	}

	// nodes list with explicit persistent --project / -p in either position filters by project.
	for _, args := range [][]string{
		{"--project", "ml-lab", "nodes", "list", "--json"},
		{"nodes", "list", "--project", "ml-lab", "--json"},
		{"nodes", "list", "-p", "ml-lab", "--json"},
	} {
		mg.mu.Lock()
		mg.lastNodesProject = ""
		mg.mu.Unlock()
		if _, _, err := runCLI(t, args...); err != nil {
			t.Fatalf("runCLI(%v) failed: %v", args, err)
		}
		mg.mu.Lock()
		got := mg.lastNodesProject
		mg.mu.Unlock()
		if got != "ml-lab" {
			t.Fatalf("runCLI(%v) sent project=%q, want ml-lab", args, got)
		}
	}
}

func TestCLIFlagHygieneAndTimeouts(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	// Removed internal/redundant/dead flags must be rejected.
	removedCases := [][]string{
		{"box", "create", "--memory-limit-mb", "4096"},
		{"box", "create", "--hardware-profile", "abc123"},
		{"box", "create", "--memory-mb", "4096"},
		{"box", "create", "--disk-mb", "51200"},
		{"box", "network", "sb_123", "--network", "gateway", "--wait"},
		{"enroll", "gpu-worker-1", "--print-command"},
	}
	for _, args := range removedCases {
		_, _, err := runCLI(t, args...)
		if err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("runCLI(%v) error = %v, want unknown flag error", args, err)
		}
	}

	// Empty --memory / --disk gives a clear error.
	for _, args := range [][]string{
		{"box", "create", "--memory", ""},
		{"box", "create", "--disk", "bogus"},
	} {
		if _, _, err := runCLI(t, args...); err == nil {
			t.Fatalf("runCLI(%v) succeeded, want validation error", args)
		}
	}

	// box exec --timeout accepts Go durations and bare integer seconds.
	execTimeoutCases := []struct {
		raw  string
		want int
	}{
		{"60s", 60},
		{"10m", 600},
		{"1h30m", 5400},
		{"1.5m", 90},
		{"45", 45},
	}
	for _, tc := range execTimeoutCases {
		mg.mu.Lock()
		mg.lastExecTimeoutS = nil
		mg.mu.Unlock()
		_, _, err := runCLI(t, "box", "exec", "--timeout", tc.raw, "sb_123", "--", "echo", "hi")
		if err != nil {
			t.Fatalf("box exec --timeout %q failed: %v", tc.raw, err)
		}
		mg.mu.Lock()
		got := mg.lastExecTimeoutS
		mg.mu.Unlock()
		if got == nil || *got != tc.want {
			t.Fatalf("box exec --timeout %q sent timeout_s=%v, want %d", tc.raw, got, tc.want)
		}
	}

	// box package-set --timeout accepts Go durations and bare integer seconds.
	pkgTimeoutCases := []struct {
		raw  string
		want int
	}{
		{"30m", 1800},
		{"120", 120},
	}
	for _, tc := range pkgTimeoutCases {
		mg.mu.Lock()
		mg.lastExecTimeoutS = nil
		mg.mu.Unlock()
		_, _, err := runCLI(t, "box", "package-set", "--timeout", tc.raw, "sb_123", "docker")
		if err != nil {
			t.Fatalf("box package-set --timeout %q failed: %v", tc.raw, err)
		}
		mg.mu.Lock()
		got := mg.lastExecTimeoutS
		mg.mu.Unlock()
		if got == nil || *got != tc.want {
			t.Fatalf("box package-set --timeout %q sent timeout_s=%v, want %d", tc.raw, got, tc.want)
		}
	}

	// Invalid timeouts are rejected cleanly.
	for _, bad := range []string{"", "0", "-5", "500ms", "1.5s", "not-a-duration"} {
		if _, _, err := runCLI(t, "box", "exec", "--timeout", bad, "sb_123", "--", "echo", "hi"); err == nil {
			t.Fatalf("box exec --timeout %q succeeded, want error", bad)
		}
		if _, _, err := runCLI(t, "box", "package-set", "--timeout", bad, "sb_123", "docker"); err == nil {
			t.Fatalf("box package-set --timeout %q succeeded, want error", bad)
		}
	}
}

func TestBoxDirectFileTransfer(t *testing.T) {
	const putToken = "cli_direct_put_ticket_01"
	const getToken = "cli_direct_get_ticket_02"

	var (
		mu            sync.Mutex
		stored        []byte
		nodePutCalls  int
		nodeGetCalls  int
		gwLegacyCalls int
	)

	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), testAPIKey) {
			t.Errorf("CLI leaked RSIBox API key to direct node")
		}
		if r.Header.Get("X-Breadboard-Project") != "" {
			t.Errorf("CLI leaked X-Breadboard-Project to direct node")
		}
		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("Authorization") != "Bearer "+putToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			body, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(body)
			mu.Lock()
			stored = body
			nodePutCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"size": len(body), "sha256": hex.EncodeToString(sum[:])})
		case http.MethodGet:
			if r.Header.Get("Authorization") != "Bearer "+getToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			data := append([]byte(nil), stored...)
			nodeGetCalls++
			mu.Unlock()
			sum := sha256.Sum256(data)
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			p1, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
			_, _ = p1.Write(data)
			p2, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json"}})
			_ = json.NewEncoder(p2).Encode(map[string]any{"size": len(data), "sha256": hex.EncodeToString(sum[:])})
			_ = mw.Close()
			w.Header().Set("Content-Type", "multipart/mixed; boundary="+mw.Boundary())
			_, _ = w.Write(buf.Bytes())
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(nodeSrv.Close)

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_dir/files/direct-transfer" {
			var req struct {
				Op string `json:"op"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			tok, method := putToken, "PUT"
			if req.Op == "get" {
				tok, method = getToken, "GET"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available": true,
				"url":       nodeSrv.URL + "/v1/direct-file",
				"method":    method,
				"token":     tok,
			})
			return
		}
		if r.URL.Path == "/compute/v1/sandboxes/sb_dir/files" {
			mu.Lock()
			gwLegacyCalls++
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(gwSrv.Close)

	setupCLIEnv(t, gwSrv.URL, testAPIKey)
	t.Setenv("RSIBOX_PROJECT", "default")

	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "direct.bin")
	dstFile := filepath.Join(tmpDir, "downloaded.bin")
	payload := bytes.Repeat([]byte("d"), 64<<10)
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := runCLI(t, "box", "upload", "--mode", "0644", "sb_dir", srcFile, "tmp/direct.bin")
	if err != nil || !strings.Contains(out, "Uploaded") {
		t.Fatalf("box upload direct failed: err=%v out=%q", err, out)
	}
	out, _, err = runCLI(t, "box", "download", "sb_dir", "tmp/direct.bin", dstFile)
	if err != nil || !strings.Contains(out, "Downloaded") {
		t.Fatalf("box download direct failed: err=%v out=%q", err, out)
	}
	got, err := os.ReadFile(dstFile)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded bytes = %q, want %q (err=%v)", got, payload, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if nodePutCalls != 1 || nodeGetCalls != 1 || gwLegacyCalls != 0 {
		t.Fatalf("unexpected call counts: nodePut=%d nodeGet=%d gwLegacy=%d", nodePutCalls, nodeGetCalls, gwLegacyCalls)
	}
}

func TestBoxWaitInlineAndQuiesce(t *testing.T) {
	const done = `{"sandbox_id":"sb","exec_id":"ex","run_id":"run","state":"done","exit_code":0,"oom_killed":false}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /compute/v1/sandboxes/sb/wait?until_state=running&wait_s=25":
			_, _ = io.WriteString(w, `{"id":"sb","state":"running"}`)
		case "POST /compute/v1/sandboxes/sb/exec?wait_s=25":
			_, _ = io.WriteString(w, `{"exec_id":"ex","run_id":"run","exec":`+done+`,
				"stdout":{"segments":[{"data":"inline"}],"next_since":1},
				"stderr":{"segments":[],"next_since":0},"output_complete":true}`)
		case "POST /compute/v1/sandboxes/sb/quiesce":
			if r.Header.Get("Idempotency-Key") != "verify" {
				t.Error("missing quiesce key")
			}
			_, _ = io.WriteString(w, done)
		case "POST /compute/v1/sandboxes/sb/files":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = fmt.Fprintf(w, `{"size":5,"sha256":"%x"}`, sha256.Sum256([]byte("small")))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	setupCLIEnv(t, server.URL, testAPIKey)
	src := filepath.Join(t.TempDir(), "small")
	if err := os.WriteFile(src, []byte("small"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"box", "wait", "sb", "--json"}, `"running"`},
		{[]string{"box", "wait", "sb"}, "running"},
		{[]string{"box", "exec", "--json", "sb", "--", "echo", "inline"}, `"inline"`},
		{[]string{"box", "quiesce", "--idempotency-key", "verify", "--json", "sb"}, `"done"`},
		{[]string{"box", "quiesce", "--idempotency-key", "verify", "sb"}, "sb\tdone"},
		{[]string{"box", "upload", "sb", src, "tmp/small"}, "Uploaded 5 bytes"},
	} {
		out, _, err := runCLI(t, tc.args...)
		if err != nil || !strings.Contains(out, tc.want) {
			t.Errorf("%v returned %s, %v", tc.args, out, err)
		}
	}
	if _, _, err := runCLI(t, "box", "quiesce", "--idempotency-key", "", "sb"); err == nil {
		t.Fatal("expected error for explicit empty --idempotency-key")
	}
}

func TestBoxCreateGPUAndPackageSet(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	for _, tc := range []struct {
		flag      string
		spec      string
		wantModel string
		wantCount int
	}{
		{"--gpu", "rtx5080:1", "rtx5080", 1},
		{"--accelerator", "rtx5080:2", "rtx5080", 2},
	} {
		mg.mu.Lock()
		mg.lastCreateBody = nil
		mg.mu.Unlock()
		if _, _, err := runCLI(t, "box", "create", tc.flag, tc.spec, "--no-wait", "--json"); err != nil {
			t.Fatalf("box create %s %s failed: %v", tc.flag, tc.spec, err)
		}
		mg.mu.Lock()
		raw := mg.lastCreateBody
		mg.mu.Unlock()
		var req struct {
			Spec struct {
				Accelerator *struct {
					Model string `json:"model"`
					Count int    `json:"count"`
				} `json:"accelerator"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("unmarshal create body: %v (raw=%s)", err, raw)
		}
		if req.Spec.Accelerator == nil || req.Spec.Accelerator.Model != tc.wantModel || req.Spec.Accelerator.Count != tc.wantCount {
			t.Fatalf("box create %s %s sent accelerator=%+v, want model=%q count=%d", tc.flag, tc.spec, req.Spec.Accelerator, tc.wantModel, tc.wantCount)
		}
	}

	if _, _, err := runCLI(t, "box", "create", "--gpu", "rtx5080:1", "--accelerator", "rtx5080:1", "--no-wait"); err == nil {
		t.Fatal("expected error when both --gpu and --accelerator are provided")
	}

	for _, preset := range []string{"gpu", "accelerator"} {
		mg.mu.Lock()
		mg.lastExecCmd = nil
		mg.mu.Unlock()
		if _, _, err := runCLI(t, "box", "package-set", "sb_123", preset); err != nil {
			t.Fatalf("box package-set %s failed: %v", preset, err)
		}
		mg.mu.Lock()
		gotCmd := slices.Clone(mg.lastExecCmd)
		mg.mu.Unlock()
		wantCmd := []string{"bb-guest-agent", "package-set", "accelerator"}
		if !slices.Equal(gotCmd, wantCmd) {
			t.Fatalf("box package-set %s ran %v, want %v", preset, gotCmd, wantCmd)
		}
	}

	if _, _, err := runCLI(t, "box", "package-set", "sb_123", "unknown"); err == nil {
		t.Fatal("expected error for unsupported package-set preset")
	}
}

func TestBoxCreateRecursive(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)
	for _, enabled := range []bool{true, false} {
		args := []string{"box", "create", "--no-wait", "--json"}
		if enabled {
			args = append(args, "--recursive")
		}
		if _, _, err := runCLI(t, args...); err != nil {
			t.Fatal(err)
		}
		mg.mu.Lock()
		raw := mg.lastCreateBody
		mg.mu.Unlock()
		var req struct {
			Spec map[string]any `json:"spec"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatal(err)
		}
		if flag, ok := req.Spec["recursive"]; ok != enabled || (ok && flag != true) {
			t.Fatalf("unexpected recursive opt-in: %s", raw)
		}
	}
	if _, _, err := runCLI(t, "box", "create", "--recursive", "--network", "none", "--no-wait"); err == nil {
		t.Fatal("expected network error")
	}
}

func TestBoxCreateAllowGPUDynamicAllocation(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	type createReqPayload struct {
		Spec struct {
			AllowGPUDynamicAllocation *bool `json:"allow_gpu_dynamic_allocation"`
			Accelerator               *struct {
				Model string `json:"model"`
				Count int    `json:"count"`
			} `json:"accelerator"`
		} `json:"spec"`
	}

	// 1. --allow-gpu-dynamic-allocation without --gpu sends allow_gpu_dynamic_allocation=true and omits accelerator.
	mg.mu.Lock()
	mg.lastCreateBody = nil
	mg.mu.Unlock()
	if _, _, err := runCLI(t, "box", "create", "--allow-gpu-dynamic-allocation", "--no-wait", "--json"); err != nil {
		t.Fatalf("box create --allow-gpu-dynamic-allocation failed: %v", err)
	}
	mg.mu.Lock()
	raw := mg.lastCreateBody
	mg.mu.Unlock()
	var req createReqPayload
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal create body: %v (raw=%s)", err, raw)
	}
	if req.Spec.AllowGPUDynamicAllocation == nil || !*req.Spec.AllowGPUDynamicAllocation {
		t.Fatalf("expected spec.allow_gpu_dynamic_allocation=true, got %+v (raw=%s)", req.Spec.AllowGPUDynamicAllocation, raw)
	}
	if req.Spec.Accelerator != nil {
		t.Fatalf("expected nil accelerator when --gpu is omitted, got %+v", req.Spec.Accelerator)
	}

	// 2. --allow-gpu-dynamic-allocation with --gpu rtx5080:0 allows count 0.
	mg.mu.Lock()
	mg.lastCreateBody = nil
	mg.mu.Unlock()
	if _, _, err := runCLI(t, "box", "create", "--allow-gpu-dynamic-allocation", "--gpu", "rtx5080:0", "--no-wait", "--json"); err != nil {
		t.Fatalf("box create --allow-gpu-dynamic-allocation --gpu rtx5080:0 failed: %v", err)
	}
	mg.mu.Lock()
	raw = mg.lastCreateBody
	mg.mu.Unlock()
	req = createReqPayload{}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal create body: %v (raw=%s)", err, raw)
	}
	if req.Spec.AllowGPUDynamicAllocation == nil || !*req.Spec.AllowGPUDynamicAllocation {
		t.Fatalf("expected spec.allow_gpu_dynamic_allocation=true, got %+v", req.Spec.AllowGPUDynamicAllocation)
	}
	if req.Spec.Accelerator == nil || req.Spec.Accelerator.Model != "rtx5080" || req.Spec.Accelerator.Count != 0 {
		t.Fatalf("expected accelerator rtx5080:0, got %+v", req.Spec.Accelerator)
	}

	// 3. --gpu rtx5080:0 without --allow-gpu-dynamic-allocation is still rejected.
	if _, _, err := runCLI(t, "box", "create", "--gpu", "rtx5080:0", "--no-wait"); err == nil {
		t.Fatal("expected error for --gpu rtx5080:0 without --allow-gpu-dynamic-allocation")
	}

	// 4. Default create omits allow_gpu_dynamic_allocation.
	mg.mu.Lock()
	mg.lastCreateBody = nil
	mg.mu.Unlock()
	if _, _, err := runCLI(t, "box", "create", "--no-wait", "--json"); err != nil {
		t.Fatalf("default box create failed: %v", err)
	}
	mg.mu.Lock()
	raw = mg.lastCreateBody
	mg.mu.Unlock()
	req = createReqPayload{}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal create body: %v (raw=%s)", err, raw)
	}
	if req.Spec.AllowGPUDynamicAllocation != nil {
		t.Fatalf("expected spec.allow_gpu_dynamic_allocation omitted by default, got %v", *req.Spec.AllowGPUDynamicAllocation)
	}
}

func TestGPUsCommandAndOffersTable(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	// Fallback when gateway does not return gpus.available.
	out, _, err := runCLI(t, "gpus", "--project", "ml-lab")
	if err != nil {
		t.Fatalf("gpus fallback failed: %v", err)
	}
	for _, want := range []string{"MODEL", "LABEL", "FREE / TOTAL", "MAX/NODE", "NODES", "CREDITS/HR", "rtx5080"} {
		if !strings.Contains(out, want) {
			t.Fatalf("gpus fallback output missing %q:\n%s", want, out)
		}
	}

	out, _, err = runCLI(t, "gpus", "--json", "--project", "ml-lab")
	if err != nil {
		t.Fatalf("gpus --json fallback failed: %v", err)
	}
	var fallbackOffers map[string]any
	if err := json.Unmarshal([]byte(out), &fallbackOffers); err != nil {
		t.Fatalf("parse gpus --json fallback: %v", err)
	}
	if fallbackOffers["project"] != "ml-lab" {
		t.Fatalf("fallback offers.project = %v, want ml-lab", fallbackOffers["project"])
	}

	// Enriched gateway with gpus.available.
	mg.mu.Lock()
	mg.availableGPUs = []map[string]any{
		{
			"model":            "rtxpro6000",
			"label":            "Nvidia RTX PRO 6000",
			"class":            "cuda",
			"free_gpus":        14,
			"total_gpus":       32,
			"max_per_node":     8,
			"available_nodes":  3,
			"credits_per_hour": 3.38,
		},
		{
			"model":            "rtx5080",
			"label":            "Nvidia RTX 5080",
			"class":            "cuda",
			"free_gpus":        4,
			"total_gpus":       8,
			"max_per_node":     4,
			"available_nodes":  1,
			"credits_per_hour": 1.20,
		},
	}
	mg.mu.Unlock()

	out, _, err = runCLI(t, "gpus", "--project", "ml-lab")
	if err != nil {
		t.Fatalf("gpus failed: %v", err)
	}
	for _, want := range []string{
		"MODEL", "LABEL", "FREE / TOTAL", "MAX/NODE", "NODES", "CREDITS/HR",
		"rtxpro6000", "Nvidia RTX PRO 6000", "14 / 32", "8", "3", "3.38",
		"rtx5080", "Nvidia RTX 5080", "4 / 8", "1.20",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("gpus table missing %q:\n%s", want, out)
		}
	}

	out, _, err = runCLI(t, "gpus", "--json", "--project", "ml-lab")
	if err != nil {
		t.Fatalf("gpus --json failed: %v", err)
	}
	var enriched struct {
		Project string `json:"project"`
		Gpus    struct {
			Available []struct {
				Model          string  `json:"model"`
				FreeGPUs       int     `json:"free_gpus"`
				MaxPerNode     int     `json:"max_per_node"`
				CreditsPerHour float64 `json:"credits_per_hour"`
			} `json:"available"`
		} `json:"gpus"`
	}
	if err := json.Unmarshal([]byte(out), &enriched); err != nil {
		t.Fatalf("parse gpus --json: %v", err)
	}
	if enriched.Project != "ml-lab" || len(enriched.Gpus.Available) != 2 || enriched.Gpus.Available[0].Model != "rtxpro6000" || enriched.Gpus.Available[0].FreeGPUs != 14 {
		t.Fatalf("unexpected gpus --json payload: %+v", enriched)
	}

	// project offers human output uses the upgraded table when gpus.available is present.
	out, _, err = runCLI(t, "project", "offers", "ml-lab")
	if err != nil {
		t.Fatalf("project offers failed: %v", err)
	}
	for _, want := range []string{"Project: ml-lab", "Available GPUs:", "rtxpro6000", "14 / 32", "3.38", "Limits:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("project offers output missing %q:\n%s", want, out)
		}
	}
}

func TestAcceleratorArchCLI(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	mg.mu.Lock()
	mg.availableGPUs = []map[string]any{
		{
			"model":            "rtxpro6000",
			"label":            "Nvidia RTX PRO 6000",
			"class":            "cuda",
			"arch":             "sm120",
			"free_gpus":        14,
			"total_gpus":       32,
			"max_per_node":     8,
			"available_nodes":  3,
			"credits_per_hour": 3.38,
		},
	}
	mg.acceleratorArches = []map[string]any{
		{
			"class":           "cuda",
			"arch":            "sm120",
			"free_gpus":       14,
			"total_gpus":      32,
			"max_per_node":    8,
			"available_nodes": 3,
			"models":          []string{"rtxpro6000"},
		},
	}
	mg.mu.Unlock()

	out, _, err := runCLI(t, "project", "offers", "ml-lab")
	if err != nil {
		t.Fatalf("project offers with arch failed: %v", err)
	}
	for _, want := range []string{"ARCH", "sm120", "Accelerator architectures:", "CLASS", "MODELS", "cuda", "rtxpro6000"} {
		if !strings.Contains(out, want) {
			t.Fatalf("project offers output missing %q:\n%s", want, out)
		}
	}

	out, _, err = runCLI(t, "project", "offers", "ml-lab", "--json")
	if err != nil {
		t.Fatalf("project offers --json failed: %v", err)
	}
	var offersJSON struct {
		Gpus struct {
			Available []struct {
				Model string  `json:"model"`
				Arch  *string `json:"arch"`
			} `json:"available"`
		} `json:"gpus"`
		AcceleratorArches []struct {
			Class  string   `json:"class"`
			Arch   string   `json:"arch"`
			Models []string `json:"models"`
		} `json:"accelerator_arches"`
	}
	if err := json.Unmarshal([]byte(out), &offersJSON); err != nil {
		t.Fatalf("parse project offers --json: %v", err)
	}
	if len(offersJSON.Gpus.Available) != 1 || offersJSON.Gpus.Available[0].Arch == nil || *offersJSON.Gpus.Available[0].Arch != "sm120" {
		t.Fatalf("unexpected gpus.available: %+v", offersJSON.Gpus.Available)
	}
	if len(offersJSON.AcceleratorArches) != 1 || offersJSON.AcceleratorArches[0].Class != "cuda" || offersJSON.AcceleratorArches[0].Arch != "sm120" {
		t.Fatalf("unexpected accelerator_arches: %+v", offersJSON.AcceleratorArches)
	}

	// box create with class+arch in either key order.
	for _, tc := range []struct {
		spec      string
		wantClass string
		wantArch  string
		wantCount int
	}{
		{"class=cuda,arch=sm120:2", "cuda", "sm120", 2},
		{"arch=sm89,class=cuda", "cuda", "sm89", 1},
		{"class=rocm,arch=gfx1201:1", "rocm", "gfx1201", 1},
	} {
		mg.mu.Lock()
		mg.lastCreateBody = nil
		mg.mu.Unlock()
		if _, _, err := runCLI(t, "box", "create", "--gpu", tc.spec, "--no-wait", "--json"); err != nil {
			t.Fatalf("box create --gpu %s failed: %v", tc.spec, err)
		}
		mg.mu.Lock()
		raw := mg.lastCreateBody
		mg.mu.Unlock()
		var req struct {
			Spec struct {
				Accelerator *struct {
					Class string `json:"class"`
					Arch  string `json:"arch"`
					Model string `json:"model"`
					Count int    `json:"count"`
				} `json:"accelerator"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatalf("unmarshal create body: %v", err)
		}
		if req.Spec.Accelerator == nil || req.Spec.Accelerator.Class != tc.wantClass || req.Spec.Accelerator.Arch != tc.wantArch || req.Spec.Accelerator.Count != tc.wantCount || req.Spec.Accelerator.Model != "" {
			t.Fatalf("box create --gpu %s sent %+v, want class=%q arch=%q count=%d", tc.spec, req.Spec.Accelerator, tc.wantClass, tc.wantArch, tc.wantCount)
		}
	}

	// group create with class+arch.
	mg.mu.Lock()
	mg.lastGroupCreate = nil
	mg.mu.Unlock()
	if _, _, err := runCLI(t, "group", "create", "--nodes", "2", "--gpu", "class=xpu,arch=xe2:1", "--json"); err != nil {
		t.Fatalf("group create --gpu class=xpu,arch=xe2:1 failed: %v", err)
	}
	mg.mu.Lock()
	rawGrp := mg.lastGroupCreate
	mg.mu.Unlock()
	var grpReq struct {
		Roles []struct {
			Spec struct {
				Accelerator *struct {
					Class string `json:"class"`
					Arch  string `json:"arch"`
					Count int    `json:"count"`
				} `json:"accelerator"`
			} `json:"spec"`
		} `json:"roles"`
	}
	if err := json.Unmarshal(rawGrp, &grpReq); err != nil {
		t.Fatalf("unmarshal group create body: %v", err)
	}
	if len(grpReq.Roles) != 1 || grpReq.Roles[0].Spec.Accelerator == nil || grpReq.Roles[0].Spec.Accelerator.Class != "xpu" || grpReq.Roles[0].Spec.Accelerator.Arch != "xe2" || grpReq.Roles[0].Spec.Accelerator.Count != 1 {
		t.Fatalf("unexpected group accelerator: %+v", grpReq.Roles)
	}

	// Invalid arch specs are rejected locally.
	for _, bad := range []string{
		"arch=sm120:1",
		"model=rtx5080,arch=sm120:1",
		"class=cuda,arch=bad!arch:1",
		"class=cuda,arch=sm120,arch=sm89:1",
	} {
		if _, _, err := runCLI(t, "box", "create", "--gpu", bad, "--no-wait"); err == nil {
			t.Fatalf("expected error for invalid --gpu %q", bad)
		}
	}

	// formatAccelerator round-trips class+arch.
	acc, err := parseAcceleratorSpec("class=cuda,arch=sm120:2")
	if err != nil {
		t.Fatalf("parseAcceleratorSpec: %v", err)
	}
	if got := formatAccelerator(acc); got != "class=cuda,arch=sm120:2" {
		t.Fatalf("formatAccelerator = %q, want class=cuda,arch=sm120:2", got)
	}
}

func TestBoxCreateInteractiveGPUSelect(t *testing.T) {
	mg := newMockGateway(t)
	mg.mu.Lock()
	mg.availableGPUs = []map[string]any{
		{
			"model":            "rtxpro6000",
			"label":            "Nvidia RTX PRO 6000",
			"class":            "cuda",
			"free_gpus":        14,
			"total_gpus":       32,
			"max_per_node":     8,
			"available_nodes":  3,
			"credits_per_hour": 3.38,
		},
		{
			"model":            "rtx5080",
			"label":            "Nvidia RTX 5080",
			"class":            "cuda",
			"free_gpus":        4,
			"total_gpus":       8,
			"max_per_node":     4,
			"available_nodes":  1,
			"credits_per_hour": 1.20,
		},
	}
	mg.mu.Unlock()
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	// Interactive --gpu select picks model 1 with count 2.
	out, errOut, err := runCLIWithInput(t, "1\n2\n", "box", "create", "--gpu", "select", "--no-wait", "--json")
	if err != nil {
		t.Fatalf("box create --gpu select failed: %v (stderr=%s)", err, errOut)
	}
	for _, want := range []string{"1)", "rtxpro6000", "14/32 free", "max 8/node", "3.38 credits/hr", "Selected GPU: rtxpro6000:2"} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("interactive stderr missing %q:\n%s", want, errOut)
		}
	}
	if !strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, `"sb_new_1"`) {
		t.Fatalf("expected clean JSON on stdout, got:\n%s", out)
	}
	mg.mu.Lock()
	raw := mg.lastCreateBody
	mg.mu.Unlock()
	var req struct {
		Spec struct {
			Accelerator *struct {
				Model string `json:"model"`
				Count int    `json:"count"`
			} `json:"accelerator"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal create body: %v (raw=%s)", err, raw)
	}
	if req.Spec.Accelerator == nil || req.Spec.Accelerator.Model != "rtxpro6000" || req.Spec.Accelerator.Count != 2 {
		t.Fatalf("sent accelerator=%+v, want model=rtxpro6000 count=2", req.Spec.Accelerator)
	}

	// Interactive --gpu ? picks model 2 with default count 1.
	mg.mu.Lock()
	mg.lastCreateBody = nil
	mg.mu.Unlock()
	_, _, err = runCLIWithInput(t, "2\n", "box", "create", "--gpu", "?", "--no-wait", "--json")
	if err != nil {
		t.Fatalf("box create --gpu ? failed: %v", err)
	}
	mg.mu.Lock()
	raw = mg.lastCreateBody
	mg.mu.Unlock()
	req.Spec.Accelerator = nil
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal create body: %v (raw=%s)", err, raw)
	}
	if req.Spec.Accelerator == nil || req.Spec.Accelerator.Model != "rtx5080" || req.Spec.Accelerator.Count != 1 {
		t.Fatalf("sent accelerator=%+v, want model=rtx5080 count=1", req.Spec.Accelerator)
	}

	// Invalid / empty inputs fail cleanly.
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"out-of-range-model", "9\n"},
		{"non-numeric-model", "abc\n"},
		{"excessive-count", "1\n99\n"},
		{"invalid-count", "1\n0\n"},
	} {
		if _, _, err := runCLIWithInput(t, tc.input, "box", "create", "--gpu", "select", "--no-wait"); err == nil {
			t.Fatalf("case %s: expected error for input %q", tc.name, tc.input)
		}
	}

	// No free GPUs fails cleanly.
	mg.mu.Lock()
	mg.availableGPUs = []map[string]any{
		{
			"model":            "rtxpro6000",
			"label":            "Nvidia RTX PRO 6000",
			"class":            "cuda",
			"free_gpus":        0,
			"total_gpus":       32,
			"max_per_node":     8,
			"available_nodes":  0,
			"credits_per_hour": 3.38,
		},
	}
	mg.mu.Unlock()
	if _, _, err := runCLIWithInput(t, "1\n1\n", "box", "create", "--gpu", "select", "--no-wait"); err == nil || !strings.Contains(err.Error(), "no GPUs currently available") {
		t.Fatalf("expected no GPUs currently available error, got: %v", err)
	}
}

func TestGroupCommands(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	// 1. Homogeneous group create (human table output + request body verification).
	out, _, err := runCLI(t, "group", "create",
		"--name", "train-2n",
		"--nodes", "2",
		"--gpu", "rtx5080:2",
		"--cores", "8",
		"--memory", "32GiB",
		"--disk", "100GiB",
		"--life", "4h",
		"--fail-fast",
	)
	if err != nil {
		t.Fatalf("group create failed: %v", err)
	}
	for _, want := range []string{
		"Group ID:", "grp_123",
		"World Size:", "2",
		"Master:", "198.51.100.10:29500",
		"RANK", "ROLE", "BOX ID", "STATE",
		"sb_grp_0", "sb_grp_1", "running",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("group create output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FABRIC IP") || strings.Contains(out, "Fabric Group") {
		t.Fatalf("group create output should not expose internal fabric fields:\n%s", out)
	}
	var createPayload struct {
		Name     string `json:"name"`
		FailFast *bool  `json:"fail_fast"`
		Roles    []struct {
			Role  string `json:"role"`
			Count int    `json:"count"`
			Spec  struct {
				Accelerator *struct {
					Model string `json:"model"`
					Count int    `json:"count"`
				} `json:"accelerator"`
				Cpu *struct {
					Vcpus    int   `json:"vcpus"`
					MemoryMb int64 `json:"memory_mb"`
				} `json:"cpu"`
				DiskMb int64  `json:"disk_mb"`
				Life   string `json:"life"`
			} `json:"spec"`
		} `json:"roles"`
	}
	mg.mu.Lock()
	rawCreate := mg.lastGroupCreate
	mg.mu.Unlock()
	if err := json.Unmarshal(rawCreate, &createPayload); err != nil {
		t.Fatalf("unmarshal group create body: %v (raw=%s)", err, rawCreate)
	}
	if createPayload.Name != "train-2n" || createPayload.FailFast == nil || !*createPayload.FailFast || len(createPayload.Roles) != 1 {
		t.Fatalf("unexpected homogeneous create payload: %+v", createPayload)
	}
	r0 := createPayload.Roles[0]
	if r0.Role != "worker" || r0.Count != 2 || r0.Spec.Accelerator == nil || r0.Spec.Accelerator.Model != "rtx5080" || r0.Spec.Accelerator.Count != 2 || r0.Spec.Cpu == nil || r0.Spec.Cpu.Vcpus != 8 || r0.Spec.Cpu.MemoryMb != 32768 || r0.Spec.DiskMb != 102400 || r0.Spec.Life != "4h" {
		t.Fatalf("unexpected homogeneous role spec: %+v", r0)
	}

	// 2. Heterogeneous group create via --spec-file.
	specPath := filepath.Join(t.TempDir(), "hetero.json")
	specJSON := `{
		"name": "rl-hetero",
		"fail_fast": true,
		"roles": [
			{"role": "head", "count": 1, "spec": {"cpu": {"vcpus": 4, "memory_mb": 8192}}},
			{"role": "worker", "count": 2, "spec": {"accelerator": {"model": "rtx5080", "count": 1}}}
		]
	}`
	if err := os.WriteFile(specPath, []byte(specJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = runCLI(t, "groups", "create", "--spec-file", specPath, "--json")
	if err != nil {
		t.Fatalf("group create --spec-file failed: %v", err)
	}
	if !strings.Contains(out, `"world_size": 3`) || !strings.Contains(out, `"head"`) || !strings.Contains(out, `"worker"`) {
		t.Fatalf("unexpected heterogeneous group create JSON:\n%s", out)
	}
	mg.mu.Lock()
	rawCreate = mg.lastGroupCreate
	mg.mu.Unlock()
	createPayload.Roles = nil
	if err := json.Unmarshal(rawCreate, &createPayload); err != nil {
		t.Fatalf("unmarshal heterogeneous create body: %v", err)
	}
	if len(createPayload.Roles) != 2 || createPayload.Roles[0].Role != "head" || createPayload.Roles[0].Count != 1 || createPayload.Roles[1].Role != "worker" || createPayload.Roles[1].Count != 2 {
		t.Fatalf("unexpected heterogeneous roles payload: %+v", createPayload.Roles)
	}

	// Reject combining --spec-file with --nodes.
	if _, _, err := runCLI(t, "group", "create", "--spec-file", specPath, "--nodes", "2"); err == nil {
		t.Fatal("expected error when combining --spec-file and --nodes")
	}

	// 3. group ls (with --project and --json).
	out, _, err = runCLI(t, "group", "ls", "--project", "ml-lab")
	if err != nil {
		t.Fatalf("group ls failed: %v", err)
	}
	for _, want := range []string{"GROUP ID", "grp_123", "train-2n", "198.51.100.10:29500"} {
		if !strings.Contains(out, want) {
			t.Fatalf("group ls output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FABRIC GROUP") {
		t.Fatalf("group ls output should not expose FABRIC GROUP column:\n%s", out)
	}
	mg.mu.Lock()
	gotProj := mg.lastGroupsProject
	mg.mu.Unlock()
	if gotProj != "ml-lab" {
		t.Fatalf("group ls sent project=%q, want ml-lab", gotProj)
	}
	out, _, err = runCLI(t, "group", "ls", "--json")
	if err != nil || !strings.Contains(out, `"grp_123"`) {
		t.Fatalf("group ls --json failed: err=%v out=%s", err, out)
	}

	// 4. group get (human summary + --json).
	out, _, err = runCLI(t, "group", "get", "grp_123")
	if err != nil {
		t.Fatalf("group get failed: %v", err)
	}
	for _, want := range []string{"Group ID:", "grp_123", "198.51.100.10:29500", "RANK", "ROLE", "BOX ID", "STATE", "head", "worker", "sb_grp_0", "sb_grp_1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("group get output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "FABRIC IP") || strings.Contains(out, "Fabric Group") {
		t.Fatalf("group get output should not expose internal fabric fields:\n%s", out)
	}
	out, _, err = runCLI(t, "group", "get", "grp_123", "--json")
	if err != nil || !strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, `"grp_123"`) || strings.Contains(out, `"fabric_ip"`) || strings.Contains(out, `"fabric_group"`) {
		t.Fatalf("group get --json failed: err=%v out=%s", err, out)
	}

	// 5. group exec --all (parallel execution + distributed env injection + [rank-N] prefixes).
	out, _, err = runCLI(t, "group", "exec", "grp_123", "--all", "--", "python", "train.py")
	if err != nil {
		t.Fatalf("group exec --all failed: %v", err)
	}
	if !strings.Contains(out, "[rank-0] hello from sb_grp_0") || !strings.Contains(out, "[rank-1] hello from sb_grp_1") {
		t.Fatalf("expected rank-prefixed output for both members, got:\n%s", out)
	}
	mg.mu.Lock()
	env0 := mg.execEnvsBySandbox["sb_grp_0"]
	env1 := mg.execEnvsBySandbox["sb_grp_1"]
	mg.mu.Unlock()
	for idx, tc := range []struct {
		env  map[string]string
		rank string
		role string
	}{
		{env0, "0", "head"},
		{env1, "1", "worker"},
	} {
		wantVars := map[string]string{
			"RSIBOX_GROUP_ID":   "grp_123",
			"RSIBOX_ROLE":       tc.role,
			"RSIBOX_RANK":       tc.rank,
			"RSIBOX_WORLD_SIZE": "2",
			"MASTER_ADDR":       "198.51.100.10",
			"MASTER_PORT":       "29500",
		}
		for k, want := range wantVars {
			if tc.env[k] != want {
				t.Fatalf("member %d env[%q] = %q, want %q (all=%+v)", idx, k, tc.env[k], want, tc.env)
			}
		}
	}

	// group exec --role filters to matching role only.
	out, _, err = runCLI(t, "group", "exec", "grp_123", "--role", "worker", "--", "hostname")
	if err != nil {
		t.Fatalf("group exec --role failed: %v", err)
	}
	if strings.Contains(out, "[rank-0]") || !strings.Contains(out, "[rank-1] hello from sb_grp_1") {
		t.Fatalf("group exec --role worker unexpected output:\n%s", out)
	}

	// group exec returns non-zero when any member fails.
	mg.mu.Lock()
	mg.execExitBySandbox["sb_grp_1"] = 42
	mg.mu.Unlock()
	_, _, err = runCLI(t, "group", "exec", "grp_123", "--all", "--", "false")
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 42 {
		t.Fatalf("expected exitError code 42 when rank-1 fails, got: %v", err)
	}

	// 6. group stop calls DELETE /v1/groups/{id}.
	out, _, err = runCLI(t, "group", "stop", "grp_123")
	if err != nil {
		t.Fatalf("group stop failed: %v", err)
	}
	for _, want := range []string{"BOX ID", "STATE", "sb_grp_0", "sb_grp_1", "terminating"} {
		if !strings.Contains(out, want) {
			t.Fatalf("group stop output missing %q:\n%s", want, out)
		}
	}
	mg.mu.Lock()
	deletedID := mg.lastGroupDeleted
	mg.mu.Unlock()
	if deletedID != "grp_123" {
		t.Fatalf("deleted group ID = %q, want grp_123", deletedID)
	}
	out, _, err = runCLI(t, "group", "stop", "grp_123", "--json")
	if err != nil || !strings.Contains(out, `"grp_123"`) || !strings.Contains(out, `"terminating"`) {
		t.Fatalf("group stop --json failed: err=%v out=%s", err, out)
	}
}

func TestParseS3MountSpecAndValidation(t *testing.T) {
	validCases := []struct {
		raw  string
		want s3MountSpec
	}{
		{
			raw: "s3://my-bucket:/mnt/data",
			want: s3MountSpec{
				Bucket:    "my-bucket",
				Prefix:    "",
				MountPath: "/mnt/data",
				ReadOnly:  true,
			},
		},
		{
			raw: "s3://my-bucket/sub/prefix:/mnt/data:ro",
			want: s3MountSpec{
				Bucket:    "my-bucket",
				Prefix:    "sub/prefix",
				MountPath: "/mnt/data",
				ReadOnly:  true,
			},
		},
		{
			raw: "s3://my-bucket.123/datasets/train:/mnt/train:rw",
			want: s3MountSpec{
				Bucket:    "my-bucket.123",
				Prefix:    "datasets/train",
				MountPath: "/mnt/train",
				ReadOnly:  false,
			},
		},
	}
	for _, tc := range validCases {
		got, err := parseS3MountSpec(tc.raw)
		if err != nil {
			t.Fatalf("parseS3MountSpec(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("parseS3MountSpec(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}

	invalidSpecs := []string{
		"",
		"bucket:/mnt/data",
		"s3://bucket",
		"s3://bucket:/mnt/data:ro:extra",
		"s3://UPPER-BUCKET:/mnt/data",
		"s3://ab:/mnt/data",
		"s3://-badbucket:/mnt/data",
		"s3://bad..bucket:/mnt/data",
		"s3://bad_bucket:/mnt/data",
		"s3://my-bucket:relative/path",
		"s3://my-bucket:/",
		"s3://my-bucket:/mnt/../etc",
		"s3://my-bucket:/mnt/data;id",
		"s3://my-bucket:/mnt/$(whoami)",
		"s3://my-bucket/sub;id:/mnt/data",
		"s3://my-bucket/sub/../secret:/mnt/data",
		"s3://my-bucket:/mnt/data:readwrite",
		"s3://my-bucket:/mnt/data:",
	}
	for _, raw := range invalidSpecs {
		if got, err := parseS3MountSpec(raw); err == nil {
			t.Fatalf("parseS3MountSpec(%q) succeeded with %+v, want error", raw, got)
		}
	}

	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")

	// --network none conflicts with --s3-mount and must fail fast before any API call.
	_, _, err := runCLI(t, "box", "create", "--s3-mount", "s3://my-bucket:/mnt/data", "--network", "none")
	if err == nil || !strings.Contains(err.Error(), "--network none") {
		t.Fatalf("expected --network none conflict error, got: %v", err)
	}

	// --no-wait conflicts with --s3-mount.
	_, _, err = runCLI(t, "box", "create", "--s3-mount", "s3://my-bucket:/mnt/data", "--no-wait")
	if err == nil || !strings.Contains(err.Error(), "--no-wait") {
		t.Fatalf("expected --no-wait conflict error, got: %v", err)
	}

	// Duplicate mount paths are rejected.
	_, _, err = runCLI(t, "box", "create",
		"--s3-mount", "s3://bucket-a:/mnt/data",
		"--s3-mount", "s3://bucket-b:/mnt/data",
	)
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate mount path error, got: %v", err)
	}

	// Invalid --s3-endpoint (non-HTTP or embedded credentials) and invalid --s3-cache are rejected.
	for _, args := range [][]string{
		{"box", "create", "--s3-mount", "s3://my-bucket:/mnt/data", "--s3-endpoint", "ftp://s3.example.com"},
		{"box", "create", "--s3-mount", "s3://my-bucket:/mnt/data", "--s3-endpoint", "https://user:pass@s3.example.com"},
		{"box", "create", "--s3-mount", "s3://my-bucket:/mnt/data", "--s3-cache", "relative/cache"},
		{"box", "create", "--s3-mount", "s3://my-bucket:/mnt/data", "--s3-region", "us-east-1;id"},
	} {
		if _, _, err := runCLI(t, args...); err == nil {
			t.Fatalf("runCLI(%v) succeeded, want validation error", args)
		}
	}

	// Incomplete AWS credentials fail fast.
	t.Setenv("AWS_ACCESS_KEY_ID", "test-only-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	_, _, err = runCLI(t, "box", "create", "--s3-mount", "s3://my-bucket:/mnt/data")
	if err == nil || !strings.Contains(err.Error(), "incomplete AWS credentials") {
		t.Fatalf("expected incomplete AWS credentials error, got: %v", err)
	}

	mg.mu.Lock()
	createCalled := len(mg.lastCreateBody) > 0
	execCalls := mg.execCalls
	mg.mu.Unlock()
	if createCalled || execCalls != 0 {
		t.Fatalf("validation failures should not call API: createCalled=%v execCalls=%d", createCalled, execCalls)
	}
}

func TestBoxCreateS3MountAuthenticatedAndPublic(t *testing.T) {
	const (
		fakeAccessKey = "test-access-key-id-98765"
		fakeSecretKey = "test-secret-access-key-abcdef0123456789"
		fakeSessToken = "test-session-token-xyz"
	)

	// 1. Authenticated mount with custom endpoint, region from AWS_REGION, cache dir, and both :ro and :rw mounts.
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)
	t.Setenv("AWS_ACCESS_KEY_ID", fakeAccessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", fakeSecretKey)
	t.Setenv("AWS_SESSION_TOKEN", fakeSessToken)
	t.Setenv("AWS_REGION", "ap-southeast-1")
	t.Setenv("AWS_DEFAULT_REGION", "")

	out, _, err := runCLI(t, "box", "create",
		"--name", "s3-box",
		"--s3-mount", "s3://ml-datasets/imagenet/v1:/mnt/data:ro",
		"--s3-mount", "s3://ml-checkpoints:/mnt/out:rw",
		"--s3-endpoint", "https://r2.example.com",
		"--s3-cache", "/tmp/s3-cache",
		"--json",
	)
	if err != nil {
		t.Fatalf("box create --s3-mount failed: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, `"sb_new_1"`) {
		t.Fatalf("unexpected box create JSON output:\n%s", out)
	}

	mg.mu.Lock()
	createRaw := string(mg.lastCreateBody)
	execCmds := slices.Clone(mg.execCmds)
	execEnvs := slices.Clone(mg.execEnvs)
	mg.mu.Unlock()

	// Verify network defaulted to gateway and zero credentials leaked into create spec.
	var createReq struct {
		Spec struct {
			Network string `json:"network"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(createRaw), &createReq); err != nil {
		t.Fatalf("unmarshal create body: %v (raw=%s)", err, createRaw)
	}
	if createReq.Spec.Network != "gateway" {
		t.Fatalf("spec.network = %q, want gateway", createReq.Spec.Network)
	}
	for _, secret := range []string{fakeAccessKey, fakeSecretKey, fakeSessToken} {
		if strings.Contains(createRaw, secret) {
			t.Fatalf("AWS secret %q leaked into create sandbox spec!", secret)
		}
	}

	if len(execCmds) != 2 || len(execEnvs) != 2 {
		t.Fatalf("expected 2 exec calls for 2 --s3-mount flags, got cmds=%d envs=%d", len(execCmds), len(execEnvs))
	}

	// Verify neither exec command interpolates AWS credentials.
	for i, cmd := range execCmds {
		joined := strings.Join(cmd, " ")
		for _, secret := range []string{fakeAccessKey, fakeSecretKey, fakeSessToken} {
			if strings.Contains(joined, secret) {
				t.Fatalf("exec[%d] cmd leaked AWS secret %q: %v", i, secret, cmd)
			}
		}
		if execEnvs[i]["AWS_ACCESS_KEY_ID"] != fakeAccessKey ||
			execEnvs[i]["AWS_SECRET_ACCESS_KEY"] != fakeSecretKey ||
			execEnvs[i]["AWS_SESSION_TOKEN"] != fakeSessToken {
			t.Fatalf("exec[%d] env = %+v, want AWS credentials in env map", i, execEnvs[i])
		}
	}

	// Mount 1 (:ro with prefix, endpoint, region, cache).
	cmd0 := execCmds[0]
	for _, want := range []string{
		"mount-s3", "--read-only", "--prefix", "imagenet/v1",
		"--endpoint-url", "https://r2.example.com",
		"--region", "ap-southeast-1",
		"--cache", "/tmp/s3-cache",
		"ml-datasets", "/mnt/data",
	} {
		if !slices.Contains(cmd0, want) {
			t.Fatalf("mount 1 cmd missing %q: %v", want, cmd0)
		}
	}
	for _, forbidden := range []string{"--allow-delete", "--allow-overwrite", "--no-sign-request"} {
		if slices.Contains(cmd0, forbidden) {
			t.Fatalf("mount 1 (:ro authenticated) should not include %q: %v", forbidden, cmd0)
		}
	}

	// Mount 2 (:rw without prefix).
	cmd1 := execCmds[1]
	for _, want := range []string{
		"mount-s3", "--allow-delete", "--allow-overwrite",
		"--endpoint-url", "https://r2.example.com",
		"--region", "ap-southeast-1",
		"--cache", "/tmp/s3-cache",
		"ml-checkpoints", "/mnt/out",
	} {
		if !slices.Contains(cmd1, want) {
			t.Fatalf("mount 2 cmd missing %q: %v", want, cmd1)
		}
	}
	for _, forbidden := range []string{"--read-only", "--prefix", "--no-sign-request"} {
		if slices.Contains(cmd1, forbidden) {
			t.Fatalf("mount 2 (:rw authenticated) should not include %q: %v", forbidden, cmd1)
		}
	}

	// 2. Public bucket mount when AWS credentials are unset -> --no-sign-request and nil env.
	mgPub := newMockGateway(t)
	setupCLIEnv(t, mgPub.server.URL, testAPIKey)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "us-west-2")

	_, _, err = runCLI(t, "box", "create", "--s3-mount", "s3://public-bucket:/mnt/public")
	if err != nil {
		t.Fatalf("box create public --s3-mount failed: %v", err)
	}
	mgPub.mu.Lock()
	pubCmds := slices.Clone(mgPub.execCmds)
	pubEnvs := slices.Clone(mgPub.execEnvs)
	mgPub.mu.Unlock()
	if len(pubCmds) != 1 || len(pubEnvs) != 1 {
		t.Fatalf("expected 1 exec call for public mount, got %d", len(pubCmds))
	}
	if len(pubEnvs[0]) != 0 {
		t.Fatalf("expected empty env for public mount, got %+v", pubEnvs[0])
	}
	for _, want := range []string{"mount-s3", "--read-only", "--region", "us-west-2", "--no-sign-request", "public-bucket", "/mnt/public"} {
		if !slices.Contains(pubCmds[0], want) {
			t.Fatalf("public mount cmd missing %q: %v", want, pubCmds[0])
		}
	}

	// 3. Missing mount-s3 binary fails cleanly with a helpful error message.
	mgFail := newMockGateway(t)
	mgFail.mu.Lock()
	mgFail.execExitBySandbox["sb_new_1"] = 127
	mgFail.execStderrBySandbox["sb_new_1"] = "sh: 1: mount-s3: not found\n"
	mgFail.mu.Unlock()
	setupCLIEnv(t, mgFail.server.URL, testAPIKey)

	_, _, err = runCLI(t, "box", "create", "--s3-mount", "s3://public-bucket:/mnt/public")
	if err == nil || !strings.Contains(err.Error(), "mount-s3 is not installed") || !strings.Contains(err.Error(), "sb_new_1") {
		t.Fatalf("expected helpful missing mount-s3 error mentioning sb_new_1, got: %v", err)
	}
}

func TestParseSizeMiBOverflowAndAuthRedirectGuards(t *testing.T) {
	for _, raw := range []string{"1e30GiB", "9223372036854775808MiB", "100000000000000TiB"} {
		if got, err := parseSizeMiB(raw); err == nil {
			t.Fatalf("parseSizeMiB(%q) = %d, want overflow error", raw, got)
		}
	}

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cross-origin redirect target unexpectedly received request with auth=%q", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	orig := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer orig.Close()

	hc := newAuthHTTPClient(5 * time.Second)
	err := authPostJSON(t.Context(), hc, orig.URL, "/api/auth/sign-out", "sess_secret_token", struct{}{}, nil)
	if err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("expected cross-origin redirect error, got %v", err)
	}
}

func TestBoxExtendCommand(t *testing.T) {
	const expectedExp int64 = 1770000000000
	const newExp int64 = 1770007200000

	type extendCall struct {
		path string
		key  string
		body map[string]any
	}
	var (
		mu    sync.Mutex
		calls []extendCall
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/compute/v1/sandboxes/sb_123/extend" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls = append(calls, extendCall{
			path: r.URL.Path,
			key:  r.Header.Get("Idempotency-Key"),
			body: body,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"sb_123","name":"my-box","state":"running","spec":{"life":"4h","expires_ms":%d}}`, newExp)
	}))
	t.Cleanup(server.Close)
	setupCLIEnv(t, server.URL, testAPIKey)

	// 1. Positional duration with human-readable output.
	out, _, err := runCLI(t, "box", "extend", "sb_123", "2h")
	if err != nil {
		t.Fatalf("box extend positional failed: %v", err)
	}
	wantExpires := time.UnixMilli(newExp).UTC().Format(time.RFC3339)
	for _, want := range []string{"sb_123", "my-box", "running", "4h", wantExpires} {
		if !strings.Contains(out, want) {
			t.Fatalf("box extend output missing %q:\n%s", want, out)
		}
	}

	// 2. --duration flag + --expected-expires-ms + --idempotency-key + --json.
	out, _, err = runCLI(t, "box", "extend", "sb_123",
		"--duration", "30m",
		"--expected-expires-ms", fmt.Sprintf("%d", expectedExp),
		"--idempotency-key", "ext-key-1",
		"--json",
	)
	if err != nil {
		t.Fatalf("box extend --duration --json failed: %v", err)
	}
	var got struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		State string `json:"state"`
		Spec  struct {
			Life      string `json:"life"`
			ExpiresMs int64  `json:"expires_ms"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, out)
	}
	if got.ID != "sb_123" || got.Name != "my-box" || got.State != "running" || got.Spec.Life != "4h" || got.Spec.ExpiresMs != newExp {
		t.Fatalf("unexpected JSON response: %+v", got)
	}

	mu.Lock()
	if len(calls) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 extend requests, got %d", len(calls))
	}
	c0, c1 := calls[0], calls[1]
	mu.Unlock()

	if c0.body["duration"] != "2h" {
		t.Fatalf("call 0 duration = %v, want 2h", c0.body["duration"])
	}
	if _, ok := c0.body["expected_expires_ms"]; ok {
		t.Fatalf("call 0 unexpectedly sent expected_expires_ms: %v", c0.body)
	}
	if c0.key == "" {
		t.Fatal("call 0 missing auto-generated Idempotency-Key")
	}

	if c1.body["duration"] != "30m" {
		t.Fatalf("call 1 duration = %v, want 30m", c1.body["duration"])
	}
	if gotExp, ok := c1.body["expected_expires_ms"].(float64); !ok || int64(gotExp) != expectedExp {
		t.Fatalf("call 1 expected_expires_ms = %v, want %d", c1.body["expected_expires_ms"], expectedExp)
	}
	if c1.key != "ext-key-1" {
		t.Fatalf("call 1 Idempotency-Key = %q, want ext-key-1", c1.key)
	}

	// 3. Validation error cases.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "missing duration",
			args: []string{"box", "extend", "sb_123"},
			want: "duration is required",
		},
		{
			name: "both positional and flag",
			args: []string{"box", "extend", "sb_123", "2h", "--duration", "30m"},
			want: "cannot specify duration both",
		},
		{
			name: "non-positive expected-expires-ms",
			args: []string{"box", "extend", "sb_123", "2h", "--expected-expires-ms", "0"},
			want: "positive Unix timestamp",
		},
		{
			name: "explicit empty idempotency key",
			args: []string{"box", "extend", "sb_123", "2h", "--idempotency-key", ""},
			want: "Idempotency-Key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := runCLI(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runCLI(%v) err = %v, want substring %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestDoctorSucceedsWithUnsetHome(t *testing.T) {
	mg := newMockGateway(t)
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("RSIBOX_API_URL", mg.server.URL)
	t.Setenv("RSIBOX_API_KEY", testAPIKey)
	t.Setenv("RSIBOX_PROJECT", "")

	docOut, _, err := runCLI(t, "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor --json with unset HOME failed: %v (out=%s)", err, docOut)
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(docOut), &report); err != nil {
		t.Fatalf("parse doctor JSON: %v", err)
	}
	if !report.OK {
		t.Fatalf("expected doctor OK=true with unset HOME, got %+v", report)
	}
}
