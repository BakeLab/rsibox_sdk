package rsibox_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/BakeLab/rsibox_sdk/go/gen"
)

func sampleSandbox(id, state string, netMode gen.SandboxNetworkMode, hosts []string) gen.SandboxResponse {
	region := "us-west-1"
	profile := "hw_01234567"
	cpuModel := "epyc-9555"
	sockets := 1
	gpuModel := "rtx5080"
	memCh := 12
	memSpd := 6400
	vcpus := 4
	memMB := int64(8192)
	excl := true
	tunnels := []gen.SandboxTunnel{{Port: 8080, Host: "demo.example.net", TlsPort: 443}}
	if hosts == nil {
		hosts = []string{}
	}
	return gen.SandboxResponse{
		Id:             id,
		Name:           "demo",
		ProjectId:      "default",
		State:          state,
		LifecycleSeq:   2,
		StateChangedMs: 1700000001000,
		CreatedMs:      1700000000000,
		Network:        netMode,
		AllowedHosts:   hosts,
		Region:         &region,
		Hardware: &gen.Hardware{
			Profile:        &profile,
			Cpu:            &gen.HardwareCPU{Arch: "x86_64"},
			CpuModel:       &cpuModel,
			CpuSockets:     &sockets,
			GpuModel:       &gpuModel,
			MemoryChannels: &memCh,
			MemorySpeedMhz: &memSpd,
		},
		Tunnels: &tunnels,
		Spec: gen.SandboxSpec{
			Runtime: gen.SandboxVm,
			Cpu:     gen.SandboxCpuSpec{Vcpus: &vcpus, MemoryMb: &memMB, Exclusive: &excl},
			DiskMb:  20480,
			Network: netMode,
		},
	}
}

type mockGateway struct {
	mu               sync.Mutex
	requests         []recordedReq
	retryOnce        int
	execPolls        int
	waitPolls        int
	sandboxNetwork   gen.SandboxNetworkMode
	sandboxHosts     []string
	downloadPayload  []byte
	corruptDownload  bool
	truncateDownload bool
	badUploadReceipt bool
}

type recordedReq struct {
	method  string
	path    string
	headers http.Header
	body    []byte
}

func newMockGateway(t *testing.T) (*httptest.Server, *mockGateway) {
	t.Helper()
	gw := &mockGateway{
		sandboxNetwork:  gen.None,
		downloadPayload: bytes.Repeat([]byte("hello rsibox go stream!\n"), 64),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gw.mu.Lock()
		gw.requests = append(gw.requests, recordedReq{
			method:  r.Method,
			path:    r.URL.Path,
			headers: r.Header.Clone(),
			body:    body,
		})
		if gw.retryOnce > 0 {
			gw.retryOnce--
			gw.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req_go_retry")
			w.Header().Set("X-BB-Error-Code", "service_busy")
			w.Header().Set("Retry-After", "0.01")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "service_busy", "detail": "Busy"},
			})
			return
		}
		gw.mu.Unlock()

		writeJSON := func(status int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Request-Id", "req_go_01")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(v)
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/compute/healthz":
			writeJSON(200, map[string]any{"ok": true, "sandbox_features": []string{"ingress"}})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes":
			writeJSON(200, sampleSandbox("sb_created", "queued", gen.None, nil))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/by-create-key":
			writeJSON(200, sampleSandbox("sb_recovered", "running", gen.Gateway, nil))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes":
			writeJSON(200, map[string]any{"items": []any{sampleSandbox("sb_1", "running", gen.Gateway, nil)}, "next_cursor": nil})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_1":
			gw.mu.Lock()
			netMode, hosts := gw.sandboxNetwork, append([]string(nil), gw.sandboxHosts...)
			gw.mu.Unlock()
			writeJSON(200, sampleSandbox("sb_1", "running", netMode, hosts))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_boot":
			writeJSON(200, sampleSandbox("sb_boot", "queued", gen.None, nil))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_boot/wait":
			gw.mu.Lock()
			gw.waitPolls++
			polls := gw.waitPolls
			gw.mu.Unlock()
			state := "starting"
			if polls >= 2 {
				state = "running"
			}
			writeJSON(200, sampleSandbox("sb_boot", state, gen.None, nil))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_1/gpu":
			writeJSON(200, map[string]any{"observed_ms": 1700000005000, "devices": []any{map[string]any{"model": "rtx5080", "utilization_ratio": 0.5}}})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_1/events":
			writeJSON(200, map[string]any{"items": []any{map[string]any{"seq": 1, "ts_ms": 1, "state": "running", "reason_code": nil, "reason": nil}}, "truncated": false})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_1/network":
			var req gen.SandboxNetworkRequest
			_ = json.Unmarshal(body, &req)
			var hosts []string
			if req.AllowedHosts != nil {
				hosts = *req.AllowedHosts
			}
			gw.mu.Lock()
			gw.sandboxNetwork = req.Network
			gw.sandboxHosts = append([]string(nil), hosts...)
			gw.mu.Unlock()
			writeJSON(200, map[string]any{"sandbox_id": "sb_1", "network": req.Network, "allowed_hosts": hosts})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_1/stop":
			writeJSON(200, map[string]any{"sandbox_id": "sb_1", "state": "terminating"})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_1/exec":
			writeJSON(200, map[string]any{"exec_id": "exec_1", "run_id": "run_1"})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/execs/exec_1":
			writeJSON(200, map[string]any{"exec_id": "exec_1", "run_id": "run_1", "sandbox_id": "sb_1", "state": "done", "exit_code": 0, "oom_killed": false})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/execs/exec_1/output":
			gw.mu.Lock()
			gw.execPolls++
			polls := gw.execPolls
			gw.mu.Unlock()
			if polls == 1 {
				writeJSON(200, map[string]any{
					"exec":            map[string]any{"exec_id": "exec_1", "run_id": "run_1", "sandbox_id": "sb_1", "state": "pending", "exit_code": nil, "oom_killed": nil},
					"stdout":          map[string]any{"segments": []any{map[string]any{"id": 1, "ts_ms": 1, "timestamp": "2026-01-01T00:00:00Z", "data": "hello "}}, "next_since": 1},
					"stderr":          map[string]any{"segments": []any{}, "next_since": 0},
					"output_complete": false,
				})
			} else {
				writeJSON(200, map[string]any{
					"exec":            map[string]any{"exec_id": "exec_1", "run_id": "run_1", "sandbox_id": "sb_1", "state": "done", "exit_code": 0, "oom_killed": false},
					"stdout":          map[string]any{"segments": []any{map[string]any{"id": 2, "ts_ms": 2, "timestamp": "2026-01-01T00:00:01Z", "data": "world\n"}}, "next_since": 2},
					"stderr":          map[string]any{"segments": []any{map[string]any{"id": 1, "ts_ms": 2, "timestamp": "2026-01-01T00:00:01Z", "data": "warn\n"}}, "next_since": 1},
					"output_complete": true,
				})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_1/files":
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				writeJSON(400, map[string]any{"error": map[string]any{"code": "invalid_request", "detail": "bad content type"}})
				return
			}
			mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
			part, err := mr.NextPart()
			if err != nil {
				writeJSON(400, map[string]any{"error": map[string]any{"code": "invalid_request", "detail": "missing part"}})
				return
			}
			data, _ := io.ReadAll(part)
			sum := sha256.Sum256(data)
			sumHex := hex.EncodeToString(sum[:])
			gw.mu.Lock()
			if gw.badUploadReceipt {
				sumHex = strings.Repeat("0", 64)
			}
			gw.mu.Unlock()
			writeJSON(200, map[string]any{"size": len(data), "sha256": sumHex})
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_1/files":
			gw.mu.Lock()
			payload := gw.downloadPayload
			corrupt := gw.corruptDownload
			trunc := gw.truncateDownload
			gw.mu.Unlock()

			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			h1 := textproto.MIMEHeader{}
			h1.Set("Content-Type", "application/octet-stream")
			p1, _ := mw.CreatePart(h1)
			_, _ = p1.Write(payload)
			h2 := textproto.MIMEHeader{}
			h2.Set("Content-Type", "application/json")
			p2, _ := mw.CreatePart(h2)
			sum := sha256.Sum256(payload)
			sumHex := hex.EncodeToString(sum[:])
			if corrupt {
				sumHex = strings.Repeat("0", 64)
			}
			_ = json.NewEncoder(p2).Encode(map[string]any{"size": len(payload), "sha256": sumHex})
			_ = mw.Close()

			wire := buf.Bytes()
			if trunc {
				wire = wire[:len(wire)/2]
			}
			w.Header().Set("Content-Type", `multipart/mixed; boundary="`+mw.Boundary()+`"`)
			w.WriteHeader(200)
			_, _ = w.Write(wire)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/me":
			writeJSON(200, map[string]any{
				"user":         map[string]any{"id": "usr_1", "email": "dev@example.com", "name": "Dev"},
				"organization": map[string]any{"id": "org_1", "name": "Acme", "slug": "acme", "role": "owner"},
				"project_id":   nil,
				"via":          "api_key",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			writeJSON(200, map[string]any{"items": []any{map[string]any{"id": "prj_1", "slug": "default", "name": "Default", "created_at": 1, "active_sandboxes": 1, "api_keys": 1, "spent_30d_micro": 0}}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/default/offers":
			writeJSON(200, map[string]any{
				"project": "default",
				"gpus":    map[string]any{"models": []string{"rtx5080"}, "classes": []string{"cuda"}, "offered": []string{"rtx5080"}, "per_gpu_limits": []any{}},
				"limits":  map[string]any{"max_sandboxes": 10, "max_accelerators": 4, "max_vcpus": 64, "max_memory_mb": 262144, "max_life_seconds": 86400},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/prices":
			writeJSON(200, map[string]any{"currency": "USD", "credits_per_usd": 1, "items": []any{}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/hardware":
			writeJSON(200, map[string]any{"items": []any{sampleSandbox("sb_1", "running", gen.Gateway, nil).Hardware}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/credits":
			writeJSON(200, map[string]any{"next_expiry": nil, "balance_micro": 5000000, "granted_micro": 5000000, "spent_last_24h_micro": 0, "ledger": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/nodes/enroll-ticket":
			writeJSON(201, map[string]any{
				"node_id": "node_1", "name": "worker-a", "organization": "acme", "project": "default",
				"zone": "external", "endpoint": "https://rsibox.ai", "enroll_ticket": "tkt_example_1", "expires_at_ms": 1700003600000,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/nodes":
			writeJSON(200, map[string]any{"items": []any{}})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/nodes/worker-a/projects":
			var req gen.SetNodeProjectsRequest
			_ = json.Unmarshal(body, &req)
			if bytes.Contains(body, []byte(`"revision"`)) || r.URL.Query().Has("region") {
				t.Error("legacy SetNodeProjects must omit revision and region")
			}
			writeJSON(200, map[string]any{"node_id": "node_1", "projects": req.Projects})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/nodes/worker-a":
			writeJSON(200, map[string]any{"node_id": "node_1", "name": "worker-a", "status": "unenrolled"})
		case r.URL.Path == "/compute/v1/sandboxes/err_ratio":
			w.Header().Set("X-BB-Error-Code", "gpu_resource_ratio_exceeded")
			writeJSON(400, map[string]any{
				"error": map[string]any{
					"code":   "gpu_resource_ratio_exceeded",
					"detail": "Too many vCPUs",
					"details": map[string]any{
						"gpu_count": 1,
						"requested": map[string]any{"vcpus": 64, "memory_mb": 4096, "disk_mb": 20480},
						"limits":    []any{map[string]any{"vcpus": 16, "memory_mb": 65536, "disk_mb": 204800, "exceeded": []string{"vcpus"}}},
					},
				},
			})
		case r.URL.Path == "/compute/v1/sandboxes/err_503":
			w.Header().Set("X-BB-Error-Code", "compute_unavailable")
			writeJSON(503, map[string]any{"error": map[string]any{"code": "compute_unavailable", "detail": "Disabled"}})
		case r.URL.Path == "/v1/projects/bad/offers":
			writeJSON(400, map[string]any{"error": "invalid_request", "message": "bad slug", "field": "slug"})
		default:
			writeJSON(404, map[string]any{"error": map[string]any{"code": "not_found", "detail": "No such resource"}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, gw
}

func TestAll25Operations(t *testing.T) {
	srv, gw := newMockGateway(t)
	c, err := rsibox.NewClient(
		rsibox.WithBaseURL(srv.URL),
		rsibox.WithAPIKey("rsi_test_go_token_123456"),
		rsibox.WithProject("default"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// Compute (15)
	if h, err := c.ComputeHealth(ctx); err != nil || !h.Ok {
		t.Fatalf("ComputeHealth: %+v, %v", h, err)
	}
	if created, err := c.CreateSandbox(ctx, gen.CreateSandboxRequest{Name: rsibox.Ptr("demo"), Spec: &gen.SandboxSpecRequest{Network: rsibox.Ptr(gen.None)}}); err != nil || created.Id != "sb_created" {
		t.Fatalf("CreateSandbox: %+v, %v", created, err)
	}
	if rec, err := c.GetSandboxByCreateKey(ctx, "k1"); err != nil || rec.Id != "sb_recovered" {
		t.Fatalf("GetSandboxByCreateKey: %+v, %v", rec, err)
	}
	if list, err := c.ListSandboxes(ctx, &rsibox.ListSandboxesOptions{Limit: 10, States: []string{"running"}, Runtime: gen.SandboxVm}); err != nil || len(list.Items) != 1 {
		t.Fatalf("ListSandboxes: %+v, %v", list, err)
	}
	if box, err := c.GetSandbox(ctx, "sb_1"); err != nil || box.Region == nil || *box.Region != "us-west-1" {
		t.Fatalf("GetSandbox: %+v, %v", box, err)
	}
	if waited, err := c.WaitSandbox(ctx, "sb_boot", "queued", 5); err != nil || waited.State != "starting" {
		t.Fatalf("WaitSandbox: %+v, %v", waited, err)
	}
	if gpu, err := c.GetSandboxGPUStatus(ctx, "sb_1"); err != nil || len(gpu.Devices) != 1 {
		t.Fatalf("GetSandboxGPUStatus: %+v, %v", gpu, err)
	}
	if evs, err := c.GetSandboxEvents(ctx, "sb_1", 0, 0); err != nil || len(evs.Items) != 1 {
		t.Fatalf("GetSandboxEvents: %+v, %v", evs, err)
	}
	if netRes, err := c.SetSandboxNetwork(ctx, "sb_1", gen.SandboxNetworkRequest{Network: gen.Gateway, AllowedHosts: rsibox.Ptr([]string{"example.com"})}, 5); err != nil || netRes.Network != gen.Gateway {
		t.Fatalf("SetSandboxNetwork: %+v, %v", netRes, err)
	}
	if stop, err := c.StopSandbox(ctx, "sb_1"); err != nil || stop.State != "terminating" {
		t.Fatalf("StopSandbox: %+v, %v", stop, err)
	}
	if ex, err := c.ExecSandbox(ctx, "sb_1", gen.ExecSandboxRequest{Cmd: []string{"echo", "hi"}}); err != nil || ex.ExecId != "exec_1" {
		t.Fatalf("ExecSandbox: %+v, %v", ex, err)
	}
	if st, err := c.GetExec(ctx, "exec_1", 0); err != nil || st.ExitCode == nil || *st.ExitCode != 0 {
		t.Fatalf("GetExec: %+v, %v", st, err)
	}
	if out, err := c.GetExecOutput(ctx, "exec_1", 0, 0, 0); err != nil || len(out.Stdout.Segments) != 1 {
		t.Fatalf("GetExecOutput: %+v, %v", out, err)
	}
	payload := []byte("upload payload")
	if putRes, err := c.UploadFile(ctx, "sb_1", "tmp/a.txt", bytes.NewReader(payload), rsibox.WithFileMode(0o644)); err != nil || putRes.Size != int64(len(payload)) {
		t.Fatalf("UploadFile: %+v, %v", putRes, err)
	}
	var dl bytes.Buffer
	if dlRes, err := c.DownloadFile(ctx, "sb_1", "tmp/a.txt", &dl); err != nil || !bytes.Equal(dl.Bytes(), gw.downloadPayload) || dlRes.Size != int64(len(gw.downloadPayload)) {
		t.Fatalf("DownloadFile: %+v, %v", dlRes, err)
	}

	// Discovery (6)
	if me, err := c.GetMe(ctx); err != nil || me.Organization == nil || me.Organization.Slug != "acme" {
		t.Fatalf("GetMe: %+v, %v", me, err)
	}
	if projs, err := c.ListProjects(ctx); err != nil || len(projs.Items) != 1 {
		t.Fatalf("ListProjects: %+v, %v", projs, err)
	}
	if offers, err := c.GetProjectOffers(ctx, "default"); err != nil || offers.Project != "default" {
		t.Fatalf("GetProjectOffers: %+v, %v", offers, err)
	}
	if prices, err := c.ListPrices(ctx, "default"); err != nil || prices.Currency != "USD" {
		t.Fatalf("ListPrices: %+v, %v", prices, err)
	}
	if hw, err := c.ListHardware(ctx, "default"); err != nil || len(hw.Items) != 1 {
		t.Fatalf("ListHardware: %+v, %v", hw, err)
	}
	if credits, err := c.GetCredits(ctx); err != nil || credits.BalanceMicro == nil || *credits.BalanceMicro != 5000000 {
		t.Fatalf("GetCredits: %+v, %v", credits, err)
	}

	// BYO Nodes (4)
	if tkt, err := c.CreateNodeEnrollTicket(ctx, gen.CreateNodeEnrollTicketRequest{Name: "worker-a"}); err != nil || tkt.NodeId != "node_1" {
		t.Fatalf("CreateNodeEnrollTicket: %+v, %v", tkt, err)
	}
	if nodes, err := c.ListEnrolledNodes(ctx, &rsibox.ListEnrolledNodesOptions{Org: "acme"}); err != nil || len(nodes.Items) != 0 {
		t.Fatalf("ListEnrolledNodes: %+v, %v", nodes, err)
	}
	if updated, err := c.SetNodeProjects(ctx, "worker-a", []string{"default"}, "acme"); err != nil || len(updated.Projects) != 1 {
		t.Fatalf("SetNodeProjects: %+v, %v", updated, err)
	}
	if unenrolled, err := c.UnenrollNode(ctx, "worker-a", "acme"); err != nil || unenrolled.Status != "unenrolled" {
		t.Fatalf("UnenrollNode: %+v, %v", unenrolled, err)
	}
}

func TestSetNodeProjectsWithOptions(t *testing.T) {
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v1/nodes?org=acme":
			_, _ = io.WriteString(w, `{"items":[{"node_id":"n1","region":"us-west-1","revision":0}],"regions":["us-west-1"]}`)
		case "PUT /v1/nodes/n1/projects?org=acme&region=us-west-1":
			var body gen.SetNodeProjectsRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Projects == nil || len(body.Projects) != 0 || body.Revision == nil || *body.Revision != 0 {
				t.Errorf("unexpected body %+v, %v", body, err)
			}
			if writes.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"node_id":"n1","projects":[],"revision":1}`)
				return
			}
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"conflict","message":"stale revision"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c, err := rsibox.NewClient(rsibox.WithBaseURL(srv.URL), rsibox.WithAPIKey("rsi_test_go_token_123456"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	list, err := c.ListEnrolledNodes(ctx, &rsibox.ListEnrolledNodesOptions{Org: "acme"})
	if err != nil || len(list.Items) != 1 || list.Items[0].Region == nil || list.Regions == nil {
		t.Fatalf("list = %+v, %v", list, err)
	}
	n := list.Items[0]
	opts := rsibox.SetNodeProjectsOptions{Org: "acme", Region: *n.Region, Revision: n.Revision}
	updated, err := c.SetNodeProjectsWithOptions(ctx, n.NodeId, nil, opts)
	if err != nil || updated.Revision == nil || *updated.Revision != 1 {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	_, err = c.SetNodeProjectsWithOptions(ctx, n.NodeId, nil, opts)
	var apiErr *rsibox.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Code != "conflict" || writes.Load() != 2 {
		t.Fatalf("stale write = %v, total writes = %d", err, writes.Load())
	}
	for _, revision := range []int64{-1, 1 << 53} {
		opts.Revision = &revision
		if _, err := c.SetNodeProjectsWithOptions(ctx, n.NodeId, nil, opts); err == nil {
			t.Fatalf("accepted invalid revision %d", revision)
		}
	}
	if _, err := c.SetNodeProjectsWithOptions(ctx, n.NodeId, nil, rsibox.SetNodeProjectsOptions{Region: "us/west"}); err == nil {
		t.Fatal("accepted invalid region")
	}
}

func TestSessionAndProjectDiscovery(t *testing.T) {
	srv, gw := newMockGateway(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv("RSIBOX_API_URL", srv.URL)
	t.Setenv("RSIBOX_API_KEY", "")
	t.Setenv("RSIBOX_PROJECT", "")

	dir := filepath.Join(tmp, "rsibox")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sessSum := sha256.Sum256([]byte(srv.URL))
	sessPath := filepath.Join(dir, "session-"+hex.EncodeToString(sessSum[:])+".json")
	if err := os.WriteFile(sessPath, []byte(`{"access_token":"sess_go_tok","expires_at":9999999999,"account":"usr_1/org_1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	projSum := sha256.Sum256([]byte(srv.URL + "\x00account\x00usr_1/org_1"))
	projPath := filepath.Join(dir, "project-"+hex.EncodeToString(projSum[:])+".json")
	if err := os.WriteFile(projPath, []byte(`"team-go"`), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := rsibox.NewClient()
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if c.Project() != "team-go" {
		t.Fatalf("Project() = %q, want team-go", c.Project())
	}
	if _, err := c.ComputeHealth(context.Background()); err != nil {
		t.Fatalf("ComputeHealth: %v", err)
	}
	gw.mu.Lock()
	last := gw.requests[len(gw.requests)-1]
	gw.mu.Unlock()
	if got := last.headers.Get("Authorization"); got != "Bearer sess_go_tok" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := last.headers.Get("X-Breadboard-Project"); got != "team-go" {
		t.Fatalf("X-Breadboard-Project = %q", got)
	}
}

func TestRetriesErrorsAndHelpers(t *testing.T) {
	srv, gw := newMockGateway(t)
	c, err := rsibox.NewClient(rsibox.WithBaseURL(srv.URL), rsibox.WithAPIKey("rsi_test_go_token_123456"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Retry on 503 with Retry-After, preserving Idempotency-Key
	gw.mu.Lock()
	gw.retryOnce = 1
	gw.mu.Unlock()
	created, err := c.CreateSandbox(ctx, gen.CreateSandboxRequest{}, rsibox.WithIdempotencyKey("go-idem-1"))
	if err != nil || created.Id != "sb_created" {
		t.Fatalf("CreateSandbox retry: %+v, %v", created, err)
	}
	gw.mu.Lock()
	if len(gw.requests) != 2 || gw.requests[0].headers.Get("Idempotency-Key") != "go-idem-1" || gw.requests[1].headers.Get("Idempotency-Key") != "go-idem-1" {
		t.Fatalf("expected 2 requests preserving Idempotency-Key, got %d", len(gw.requests))
	}
	beforeNoRetry := len(gw.requests)
	gw.mu.Unlock()

	// 503 WITHOUT Retry-After must NOT retry
	_, err = c.GetSandbox(ctx, "err_503")
	var apiErr *rsibox.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 503 || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable 503 APIError, got %v", err)
	}
	gw.mu.Lock()
	if len(gw.requests) != beforeNoRetry+1 {
		t.Fatalf("503 without Retry-After unexpectedly retried")
	}
	gw.mu.Unlock()

	// Error envelope normalization (/compute with details & /v1 with field)
	_, err = c.GetSandbox(ctx, "err_ratio")
	if !errors.As(err, &apiErr) || apiErr.Code != "gpu_resource_ratio_exceeded" || apiErr.Details == nil || apiErr.Details.GpuCount != 1 {
		t.Fatalf("expected ratio details APIError, got %+v", apiErr)
	}
	_, err = c.GetProjectOffers(ctx, "bad")
	if !errors.As(err, &apiErr) || apiErr.Code != "invalid_request" || apiErr.Field != "slug" {
		t.Fatalf("expected account field APIError, got %+v", apiErr)
	}

	// WaitUntilRunning + RunCommand + PackageSet
	if box, err := c.WaitUntilRunning(ctx, "sb_boot"); err != nil || box.State != "running" {
		t.Fatalf("WaitUntilRunning: %+v, %v", box, err)
	}
	var streamedOut bytes.Buffer
	res, err := c.RunCommand(ctx, "sb_1", gen.ExecSandboxRequest{Cmd: []string{"echo", "hello"}}, rsibox.WithStdout(&streamedOut))
	if err != nil || res.Stdout != "hello world\n" || res.Stderr != "warn\n" || streamedOut.String() != "hello world\n" {
		t.Fatalf("RunCommand: %+v, %v", res, err)
	}

	for _, preset := range []string{"gpu", "accelerator"} {
		gw.mu.Lock()
		gw.execPolls = 0
		gw.sandboxNetwork = gen.None
		gw.sandboxHosts = nil
		reqStart := len(gw.requests)
		gw.mu.Unlock()
		pkgRes, err := c.PackageSet(ctx, "sb_1", preset)
		if err != nil || pkgRes.ExitCode == nil || *pkgRes.ExitCode != 0 {
			t.Fatalf("PackageSet(%q): %+v, %v", preset, pkgRes, err)
		}
		gw.mu.Lock()
		restoredNet := gw.sandboxNetwork
		var execBody []byte
		for _, r := range gw.requests[reqStart:] {
			if r.method == http.MethodPost && r.path == "/compute/v1/sandboxes/sb_1/exec" {
				execBody = r.body
			}
		}
		gw.mu.Unlock()
		if restoredNet != gen.None {
			t.Fatalf("PackageSet(%q) did not restore network to none, got %q", preset, restoredNet)
		}
		var execReq gen.ExecSandboxRequest
		if err := json.Unmarshal(execBody, &execReq); err != nil {
			t.Fatalf("unmarshal PackageSet(%q) exec request: %v", preset, err)
		}
		wantCmd := []string{"bb-guest-agent", "package-set", "accelerator"}
		if !slices.Equal(execReq.Cmd, wantCmd) {
			t.Fatalf("PackageSet(%q) sent cmd %v, want %v", preset, execReq.Cmd, wantCmd)
		}
	}

	// Corrupt / truncated download receipt and bad upload receipt must fail
	gw.mu.Lock()
	gw.corruptDownload = true
	gw.mu.Unlock()
	if _, err := c.DownloadFile(ctx, "sb_1", "tmp/f.bin", io.Discard); err == nil {
		t.Fatal("expected error for corrupt download receipt")
	}
	gw.mu.Lock()
	gw.corruptDownload = false
	gw.truncateDownload = true
	gw.mu.Unlock()
	if _, err := c.DownloadFile(ctx, "sb_1", "tmp/f.bin", io.Discard); err == nil {
		t.Fatal("expected error for truncated download")
	}
	gw.mu.Lock()
	gw.truncateDownload = false
	gw.badUploadReceipt = true
	gw.mu.Unlock()
	if _, err := c.UploadFile(ctx, "sb_1", "tmp/f.bin", bytes.NewReader([]byte("abc"))); err == nil {
		t.Fatal("expected error for mismatched upload receipt")
	}
}

func TestDirectFileTransferAndFallbacks(t *testing.T) {
	const apiKey = "rsi_test_go_secret_key_999"
	const project = "team-direct"
	const putTicket = "direct_put_ticket_token_01"
	const getTicket = "direct_get_ticket_token_02"

	var (
		nodeMu         sync.Mutex
		nodeReqs       []recordedReq
		nodeStored     = map[string][]byte{}
		nodeCorruptGet bool
		gwMu           sync.Mutex
		gwLegacyCalls  int
		gwTickets      int
		gwDirectMode   = "available" // "available" | "unavailable" | "404" | "409"
		lastTicketReq  gen.DirectFileTransferRequest
	)

	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		nodeMu.Lock()
		nodeReqs = append(nodeReqs, recordedReq{
			method:  r.Method,
			path:    r.URL.Path,
			headers: r.Header.Clone(),
			body:    body,
		})
		corrupt := nodeCorruptGet
		nodeMu.Unlock()

		// Security invariant: RSIBox API key and project header must NEVER reach the node.
		if strings.Contains(r.Header.Get("Authorization"), apiKey) {
			t.Errorf("RSIBox API key leaked to direct node: %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Breadboard-Project") != "" {
			t.Errorf("X-Breadboard-Project leaked to direct node: %q", r.Header.Get("X-Breadboard-Project"))
		}

		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/direct-file":
			if got := r.Header.Get("Authorization"); got != "Bearer "+putTicket {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			sum := sha256.Sum256(body)
			sumHex := hex.EncodeToString(sum[:])
			nodeMu.Lock()
			nodeStored["tmp/direct.bin"] = append([]byte(nil), body...)
			nodeMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"size": len(body), "sha256": sumHex})

		case r.Method == http.MethodGet && r.URL.Path == "/v1/direct-file":
			if got := r.Header.Get("Authorization"); got != "Bearer "+getTicket {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			nodeMu.Lock()
			payload := append([]byte(nil), nodeStored["tmp/direct.bin"]...)
			nodeMu.Unlock()
			sum := sha256.Sum256(payload)
			sumHex := hex.EncodeToString(sum[:])
			if corrupt {
				sumHex = strings.Repeat("0", 64)
			}
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			h1 := textproto.MIMEHeader{}
			h1.Set("Content-Type", "application/octet-stream")
			p1, _ := mw.CreatePart(h1)
			_, _ = p1.Write(payload)
			h2 := textproto.MIMEHeader{}
			h2.Set("Content-Type", "application/json")
			p2, _ := mw.CreatePart(h2)
			_ = json.NewEncoder(p2).Encode(map[string]any{"size": len(payload), "sha256": sumHex})
			_ = mw.Close()
			w.Header().Set("Content-Type", `multipart/mixed; boundary="`+mw.Boundary()+`"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(buf.Bytes())

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(nodeSrv.Close)

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		writeJSON := func(status int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(v)
		}

		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files/direct-transfer"):
			var req gen.DirectFileTransferRequest
			_ = json.Unmarshal(body, &req)
			gwMu.Lock()
			mode := gwDirectMode
			lastTicketReq = req
			gwTickets++
			gwMu.Unlock()

			switch mode {
			case "404":
				writeJSON(http.StatusNotFound, map[string]any{"error": map[string]any{"code": "not_found", "detail": "unsupported"}})
			case "409":
				writeJSON(http.StatusConflict, map[string]any{"error": map[string]any{"code": "sandbox_not_live", "detail": "not running"}})
			case "unavailable":
				writeJSON(http.StatusOK, map[string]any{"available": false, "reason": "node_no_direct_file"})
			case "unknown":
				writeJSON(http.StatusOK, map[string]any{"available": nil})
			default:
				tok := putTicket
				method := "PUT"
				if req.Op == gen.Get {
					tok = getTicket
					method = "GET"
				}
				writeJSON(http.StatusOK, map[string]any{
					"available": true,
					"url":       nodeSrv.URL + "/v1/direct-file",
					"method":    method,
					"token":     tok,
					"max_bytes": 1073741824,
				})
			}

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files"):
			gwMu.Lock()
			gwLegacyCalls++
			gwMu.Unlock()
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				writeJSON(400, map[string]any{"error": map[string]any{"code": "invalid_request", "detail": "bad content type"}})
				return
			}
			mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
			part, _ := mr.NextPart()
			data, _ := io.ReadAll(part)
			sum := sha256.Sum256(data)
			writeJSON(200, map[string]any{"size": len(data), "sha256": hex.EncodeToString(sum[:])})

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/files"):
			gwMu.Lock()
			gwLegacyCalls++
			gwMu.Unlock()
			payload := []byte("legacy fallback payload")
			sum := sha256.Sum256(payload)
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			h1 := textproto.MIMEHeader{}
			h1.Set("Content-Type", "application/octet-stream")
			p1, _ := mw.CreatePart(h1)
			_, _ = p1.Write(payload)
			h2 := textproto.MIMEHeader{}
			h2.Set("Content-Type", "application/json")
			p2, _ := mw.CreatePart(h2)
			_ = json.NewEncoder(p2).Encode(map[string]any{"size": len(payload), "sha256": hex.EncodeToString(sum[:])})
			_ = mw.Close()
			w.Header().Set("Content-Type", `multipart/mixed; boundary="`+mw.Boundary()+`"`)
			w.WriteHeader(200)
			_, _ = w.Write(buf.Bytes())

		default:
			writeJSON(404, map[string]any{"error": map[string]any{"code": "not_found", "detail": "not found"}})
		}
	}))
	t.Cleanup(gwSrv.Close)

	c, err := rsibox.NewClient(
		rsibox.WithBaseURL(gwSrv.URL),
		rsibox.WithAPIKey(apiKey),
		rsibox.WithProject(project),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// 1. Direct PUT with explicit size & sha256 + Direct GET against separate node server.
	payload := bytes.Repeat([]byte("d"), 64<<10)
	sum := sha256.Sum256(payload)
	sumHex := hex.EncodeToString(sum[:])
	putRes, err := c.UploadFile(ctx, "sb_dir", "tmp/direct.bin", bytes.NewReader(payload),
		rsibox.WithFileMode(0o640),
		rsibox.WithFileSize(int64(len(payload))),
		rsibox.WithFileSHA256(sumHex),
	)
	if err != nil || putRes.Size != int64(len(payload)) || putRes.Sha256 != sumHex {
		t.Fatalf("direct UploadFile: %+v, %v", putRes, err)
	}
	gwMu.Lock()
	if gwLegacyCalls != 0 {
		t.Fatalf("expected 0 legacy gateway calls on direct upload, got %d", gwLegacyCalls)
	}
	if lastTicketReq.Op != gen.Put || lastTicketReq.Path != "tmp/direct.bin" || lastTicketReq.Mode == nil || *lastTicketReq.Mode != 0o640 {
		t.Fatalf("unexpected direct-transfer ticket request: %+v", lastTicketReq)
	}
	gwMu.Unlock()

	nodeMu.Lock()
	if len(nodeReqs) != 1 || nodeReqs[0].method != http.MethodPut ||
		nodeReqs[0].headers.Get("Authorization") != "Bearer "+putTicket ||
		nodeReqs[0].headers.Get("Content-Type") != "application/octet-stream" ||
		nodeReqs[0].headers.Get("X-BB-File-Size") != "65536" ||
		nodeReqs[0].headers.Get("X-BB-File-SHA256") != sumHex ||
		!bytes.Equal(nodeReqs[0].body, payload) {
		t.Fatalf("unexpected direct PUT request to node: %+v", nodeReqs[0])
	}
	nodeMu.Unlock()

	// 2. Direct PUT with unknown-size non-seekable io.Reader (chunked streaming).
	unknownPayload := []byte("chunked unknown size direct upload")
	unknownRes, err := c.UploadFile(ctx, "sb_dir", "tmp/direct.bin", io.NopCloser(bytes.NewReader(unknownPayload)))
	if err != nil || unknownRes.Size != int64(len(unknownPayload)) {
		t.Fatalf("direct unknown-size UploadFile: %+v, %v", unknownRes, err)
	}

	// 3. Direct GET verifies multipart/mixed + SHA-256 receipt with 0 gateway /files calls.
	var dlBuf bytes.Buffer
	dlRes, err := c.DownloadFile(ctx, "sb_dir", "tmp/direct.bin", &dlBuf)
	if err != nil || dlRes.Size != int64(len(unknownPayload)) || !bytes.Equal(dlBuf.Bytes(), unknownPayload) {
		t.Fatalf("direct DownloadFile: %+v, %v", dlRes, err)
	}
	gwMu.Lock()
	if gwLegacyCalls != 0 {
		t.Fatalf("expected 0 legacy gateway calls after direct PUT+GET, got %d", gwLegacyCalls)
	}
	gwMu.Unlock()

	// 4. Corrupted receipt on direct GET must fail.
	nodeMu.Lock()
	nodeCorruptGet = true
	nodeMu.Unlock()
	if _, err := c.DownloadFile(ctx, "sb_dir", "tmp/direct.bin", io.Discard); err == nil {
		t.Fatal("expected error for corrupted direct download receipt")
	}
	nodeMu.Lock()
	nodeCorruptGet = false
	nodeMu.Unlock()

	// Small, known-size uploads skip the ticket but do not disable direct transfers.
	for _, size := range []int{0, (64 << 10) - 1} {
		if _, err := c.UploadFile(ctx, "sb_dir", "tmp/small", bytes.NewReader(payload[:size])); err != nil {
			t.Fatal(err)
		}
	}
	gwMu.Lock()
	if gwTickets != 4 || gwLegacyCalls != 2 {
		t.Errorf("after small uploads: tickets=%d gateway=%d", gwTickets, gwLegacyCalls)
	}
	gwLegacyCalls = 0
	gwDirectMode = "unknown"
	gwMu.Unlock()
	for range 2 {
		if _, err := c.DownloadFile(ctx, "sb_unknown", "tmp/direct.bin", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	gwMu.Lock()
	if gwTickets != 6 || gwLegacyCalls != 2 {
		t.Errorf("missing availability must not suppress the next ticket: tickets=%d gateway=%d", gwTickets, gwLegacyCalls)
	}
	gwLegacyCalls = 0
	gwDirectMode = "unavailable"
	gwMu.Unlock()
	// 5. One negative ticket covers uploads and downloads for this sandbox.
	fbPayload := payload
	if res, err := c.UploadFile(ctx, "sb_dir", "tmp/fb.bin", bytes.NewReader(fbPayload)); err != nil || res.Size != int64(len(fbPayload)) {
		t.Fatalf("unavailable fallback UploadFile: %+v, %v", res, err)
	}
	var fbOut bytes.Buffer
	if _, err := c.DownloadFile(ctx, "sb_dir", "tmp/fb.bin", &fbOut); err != nil || fbOut.String() != "legacy fallback payload" {
		t.Fatalf("unavailable fallback DownloadFile: %q, %v", fbOut.String(), err)
	}
	gwMu.Lock()
	if gwLegacyCalls != 2 || gwTickets != 7 {
		t.Errorf("after available=false: tickets=%d gateway=%d", gwTickets, gwLegacyCalls)
	}
	gwDirectMode = "404"
	gwMu.Unlock()

	// 6. Fallback when /files/direct-transfer returns 404.
	if res, err := c.UploadFile(ctx, "sb_other", "tmp/fb404.bin", bytes.NewReader(fbPayload)); err != nil || res.Size != int64(len(fbPayload)) {
		t.Fatalf("404 fallback UploadFile: %+v, %v", res, err)
	}
	fbOut.Reset()
	if _, err := c.DownloadFile(ctx, "sb_other", "tmp/fb404.bin", &fbOut); err != nil || fbOut.String() != "legacy fallback payload" {
		t.Fatalf("404 fallback DownloadFile: %q, %v", fbOut.String(), err)
	}
	gwMu.Lock()
	if gwLegacyCalls != 4 {
		t.Fatalf("expected 4 legacy calls after 404 fallback, got %d", gwLegacyCalls)
	}
	gwDirectMode = "409"
	gwMu.Unlock()

	// 7. Non-fallback error (409) must be returned immediately without calling legacy /files.
	_, err = c.DownloadFile(ctx, "sb_other", "tmp/err.bin", io.Discard)
	var apiErr *rsibox.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 APIError, got %v", err)
	}
	gwMu.Lock()
	if gwLegacyCalls != 4 {
		t.Fatalf("409 unexpectedly fell back to legacy /files (calls=%d)", gwLegacyCalls)
	}
	gwMu.Unlock()
}

type uploadRaceReader struct {
	data        []byte
	offset      int
	returned    atomic.Bool
	afterReturn atomic.Bool
}

func (r *uploadRaceReader) Read(p []byte) (int, error) {
	if r.returned.Load() {
		r.afterReturn.Store(true)
	}
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	n := len(p)
	if n > 1024 {
		n = 1024
	}
	if rem := len(r.data) - r.offset; n > rem {
		n = rem
	}
	copy(p[:n], r.data[r.offset:r.offset+n])
	r.offset += n
	return n, nil
}

func TestUploadFileEarlyResponseNoRaceOrLeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/compute/v1/sandboxes/sb_race/files/direct-transfer" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","detail":"unsupported"}}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_race/files" {
			// Read only a small prefix and respond 200 immediately while the client
			// producer goroutine is still streaming the multipart body.
			var prefix [16]byte
			_, _ = io.ReadFull(r.Body, prefix[:])
			body := []byte(`{"size":16,"sha256":"0000000000000000000000000000000000000000000000000000000000000000"}`)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	c, err := rsibox.NewClient(
		rsibox.WithBaseURL(srv.URL),
		rsibox.WithAPIKey("rsi_test_go_token_123456"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	payload := bytes.Repeat([]byte("r"), 512*1024)
	for i := 0; i < 20; i++ {
		reader := &uploadRaceReader{data: payload}
		_, err := c.UploadFile(context.Background(), "sb_race", "tmp/race.bin", reader)
		reader.returned.Store(true)
		if err == nil {
			t.Fatalf("iteration %d: expected upload error on early server response", i)
		}
		if reader.afterReturn.Load() {
			t.Fatalf("iteration %d: upload producer goroutine kept reading after UploadFile returned", i)
		}
	}
}

func TestDatasetsAPI(t *testing.T) {
	const apiKey = "rsi_test_go_datasets_0123456789abcdef"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized","message":"invalid token"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/datasets/import":
			var req gen.ImportDatasetRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode import request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Name != "fineweb-edu" || req.SourceType != gen.DatasetSourceTypeHuggingface || req.SourceUri != "HuggingFaceFW/fineweb-edu" {
				t.Errorf("unexpected import request: %+v", req)
			}
			version := "v1"
			if req.Version != nil {
				version = *req.Version
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{
				"dataset": {
					"id": "ds_01",
					"org_id": "org_1",
					"team_id": "org_1",
					"name": "fineweb-edu",
					"visibility": "private",
					"source_type": "huggingface",
					"source_uri": "HuggingFaceFW/fineweb-edu",
					"size_bytes": 0,
					"status": "pending",
					"created_at": 1700000000000,
					"updated_at": 1700000000000
				},
				"version": {
					"id": "dsv_01",
					"dataset_id": "ds_01",
					"version": "`+version+`",
					"digest": null,
					"size_bytes": 0,
					"status": "pending",
					"created_at": 1700000000000,
					"ready_at": null
				},
				"import_job": {
					"id": "dij_01",
					"dataset_id": "ds_01",
					"version_id": "dsv_01",
					"org_id": "org_1",
					"team_id": "org_1",
					"source_type": "huggingface",
					"source_uri": "HuggingFaceFW/fineweb-edu",
					"status": "queued",
					"error_message": null,
					"created_at": 1700000000000,
					"updated_at": 1700000000000
				}
			}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/datasets":
			_, _ = io.WriteString(w, `{
				"items": [
					{
						"id": "ds_01",
						"org_id": "org_1",
						"team_id": "org_1",
						"name": "fineweb-edu",
						"visibility": "private",
						"source_type": "huggingface",
						"source_uri": "HuggingFaceFW/fineweb-edu",
						"size_bytes": 1073741824,
						"status": "ready",
						"created_at": 1700000000000,
						"updated_at": 1700000001000
					},
					{
						"id": "ds_pub",
						"org_id": null,
						"team_id": null,
						"name": "imagenet",
						"visibility": "public",
						"source_type": "s3",
						"source_uri": "s3://public-datasets/imagenet",
						"size_bytes": 5368709120,
						"status": "ready",
						"created_at": 1699000000000,
						"updated_at": 1699000001000
					}
				],
				"storage": {
					"used_bytes": 1073741824,
					"free_tier_bytes": 107374182400,
					"billable_overage_bytes": 0
				}
			}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/datasets/ds_01":
			_, _ = io.WriteString(w, `{
				"dataset": {
					"id": "ds_01",
					"org_id": "org_1",
					"team_id": "org_1",
					"name": "fineweb-edu",
					"visibility": "private",
					"source_type": "huggingface",
					"source_uri": "HuggingFaceFW/fineweb-edu",
					"size_bytes": 1073741824,
					"status": "ready",
					"created_at": 1700000000000,
					"updated_at": 1700000001000
				},
				"versions": [
					{
						"id": "dsv_01",
						"dataset_id": "ds_01",
						"version": "v2",
						"digest": "sha256:abc123",
						"size_bytes": 1073741824,
						"status": "ready",
						"created_at": 1700000000000,
						"ready_at": 1700000001000
					}
				],
				"latest_import_job": {
					"id": "dij_01",
					"dataset_id": "ds_01",
					"version_id": "dsv_01",
					"org_id": "org_1",
					"team_id": "org_1",
					"source_type": "huggingface",
					"source_uri": "HuggingFaceFW/fineweb-edu",
					"status": "succeeded",
					"error_message": null,
					"created_at": 1700000000000,
					"updated_at": 1700000001000
				}
			}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/datasets/ds_pub":
			_, _ = io.WriteString(w, `{
				"dataset": {
					"id": "ds_pub",
					"org_id": null,
					"team_id": null,
					"name": "imagenet",
					"visibility": "public",
					"source_type": "s3",
					"source_uri": "s3://public-datasets/imagenet",
					"size_bytes": 5368709120,
					"status": "ready",
					"created_at": 1699000000000,
					"updated_at": 1699000001000
				},
				"versions": [],
				"latest_import_job": null
			}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/datasets/ds_01":
			_, _ = io.WriteString(w, `{"id":"ds_01","deleted":true,"deleted_at":1700000002000}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/datasets/ds_pub":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"forbidden","message":"Official public datasets cannot be deleted"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not_found","message":"Dataset not found"}`)
		}
	}))
	defer server.Close()

	c, err := rsibox.NewClient(rsibox.WithBaseURL(server.URL), rsibox.WithAPIKey(apiKey))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	imp, err := c.ImportDataset(context.Background(), gen.ImportDatasetRequest{
		Name:       "fineweb-edu",
		SourceType: gen.DatasetSourceTypeHuggingface,
		SourceUri:  "HuggingFaceFW/fineweb-edu",
		Version:    rsibox.Ptr("v2"),
	})
	if err != nil {
		t.Fatalf("ImportDataset: %v", err)
	}
	if imp.Dataset.Id != "ds_01" || imp.Version.Version != "v2" || imp.ImportJob.Status != gen.DatasetImportJobStatusQueued {
		t.Fatalf("unexpected import response: %+v", imp)
	}

	listed, err := c.ListDatasets(context.Background())
	if err != nil {
		t.Fatalf("ListDatasets: %v", err)
	}
	if len(listed.Items) != 2 || listed.Storage.UsedBytes != 1073741824 || listed.Storage.FreeTierBytes != 107374182400 || listed.Storage.BillableOverageBytes != 0 {
		t.Fatalf("unexpected list response: %+v", listed)
	}
	if listed.Items[1].TeamId != nil || listed.Items[1].Visibility != gen.DatasetVisibilityPublic {
		t.Fatalf("unexpected public dataset: %+v", listed.Items[1])
	}

	detail, err := c.GetDataset(context.Background(), "ds_01")
	if err != nil {
		t.Fatalf("GetDataset ds_01: %v", err)
	}
	if detail.Dataset.Id != "ds_01" || len(detail.Versions) != 1 || detail.LatestImportJob == nil || detail.LatestImportJob.Status != gen.DatasetImportJobStatusSucceeded {
		t.Fatalf("unexpected detail response: %+v", detail)
	}

	pubDetail, err := c.GetDataset(context.Background(), "ds_pub")
	if err != nil {
		t.Fatalf("GetDataset ds_pub: %v", err)
	}
	if pubDetail.LatestImportJob != nil {
		t.Fatalf("expected nil LatestImportJob for public dataset, got %+v", pubDetail.LatestImportJob)
	}

	del, err := c.DeleteDataset(context.Background(), "ds_01")
	if err != nil {
		t.Fatalf("DeleteDataset: %v", err)
	}
	if del.Id != "ds_01" || !del.Deleted || del.DeletedAt != 1700000002000 {
		t.Fatalf("unexpected delete response: %+v", del)
	}

	_, err = c.DeleteDataset(context.Background(), "ds_pub")
	var apiErr *rsibox.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 APIError for public delete, got %v", err)
	}
}

func TestGroupsEndpoints(t *testing.T) {
	const apiKey = "rsi_test_groups_0123456789abcdef"
	var gotProjectQuery, gotProjectHeader string
	var gotCreateReq rsibox.CreateGroupRequest

	sampleGroup := func() map[string]any {
		return map[string]any{
			"group_id":    "grp_01",
			"project_id":  "proj_1",
			"name":        "train-2n",
			"fail_fast":   true,
			"created_ms":  1700000000000,
			"world_size":  2,
			"master_addr": "198.51.100.10",
			"master_port": 29500,
			"peers": []map[string]any{
				{"rank": 0, "role": "worker", "sandbox_id": "sb_g0"},
				{"rank": 1, "role": "worker", "sandbox_id": "sb_g1"},
			},
			"members": []map[string]any{
				{"id": "sb_g0", "name": "train-2n-0", "project_id": "proj_1", "state": "running"},
				{"id": "sb_g1", "name": "train-2n-1", "project_id": "proj_1", "state": "running"},
			},
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if p := r.Header.Get("X-Breadboard-Project"); p != "" {
			gotProjectHeader = p
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/groups":
			if err := json.NewDecoder(r.Body).Decode(&gotCreateReq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(sampleGroup())
		case r.Method == http.MethodGet && r.URL.Path == "/v1/groups":
			gotProjectQuery = r.URL.Query().Get("project")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{sampleGroup()}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/groups/grp_01":
			_ = json.NewEncoder(w).Encode(sampleGroup())
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/groups/grp_01":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"group_id": "grp_01",
				"results": []map[string]any{
					{"sandbox_id": "sb_g0", "state": "terminating"},
					{"sandbox_id": "sb_g1", "state": "terminating"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	c, err := rsibox.NewClient(
		rsibox.WithBaseURL(server.URL),
		rsibox.WithAPIKey(apiKey),
		rsibox.WithProject("ml-lab"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	created, err := c.CreateGroup(context.Background(), rsibox.CreateGroupRequest{
		Name:     "train-2n",
		FailFast: rsibox.Ptr(true),
		Roles: []rsibox.GroupRoleSpec{
			{
				Role:  "worker",
				Count: 2,
				Spec: gen.SandboxSpecRequest{
					Accelerator: &gen.AcceleratorRequest{Model: rsibox.Ptr("rtx5080"), Count: rsibox.Ptr(1)},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if created.GroupID != "grp_01" || created.WorldSize != 2 || created.MasterPort != 29500 {
		t.Fatalf("unexpected created group: %+v", created)
	}
	if created.MasterAddr == nil || *created.MasterAddr != "198.51.100.10" {
		t.Fatalf("unexpected master_addr: %v", created.MasterAddr)
	}
	if len(created.Peers) != 2 || len(created.Members) != 2 {
		t.Fatalf("unexpected peers/members lengths: %d / %d", len(created.Peers), len(created.Members))
	}
	if gotCreateReq.Name != "train-2n" || gotCreateReq.FailFast == nil || !*gotCreateReq.FailFast || len(gotCreateReq.Roles) != 1 || gotCreateReq.Roles[0].Count != 2 {
		t.Fatalf("unexpected create request payload: %+v", gotCreateReq)
	}
	if gotProjectHeader != "ml-lab" {
		t.Fatalf("X-Breadboard-Project = %q, want ml-lab", gotProjectHeader)
	}

	listed, err := c.ListGroups(context.Background(), "ml-lab")
	if err != nil {
		t.Fatalf("ListGroups: %v", err)
	}
	if gotProjectQuery != "ml-lab" || len(listed.Items) != 1 || listed.Items[0].GroupID != "grp_01" {
		t.Fatalf("unexpected list response: query=%q items=%+v", gotProjectQuery, listed.Items)
	}

	got, err := c.GetGroup(context.Background(), "grp_01")
	if err != nil {
		t.Fatalf("GetGroup: %v", err)
	}
	if got.GroupID != "grp_01" || len(got.Peers) != 2 {
		t.Fatalf("unexpected get response: %+v", got)
	}

	deleted, err := c.DeleteGroup(context.Background(), "grp_01")
	if err != nil {
		t.Fatalf("DeleteGroup: %v", err)
	}
	if deleted.GroupID != "grp_01" || len(deleted.Results) != 2 || deleted.Results[0].State != "terminating" {
		t.Fatalf("unexpected delete response: %+v", deleted)
	}
}

func TestAcceleratorArchOffersAndCreate(t *testing.T) {
	var gotCreate gen.CreateSandboxRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/default/offers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project": "default",
				"gpus": map[string]any{
					"models":         []string{"rtx5080"},
					"classes":        []string{"cuda"},
					"offered":        []string{"rtx5080"},
					"per_gpu_limits": []any{},
					"available": []map[string]any{
						{
							"model":            "rtx5080",
							"label":            "Nvidia RTX 5080",
							"class":            "cuda",
							"arch":             "sm120",
							"free_gpus":        4,
							"total_gpus":       8,
							"max_per_node":     4,
							"available_nodes":  1,
							"credits_per_hour": 1.2,
						},
					},
				},
				"accelerator_arches": []map[string]any{
					{
						"class":           "cuda",
						"arch":            "sm120",
						"free_gpus":       4,
						"total_gpus":      8,
						"max_per_node":    4,
						"available_nodes": 1,
						"models":          []string{"rtx5080"},
					},
				},
				"limits": map[string]any{
					"max_sandboxes":    10,
					"max_accelerators": 4,
					"max_vcpus":        64,
					"max_memory_mb":    262144,
					"max_life_seconds": 86400,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes":
			if err := json.NewDecoder(r.Body).Decode(&gotCreate); err != nil {
				t.Errorf("decode create body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "sb_arch_1",
				"project": "default",
				"state":   "creating",
				"spec": map[string]any{
					"accelerator": map[string]any{
						"class": "cuda",
						"arch":  "sm120",
						"count": 2,
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := rsibox.NewClient(rsibox.WithBaseURL(srv.URL), rsibox.WithAPIKey("rsi_test_token_arch_123456"), rsibox.WithProject("default"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	offers, err := c.GetProjectOffers(context.Background(), "default")
	if err != nil {
		t.Fatalf("GetProjectOffers: %v", err)
	}
	if offers.Gpus.Available == nil || len(*offers.Gpus.Available) != 1 || (*offers.Gpus.Available)[0].Arch == nil || *(*offers.Gpus.Available)[0].Arch != "sm120" {
		t.Fatalf("unexpected GetProjectOffers available: %+v", offers.Gpus.Available)
	}
	if offers.AcceleratorArches == nil || len(*offers.AcceleratorArches) != 1 || (*offers.AcceleratorArches)[0].Class != gen.Cuda || (*offers.AcceleratorArches)[0].Arch != "sm120" {
		t.Fatalf("unexpected GetProjectOffers accelerator_arches: %+v", offers.AcceleratorArches)
	}

	box, err := c.CreateSandbox(context.Background(), gen.CreateSandboxRequest{
		Spec: &gen.SandboxSpecRequest{
			Accelerator: &gen.AcceleratorRequest{
				Class: rsibox.Ptr(gen.Cuda),
				Arch:  rsibox.Ptr("sm120"),
				Count: rsibox.Ptr(2),
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if gotCreate.Spec == nil || gotCreate.Spec.Accelerator == nil || gotCreate.Spec.Accelerator.Class == nil || *gotCreate.Spec.Accelerator.Class != gen.Cuda || gotCreate.Spec.Accelerator.Arch == nil || *gotCreate.Spec.Accelerator.Arch != "sm120" || gotCreate.Spec.Accelerator.Count == nil || *gotCreate.Spec.Accelerator.Count != 2 {
		t.Fatalf("unexpected create request accelerator: %+v", gotCreate.Spec)
	}
	if box.Spec.Accelerator == nil || box.Spec.Accelerator.Arch == nil || *box.Spec.Accelerator.Arch != "sm120" {
		t.Fatalf("unexpected response accelerator: %+v", box.Spec.Accelerator)
	}
}

func TestPackageSetSetEqualityAndRestoreOnOpenFailure(t *testing.T) {
	var netCalls []gen.SandboxNetworkRequest
	failFirstOpen := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/sb_pkg":
			_ = json.NewEncoder(w).Encode(sampleSandbox("sb_pkg", "running", gen.None, nil))
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_pkg/network":
			var req gen.SandboxNetworkRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			netCalls = append(netCalls, req)
			if failFirstOpen && len(netCalls) == 1 {
				// Simulate timeout/mismatch after gateway opened so defer MUST restore none.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandbox_id":    "sb_pkg",
					"network":       "gateway",
					"allowed_hosts": []string{"unexpected.example"},
				})
				return
			}
			// Return allowed_hosts in reversed order to verify order-insensitive set comparison.
			hosts := []string{}
			if req.AllowedHosts != nil {
				hosts = slices.Clone(*req.AllowedHosts)
				slices.Reverse(hosts)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandbox_id":    "sb_pkg",
				"network":       req.Network,
				"allowed_hosts": hosts,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/sb_pkg/exec":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"exec_id": "ex_pkg", "run_id": "run_pkg",
				"exec":            map[string]any{"exec_id": "ex_pkg", "run_id": "run_pkg", "sandbox_id": "sb_pkg", "state": "done", "exit_code": 0, "oom_killed": false},
				"stdout":          map[string]any{"segments": []any{}, "next_since": 0},
				"stderr":          map[string]any{"segments": []any{}, "next_since": 0},
				"output_complete": true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := rsibox.NewClient(rsibox.WithBaseURL(srv.URL), rsibox.WithAPIKey("rsi_test_go_token_123456"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Order-insensitive AllowedHosts succeeds.
	if _, err := c.PackageSet(t.Context(), "sb_pkg", "docker"); err != nil {
		t.Fatalf("PackageSet reversed hosts failed: %v", err)
	}
	if len(netCalls) != 2 || netCalls[0].Network != gen.Gateway || netCalls[1].Network != gen.None {
		t.Fatalf("unexpected network transitions: %+v", netCalls)
	}

	// 2. Failure during gateway open still restores network to none.
	netCalls = nil
	failFirstOpen = true
	if _, err := c.PackageSet(t.Context(), "sb_pkg", "docker"); err == nil {
		t.Fatal("expected error when open network response mismatches")
	}
	if len(netCalls) != 2 || netCalls[0].Network != gen.Gateway || netCalls[1].Network != gen.None {
		t.Fatalf("expected restore to none after failed open, got %+v", netCalls)
	}
}

func TestNonIdempotentPostsNeverAutoRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"service_busy","message":"busy"}`)
	}))
	defer srv.Close()

	c, err := rsibox.NewClient(rsibox.WithBaseURL(srv.URL), rsibox.WithAPIKey("rsi_test_go_token_123456"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.CreateGroup(t.Context(), rsibox.CreateGroupRequest{Name: "g"}); err == nil {
		t.Fatal("expected error")
	}
	if _, err := c.ImportDataset(t.Context(), gen.ImportDatasetRequest{Name: "d", SourceType: gen.DatasetSourceTypeURL, SourceUri: "https://example.com/a"}); err == nil {
		t.Fatal("expected error")
	}
	if _, err := c.CreateNodeEnrollTicket(t.Context(), gen.CreateNodeEnrollTicketRequest{Name: "n1"}); err == nil {
		t.Fatal("expected error")
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("non-idempotent POSTs retried: got %d requests, want 3", got)
	}
}

func TestOriginPathValidationAndDirectTicketGuards(t *testing.T) {
	for _, bad := range []string{"https://:443", "https://example.com:0", "https://example.com:99999"} {
		if _, err := rsibox.ResolveOrigin(bad); err == nil {
			t.Fatalf("ResolveOrigin(%q) succeeded, want error", bad)
		}
	}

	var legacyUploads atomic.Int32
	var ticketBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files/direct-transfer"):
			_, _ = io.WriteString(w, ticketBody)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files"):
			legacyUploads.Add(1)
			part, _, _ := r.FormFile("file")
			data, _ := io.ReadAll(part)
			_ = part.Close()
			sum := sha256.Sum256(data)
			_ = json.NewEncoder(w).Encode(gen.FilePutResponse{Size: int64(len(data)), Sha256: hex.EncodeToString(sum[:])})
		default:
			w.Header().Set("Retry-After", "NaN")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"busy","detail":"retry nan"}}`)
		}
	}))
	defer srv.Close()

	c, err := rsibox.NewClient(rsibox.WithBaseURL(srv.URL), rsibox.WithAPIKey("rsi_test_go_token_123456"))
	if err != nil {
		t.Fatal(err)
	}

	for _, badID := range []string{"", ".", "..", "sb\x001", "sb\n1"} {
		if _, err := c.GetSandbox(t.Context(), badID); err == nil {
			t.Fatalf("GetSandbox(%q) succeeded, want validation error", badID)
		}
		if _, err := c.GetExec(t.Context(), badID, 0); err == nil {
			t.Fatalf("GetExec(%q) succeeded, want validation error", badID)
		}
		if _, err := c.GetGroup(t.Context(), badID); err == nil {
			t.Fatalf("GetGroup(%q) succeeded, want validation error", badID)
		}
		if _, err := c.GetDataset(t.Context(), badID); err == nil {
			t.Fatalf("GetDataset(%q) succeeded, want validation error", badID)
		}
	}

	// Retry-After: NaN must not be considered retryable or overflow.
	_, err = c.GetSandbox(t.Context(), "sb_nan")
	var apiErr *rsibox.APIError
	if !errors.As(err, &apiErr) || apiErr.HasRetryAfter || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable NaN Retry-After, got %+v", apiErr)
	}

	// Expired direct-transfer ticket and max_bytes smaller than upload size fall back to /files.
	payload := bytes.Repeat([]byte("z"), 64<<10)
	for _, tc := range []string{
		`{"available":true,"url":"` + srv.URL + `/direct","method":"PUT","token":"tok1","expires_at":"2000-01-01T00:00:00Z"}`,
		`{"available":true,"url":"` + srv.URL + `/direct","method":"PUT","token":"tok1","max_bytes":1024}`,
		`{"available":true,"url":"https://:443/direct","method":"PUT","token":"tok1"}`,
	} {
		ticketBody = tc
		if _, err := c.UploadFile(t.Context(), "sb_guard", "tmp/f.bin", bytes.NewReader(payload)); err != nil {
			t.Fatalf("UploadFile fallback failed for %s: %v", tc, err)
		}
	}
	if legacyUploads.Load() != 3 {
		t.Fatalf("expected 3 fallbacks to /files, got %d", legacyUploads.Load())
	}
}
