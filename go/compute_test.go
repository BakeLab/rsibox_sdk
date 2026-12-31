package rsibox_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

func computeClient(t *testing.T, handler http.HandlerFunc) *rsibox.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Breadboard-Project") != "team" {
			t.Error("missing compute project header")
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := rsibox.NewClient(rsibox.WithBaseURL(server.URL),
		rsibox.WithAPIKey("rsi_test_go_token_123456"), rsibox.WithProject("team"))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type exchange struct {
	request string
	status  int
	body    string
}

// Assert the exact number and order of network round trips, including query parameters.
func scriptedClient(t *testing.T, exchanges ...exchange) *rsibox.Client {
	t.Helper()
	var count atomic.Int32
	t.Cleanup(func() {
		if int(count.Load()) != len(exchanges) {
			t.Errorf("got %d requests, want %d", count.Load(), len(exchanges))
		}
	})
	return computeClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := int(count.Add(1)) - 1
		request := r.Method + " " + r.URL.RequestURI()
		if n >= len(exchanges) || request != exchanges[n].request {
			t.Errorf("unexpected request %d: %s", n, request)
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(exchanges[n].status)
		_, _ = io.WriteString(w, exchanges[n].body)
	})
}

func TestWaitUntilRunning(t *testing.T) {
	const wait = "GET /compute/v1/sandboxes/sb/wait?until_state=running&wait_s=25"
	c := scriptedClient(t, exchange{wait, 200, `{"state":"running"}`})
	if box, err := c.WaitUntilRunning(t.Context(), "sb"); err != nil || box.State != "running" {
		t.Fatalf("wait = %+v, %v", box, err)
	}
	c = scriptedClient(t, exchange{wait, 200, `{"state":"failed","state_reason":"capacity"}`})
	if _, err := c.WaitUntilRunning(t.Context(), "sb"); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("unexpected failure: %v", err)
	}
	c = scriptedClient(t, exchange{wait, 403, "{}"})
	if _, err := c.WaitUntilRunning(t.Context(), "sb"); err == nil {
		t.Fatal("expected wait failure")
	}
	c = scriptedClient(t, exchange{wait, 200, "{}"})
	if _, err := c.WaitUntilRunning(t.Context(), "sb"); err == nil {
		t.Fatal("expected missing state failure")
	}
}

const (
	submit       = "POST /compute/v1/sandboxes/sb/exec"
	inlineSubmit = submit + "?wait_s=25"
	ids          = `"exec_id":"ex","run_id":"run"`
	done         = `{` + ids + `,"sandbox_id":"sb","state":"done","exit_code":0,"oom_killed":false}`
	streams      = `"stdout":{"segments":[{"data":"first"}],"next_since":1},"stderr":{"segments":[{"data":"warn"}],"next_since":3}`
	inlinePage   = `{` + ids + `,"exec":` + done + `,` + streams + `,"output_complete":true}`
)

func TestRunCommandOutput(t *testing.T) {
	req := gen.ExecSandboxRequest{Cmd: []string{"cmd"}}
	c := scriptedClient(t, exchange{inlineSubmit, 200, inlinePage})
	if result, err := c.RunCommand(t.Context(), "sb", req); err != nil || result.Stdout != "first" || result.Stderr != "warn" {
		t.Fatalf("inline result = %+v, %v", result, err)
	}

	c = scriptedClient(t,
		exchange{inlineSubmit, 200, `{` + ids + `,"exec":{` + ids + `,"sandbox_id":"sb","state":"pending"},` + streams + `,"output_complete":false}`},
		exchange{"GET /compute/v1/execs/ex/output?stderr_since=3&stdout_since=1&wait_s=25", 200, `{"exec":` + done + `,"stdout":{"segments":[{"data":"last"}],"next_since":2},"stderr":{"segments":[],"next_since":3},"output_complete":true}`})
	if result, err := c.RunCommand(t.Context(), "sb", req); err != nil || result.Stdout != "firstlast" || result.Stderr != "warn" {
		t.Fatalf("continued result = %+v, %v", result, err)
	}

	var out bytes.Buffer
	c = scriptedClient(t, exchange{submit, 200, `{` + ids + `}`},
		exchange{"GET /compute/v1/execs/ex/output?stderr_since=0&stdout_since=0&wait_s=25", 200, `{"exec":` + done + `,` + streams + `,"output_complete":true}`})
	if _, err := c.RunCommand(t.Context(), "sb", req, rsibox.WithStdout(&out)); err != nil || out.String() != "first" {
		t.Fatalf("streamed result = %q, %v", out.String(), err)
	}

	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := scriptedClient(t).RunCommand(expired, "sb", req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired context = %v, want DeadlineExceeded", err)
	}
}

func TestRunCommandRejectsBadInlinePages(t *testing.T) {
	for name, body := range map[string]string{
		"missing IDs": `{}`,
		"partial":     `{` + ids + `,"output_complete":true}`,
		"sandbox":     strings.Replace(inlinePage, `"sb"`, `"other"`, 1),
		"exec":        strings.Replace(inlinePage, `"ex"`, `"other"`, 1),
		"run":         strings.Replace(inlinePage, `"run"`, `"other"`, 1),
		"unknown":     strings.Replace(inlinePage, `"done"`, `"unknown"`, 1),
		"pending":     strings.Replace(inlinePage, `"done"`, `"pending"`, 1),
		"cursor":      strings.Replace(inlinePage, `"next_since":1`, `"next_since":0`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			c := scriptedClient(t, exchange{inlineSubmit, 200, body})
			if _, err := c.RunCommand(t.Context(), "sb", gen.ExecSandboxRequest{Cmd: []string{"cmd"}}); err == nil {
				t.Fatal("unexpected success")
			}
		})
	}
	c := scriptedClient(t, exchange{inlineSubmit, 400, `{"error":"unknown wait_s"}`})
	_, err := c.RunCommand(t.Context(), "sb", gen.ExecSandboxRequest{Cmd: []string{"cmd"}}, rsibox.WithRunIdempotencyKey("once"))
	var apiErr *rsibox.APIError
	if !errors.As(err, &apiErr) || apiErr.IdempotencyKey != "once" || apiErr.Status != 400 {
		t.Fatalf("unexpected exec error: %v", err)
	}
}

func TestQuiesceSandbox(t *testing.T) {
	for _, key := range []string{"", "verify-1"} {
		var keys []string
		var mu sync.Mutex
		c := computeClient(t, func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			if err != nil || len(data) != 0 || r.Method != "POST" || r.URL.RequestURI() != "/compute/v1/sandboxes/sb%2F1/quiesce" {
				t.Errorf("invalid quiesce request %s %s body=%q err=%v", r.Method, r.URL, data, err)
			}
			mu.Lock()
			defer mu.Unlock()
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			if len(keys) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(503)
				return
			}
			_, _ = io.WriteString(w, strings.NewReplacer(`"sb"`, `"sb/1"`, "false", "null").Replace(done))
		})
		var opts []rsibox.KeyedOption
		if key != "" {
			opts = append(opts, rsibox.WithIdempotencyKey(key))
		}
		if result, err := c.QuiesceSandbox(t.Context(), "sb/1", opts...); err != nil || result.ExecId != "ex" || result.OomKilled != nil {
			t.Fatalf("quiesce = %+v, %v", result, err)
		}
		mu.Lock()
		if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] || (key != "" && keys[0] != key) {
			t.Errorf("unexpected quiesce keys %v", keys)
		}
		mu.Unlock()
	}
}

func TestQuiesceRejectsUnconfirmedResult(t *testing.T) {
	if _, err := scriptedClient(t).QuiesceSandbox(t.Context(), "sb", rsibox.WithIdempotencyKey("")); err == nil {
		t.Fatal("accepted explicit empty key")
	}
	for name, body := range map[string]string{
		"oom":           strings.Replace(done, "false", "true", 1),
		"missing oom":   strings.Replace(done, `,"oom_killed":false`, "", 1),
		"wrong sandbox": strings.Replace(done, `"sb"`, `"other"`, 1),
		"missing ID":    strings.Replace(done, `"ex"`, `""`, 1),
		"failed":        strings.Replace(done, "done", "failed", 1),
		"pending":       strings.Replace(done, "done", "pending", 1),
		"exit":          strings.Replace(done, ":0", ":1", 1),
		"null exit":     strings.Replace(done, ":0", ":null", 1),
	} {
		t.Run(name, func(t *testing.T) {
			c := scriptedClient(t, exchange{"POST /compute/v1/sandboxes/sb/quiesce", 200, body})
			_, err := c.QuiesceSandbox(t.Context(), "sb", rsibox.WithIdempotencyKey("retry"))
			var qErr *rsibox.QuiesceError
			if !errors.As(err, &qErr) || qErr.IdempotencyKey != "retry" || !strings.Contains(err.Error(), "retry") {
				t.Fatalf("expected unconfirmed quiesce error with retry key, got %v", err)
			}
		})
	}
	c := scriptedClient(t, exchange{"POST /compute/v1/sandboxes/sb/quiesce", 502, `{"error":{"code":"bad_gateway","detail":"down"}}`})
	_, err := c.QuiesceSandbox(t.Context(), "sb", rsibox.WithIdempotencyKey("retry-http"))
	var qErr *rsibox.QuiesceError
	var apiErr *rsibox.APIError
	if !errors.As(err, &qErr) || qErr.IdempotencyKey != "retry-http" || !errors.As(err, &apiErr) || apiErr.Status != 502 {
		t.Fatalf("expected wrapped QuiesceError + 502 APIError, got %v", err)
	}
}

func TestConcurrentDirectTransferCache(t *testing.T) {
	var tickets atomic.Int32
	c := computeClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stop") {
			_, _ = io.WriteString(w, `{"sandbox_id":"sb0","state":"terminating"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/direct-transfer") {
			tickets.Add(1)
			_, _ = io.WriteString(w, `{"available":false,"reason":"node_no_direct_file"}`)
			return
		}
		part, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer part.Close()
		data, err := io.ReadAll(part)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(gen.FilePutResponse{Size: int64(len(data)), Sha256: fmt.Sprintf("%x", sha256.Sum256(data))})
	})
	data := make([]byte, 64<<10)
	for range 2 {
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := c.UploadFile(t.Context(), fmt.Sprintf("sb%d", i), "file", bytes.NewReader(data)); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if tickets.Load() != 12 {
			t.Fatalf("got %d direct transfer probes, want 12", tickets.Load())
		}
	}
	if _, err := c.StopSandbox(t.Context(), "sb0"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UploadFile(t.Context(), "sb0", "file", bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if tickets.Load() != 13 {
		t.Fatalf("expected StopSandbox to evict cache entry; got %d probes, want 13", tickets.Load())
	}
}

func TestQuiesceContractMatrix(t *testing.T) {
	// Idempotent replay across 503 Retry-After: 0 with identical key and oom_killed=null.
	var replayKeys []string
	var mu sync.Mutex
	replayClient := computeClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		replayKeys = append(replayKeys, r.Header.Get("Idempotency-Key"))
		if len(replayKeys) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"service_busy","detail":"retry"}}`)
			return
		}
		_, _ = io.WriteString(w, strings.Replace(done, `"oom_killed":false`, `"oom_killed":null`, 1))
	})
	res, err := replayClient.QuiesceSandbox(t.Context(), "sb", rsibox.WithIdempotencyKey("replay-1"))
	if err != nil || res.OomKilled != nil {
		t.Fatalf("idempotent replay with null oom_killed: %+v, %v", res, err)
	}
	if len(replayKeys) != 2 || replayKeys[0] != "replay-1" || replayKeys[1] != "replay-1" {
		t.Fatalf("unexpected replay keys: %v", replayKeys)
	}

	// oom_killed=false succeeds.
	okClient := scriptedClient(t, exchange{"POST /compute/v1/sandboxes/sb/quiesce", 200, done})
	if res, err := okClient.QuiesceSandbox(t.Context(), "sb", rsibox.WithIdempotencyKey("ok-false")); err != nil || res.OomKilled == nil || *res.OomKilled {
		t.Fatalf("oom_killed=false: %+v, %v", res, err)
	}

	// oom_killed=true, non-boolean ("true", 0), and missing must all be rejected.
	for name, body := range map[string]string{
		"oom_true":    strings.Replace(done, `"oom_killed":false`, `"oom_killed":true`, 1),
		"oom_string":  strings.Replace(done, `"oom_killed":false`, `"oom_killed":"true"`, 1),
		"oom_number":  strings.Replace(done, `"oom_killed":false`, `"oom_killed":0`, 1),
		"oom_missing": strings.Replace(done, `,"oom_killed":false`, "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			c := scriptedClient(t, exchange{"POST /compute/v1/sandboxes/sb/quiesce", 200, body})
			_, err := c.QuiesceSandbox(t.Context(), "sb", rsibox.WithIdempotencyKey("rej-"+name))
			var qErr *rsibox.QuiesceError
			if !errors.As(err, &qErr) || qErr.IdempotencyKey != "rej-"+name {
				t.Fatalf("expected QuiesceError with key %q, got %v", "rej-"+name, err)
			}
		})
	}
}

func TestDirectTransferTransientUnavailabilityNotCached(t *testing.T) {
	const putToken = "go_direct_put_ticket_transient"
	var nodeUploads atomic.Int32
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/direct-file" || r.Header.Get("Authorization") != "Bearer "+putToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		nodeUploads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(gen.FilePutResponse{
			Size:   int64(len(body)),
			Sha256: fmt.Sprintf("%x", sha256.Sum256(body)),
		})
	}))
	t.Cleanup(nodeSrv.Close)

	var mu sync.Mutex
	ticketReplies := map[string][]string{}
	ticketProbes := map[string]int{}
	cpUploads := map[string]int{}

	c := computeClient(t, func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 5 || parts[0] != "compute" || parts[1] != "v1" || parts[2] != "sandboxes" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sid := parts[3]
		tail := "/" + strings.Join(parts[4:], "/")
		switch {
		case r.Method == http.MethodPost && tail == "/files/direct-transfer":
			mu.Lock()
			ticketProbes[sid]++
			var reply string
			if q := ticketReplies[sid]; len(q) > 0 {
				reply = q[0]
				ticketReplies[sid] = q[1:]
			}
			mu.Unlock()
			if reply != "" {
				_, _ = io.WriteString(w, reply)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available": true,
				"url":       nodeSrv.URL + "/v1/direct-file",
				"method":    "PUT",
				"token":     putToken,
				"max_bytes": 1073741824,
			})
		case r.Method == http.MethodPost && tail == "/files":
			mu.Lock()
			cpUploads[sid]++
			mu.Unlock()
			part, _, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer part.Close()
			data, err := io.ReadAll(part)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(gen.FilePutResponse{
				Size:   int64(len(data)),
				Sha256: fmt.Sprintf("%x", sha256.Sum256(data)),
			})
		case r.Method == http.MethodGet && tail == "/wait":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": sid, "state": "running"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	payload := bytes.Repeat([]byte("t"), 64<<10)

	transientCases := []struct {
		sid   string
		reply string
	}{
		{"sb_offline", `{"available":false,"reason":"node_offline"}`},
		{"sb_creds", `{"available":false,"reason":"node_credentials_unavailable"}`},
		{"sb_empty_reason", `{"available":false,"reason":""}`},
		{"sb_unknown_reason", `{"available":false,"reason":"temporary_backend_error"}`},
		{"sb_missing_avail", `{}`},
		{"sb_null_avail", `{"available":null}`},
	}
	for _, tc := range transientCases {
		t.Run(tc.sid, func(t *testing.T) {
			mu.Lock()
			ticketReplies[tc.sid] = []string{tc.reply}
			mu.Unlock()
			beforeNode := nodeUploads.Load()

			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/a.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("first upload failed: %v", err)
			}
			if nodeUploads.Load() != beforeNode {
				t.Fatalf("first upload unexpectedly hit direct node")
			}

			// After node recovers, second upload MUST retry direct transfer and hit direct node.
			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/b.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("second upload failed: %v", err)
			}
			mu.Lock()
			probes := ticketProbes[tc.sid]
			cp := cpUploads[tc.sid]
			mu.Unlock()
			if probes != 2 || cp != 1 || nodeUploads.Load() != beforeNode+1 {
				t.Fatalf("%s did not recover direct transfer: probes=%d cp=%d nodeDelta=%d",
					tc.sid, probes, cp, nodeUploads.Load()-beforeNode)
			}
		})
	}

	// Capability reasons ARE cached across transfers and invalidated on recovery wait.
	capCases := []struct {
		sid          string
		reason       string
		useWaitUntil bool
	}{
		{"sb_no_direct", "node_no_direct_file", true},
		{"sb_bad_domain", "invalid_tunnel_domain", false},
	}
	for _, tc := range capCases {
		t.Run(tc.sid, func(t *testing.T) {
			mu.Lock()
			ticketReplies[tc.sid] = []string{fmt.Sprintf(`{"available":false,"reason":%q}`, tc.reason)}
			mu.Unlock()
			beforeNode := nodeUploads.Load()

			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/c1.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("upload 1 failed: %v", err)
			}
			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/c2.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("upload 2 failed: %v", err)
			}
			mu.Lock()
			probes := ticketProbes[tc.sid]
			cp := cpUploads[tc.sid]
			mu.Unlock()
			if probes != 1 || cp != 2 || nodeUploads.Load() != beforeNode {
				t.Fatalf("%s capability reason was not cached: probes=%d cp=%d nodeDelta=%d",
					tc.sid, probes, cp, nodeUploads.Load()-beforeNode)
			}

			if tc.useWaitUntil {
				if _, err := c.WaitUntilRunning(t.Context(), tc.sid); err != nil {
					t.Fatalf("WaitUntilRunning: %v", err)
				}
			} else {
				if _, err := c.WaitSandbox(t.Context(), tc.sid, "starting", 5); err != nil {
					t.Fatalf("WaitSandbox: %v", err)
				}
			}

			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/c3.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("upload 3 after recovery failed: %v", err)
			}
			mu.Lock()
			probes = ticketProbes[tc.sid]
			cp = cpUploads[tc.sid]
			mu.Unlock()
			if probes != 2 || cp != 2 || nodeUploads.Load() != beforeNode+1 {
				t.Fatalf("%s cache was not invalidated by recovery wait: probes=%d cp=%d nodeDelta=%d",
					tc.sid, probes, cp, nodeUploads.Load()-beforeNode)
			}
		})
	}
}

func TestExtendSandbox(t *testing.T) {
	const expectedExp int64 = 1770000000000
	const newExp int64 = 1770007200000

	for _, tc := range []struct {
		name string
		key  string
		exp  *int64
	}{
		{name: "auto_key_without_expected", key: "", exp: nil},
		{name: "explicit_key_with_expected", key: "extend-1", exp: rsibox.Ptr(expectedExp)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keys []string
			var bodies []map[string]any
			var mu sync.Mutex
			c := computeClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.RequestURI() != "/compute/v1/sandboxes/sb%2F1/extend" {
					t.Errorf("unexpected extend request %s %s", r.Method, r.URL.RequestURI())
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode extend body: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				keys = append(keys, r.Header.Get("Idempotency-Key"))
				bodies = append(bodies, body)
				if len(keys) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = fmt.Fprintf(w, `{"id":"sb/1","name":"my-box","state":"running","spec":{"life":"4h","expires_ms":%d}}`, newExp)
			})

			req := rsibox.ExtendSandboxRequest{
				Duration:          "2h",
				ExpectedExpiresMs: tc.exp,
			}
			var opts []rsibox.KeyedOption
			if tc.key != "" {
				opts = append(opts, rsibox.WithIdempotencyKey(tc.key))
			}

			box, err := c.ExtendSandbox(t.Context(), "sb/1", req, opts...)
			if err != nil {
				t.Fatalf("ExtendSandbox: %v", err)
			}
			if box.Id != "sb/1" || box.Name != "my-box" || box.State != "running" {
				t.Fatalf("unexpected sandbox: %+v", box)
			}
			if box.Spec.Life == nil || *box.Spec.Life != "4h" {
				t.Fatalf("unexpected life: %v", box.Spec.Life)
			}
			if box.Spec.ExpiresMs == nil || *box.Spec.ExpiresMs != newExp {
				t.Fatalf("unexpected expires_ms: %v", box.Spec.ExpiresMs)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] || (tc.key != "" && keys[0] != tc.key) {
				t.Fatalf("unexpected idempotency keys: %v", keys)
			}
			for i, b := range bodies {
				if b["duration"] != "2h" {
					t.Fatalf("attempt %d duration = %v, want 2h", i, b["duration"])
				}
				if tc.exp == nil {
					if _, ok := b["expected_expires_ms"]; ok {
						t.Fatalf("attempt %d unexpectedly sent expected_expires_ms: %v", i, b)
					}
				} else if got, ok := b["expected_expires_ms"].(float64); !ok || int64(got) != expectedExp {
					t.Fatalf("attempt %d expected_expires_ms = %v, want %d", i, b["expected_expires_ms"], expectedExp)
				}
			}
		})
	}

	// Validation errors fail client-side without hitting the server.
	c := scriptedClient(t)
	if _, err := c.ExtendSandbox(t.Context(), "..", rsibox.ExtendSandboxRequest{Duration: "1h"}); err == nil {
		t.Fatal("accepted invalid sandbox_id")
	}
	if _, err := c.ExtendSandbox(t.Context(), "sb_1", rsibox.ExtendSandboxRequest{Duration: "   "}); err == nil {
		t.Fatal("accepted empty duration")
	}
	if _, err := c.ExtendSandbox(t.Context(), "sb_1", rsibox.ExtendSandboxRequest{Duration: "1h", ExpectedExpiresMs: rsibox.Ptr(int64(0))}); err == nil {
		t.Fatal("accepted non-positive expected_expires_ms")
	}
	if _, err := c.ExtendSandbox(t.Context(), "sb_1", rsibox.ExtendSandboxRequest{Duration: "1h"}, rsibox.WithIdempotencyKey("")); err == nil {
		t.Fatal("accepted explicit empty idempotency key")
	}
}
