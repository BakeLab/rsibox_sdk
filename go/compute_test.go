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

	rsibox "github.com/BakeLab/inf_rsibox_sdk/go"
	"github.com/BakeLab/inf_rsibox_sdk/go/gen"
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
	for _, status := range []int{400, 422} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			c := scriptedClient(t,
				exchange{wait, status, "{}"},
				exchange{"GET /compute/v1/sandboxes/sb", 200, `{"state":"queued"}`},
				exchange{"GET /compute/v1/sandboxes/sb/wait?wait_s=25&while_state=queued", 200, `{"state":"creating"}`},
				exchange{"GET /compute/v1/sandboxes/sb/wait?wait_s=25&while_state=creating", 200, `{"state":"failed","state_reason":"capacity"}`})
			if _, err := c.WaitUntilRunning(t.Context(), "sb"); err == nil || !strings.Contains(err.Error(), "capacity") {
				t.Fatalf("unexpected failure: %v", err)
			}
		})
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
			_, _ = io.WriteString(w, `{"available":false}`)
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
