package rsibox

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BakeLab/inf_rsibox_sdk/go/gen"
)

func TestDirectTransferCapabilityCacheTTLExpires(t *testing.T) {
	const putToken = "go_direct_put_ticket_ttl"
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

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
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
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gwSrv.Close)

	c, err := NewClient(
		WithBaseURL(gwSrv.URL),
		WithAPIKey("rsi_test_go_token_123456"),
		WithProject("team-ttl"),
	)
	if err != nil {
		t.Fatal(err)
	}

	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.direct.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	payload := bytes.Repeat([]byte("x"), 64<<10)
	for _, tc := range []struct {
		sid    string
		reason string
	}{
		{"sb_ttl_no_direct", "node_no_direct_file"},
		{"sb_ttl_bad_domain", "invalid_tunnel_domain"},
	} {
		t.Run(tc.sid, func(t *testing.T) {
			mu.Lock()
			ticketReplies[tc.sid] = []string{fmt.Sprintf(`{"available":false,"reason":%q}`, tc.reason)}
			mu.Unlock()
			beforeNode := nodeUploads.Load()

			// Cached at t=0.
			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/1.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("upload 1: %v", err)
			}
			// Still cached at t+59s.
			advance(59 * time.Second)
			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/2.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("upload 2: %v", err)
			}
			mu.Lock()
			probes := ticketProbes[tc.sid]
			cp := cpUploads[tc.sid]
			mu.Unlock()
			if probes != 1 || cp != 2 || nodeUploads.Load() != beforeNode {
				t.Fatalf("expected cache hit before TTL expiry: probes=%d cp=%d nodeDelta=%d",
					probes, cp, nodeUploads.Load()-beforeNode)
			}

			// Expired at t+60s -> re-probes and uploads directly to node.
			advance(time.Second)
			if _, err := c.UploadFile(t.Context(), tc.sid, "tmp/3.bin", bytes.NewReader(payload)); err != nil {
				t.Fatalf("upload 3 after TTL expiry: %v", err)
			}
			mu.Lock()
			probes = ticketProbes[tc.sid]
			cp = cpUploads[tc.sid]
			mu.Unlock()
			if probes != 2 || cp != 2 || nodeUploads.Load() != beforeNode+1 {
				t.Fatalf("expected direct transfer after TTL expiry: probes=%d cp=%d nodeDelta=%d",
					probes, cp, nodeUploads.Load()-beforeNode)
			}
		})
	}
}
