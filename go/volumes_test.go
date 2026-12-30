package rsibox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVolumesClientMethods(t *testing.T) {
	var lastCreateBody map[string]any
	var lastListProject, lastGetProject, lastDeleteProject string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes":
			if err := json.NewDecoder(r.Body).Decode(&lastCreateBody); err != nil {
				t.Errorf("decode create volume body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{
				"id": "vol_0123456789abcdef0123",
				"bb_volume_id": "vol_InternalBBID00000001",
				"name": "checkpoints",
				"size_gib": 100,
				"region": "us-east",
				"pool_id": "zfs-internal-pool",
				"fsid": "fsid-internal-1",
				"read_only": false,
				"state": "ready",
				"generation": 1,
				"created_ms": 1700000000000,
				"updated_ms": 1700000001000,
				"attachments": []
			}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes":
			lastListProject = r.URL.Query().Get("project")
			_, _ = io.WriteString(w, `{
				"items": [
					{
						"id": "vol_0123456789abcdef0123",
						"bb_volume_id": "vol_InternalBBID00000001",
						"name": "checkpoints",
						"size_gib": 100,
						"region": "us-east",
						"pool_id": "zfs-internal-pool",
						"fsid": "fsid-internal-1",
						"read_only": false,
						"state": "ready",
						"created_ms": 1700000000000
					}
				]
			}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			lastGetProject = r.URL.Query().Get("project")
			_, _ = io.WriteString(w, `{
				"id": "vol_0123456789abcdef0123",
				"bb_volume_id": "vol_InternalBBID00000001",
				"name": "checkpoints",
				"size_gib": 100,
				"region": "us-east",
				"pool_id": "zfs-internal-pool",
				"fsid": "fsid-internal-1",
				"read_only": false,
				"state": "ready",
				"generation": 2,
				"created_ms": 1700000000000,
				"updated_ms": 1700000002000,
				"attachments": [
					{
						"volume_id": "vol_0123456789abcdef0123",
						"sandbox_id": "sbx_01",
						"mount_path": "/workspace",
						"read_only": false,
						"node_id": "internal-host-01",
						"generation": 2,
						"attached_ms": 1700000002000
					}
				]
			}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			lastDeleteProject = r.URL.Query().Get("project")
			_, _ = io.WriteString(w, `{"ok":true,"id":"vol_0123456789abcdef0123","released_ms":1700000005000}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(
		WithBaseURL(srv.URL),
		WithAPIKey("rsi_test_token_0123456789"),
		WithProject("research"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	vol, err := c.CreateVolume(ctx, CreateVolumeRequest{
		Name:    "checkpoints",
		SizeGiB: 100,
		Region:  "us-east",
	})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if vol.ID != "vol_0123456789abcdef0123" || vol.SizeGiB != 100 || vol.State != "ready" {
		t.Fatalf("unexpected volume: %+v", vol)
	}
	if lastCreateBody["project"] != "research" || lastCreateBody["name"] != "checkpoints" {
		t.Fatalf("unexpected create body: %+v", lastCreateBody)
	}
	if _, hasPool := lastCreateBody["pool_id"]; hasPool {
		t.Fatalf("create body must not include pool_id: %+v", lastCreateBody)
	}

	// Ensure re-marshaling Volume never leaks internal topology fields.
	raw, err := json.Marshal(vol)
	if err != nil {
		t.Fatalf("marshal volume: %v", err)
	}
	for _, forbidden := range []string{"pool_id", "fsid", "bb_volume_id", "node_id", "zfs-internal-pool"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("marshaled volume leaked %q: %s", forbidden, string(raw))
		}
	}

	list, err := c.ListVolumes(ctx, "")
	if err != nil {
		t.Fatalf("ListVolumes: %v", err)
	}
	if lastListProject != "research" || len(list.Items) != 1 {
		t.Fatalf("unexpected list result: project=%q items=%+v", lastListProject, list.Items)
	}

	got, err := c.GetVolume(ctx, "vol_0123456789abcdef0123", "other-proj")
	if err != nil {
		t.Fatalf("GetVolume: %v", err)
	}
	if lastGetProject != "other-proj" || len(got.Attachments) != 1 || got.Attachments[0].SandboxID != "sbx_01" {
		t.Fatalf("unexpected get result: project=%q vol=%+v", lastGetProject, got)
	}
	gotRaw, _ := json.Marshal(got)
	if strings.Contains(string(gotRaw), "node_id") || strings.Contains(string(gotRaw), "internal-host-01") {
		t.Fatalf("marshaled volume attachment leaked node_id: %s", string(gotRaw))
	}

	del, err := c.DeleteVolume(ctx, "vol_0123456789abcdef0123", "")
	if err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}
	if lastDeleteProject != "research" || !del.OK || del.ID != "vol_0123456789abcdef0123" {
		t.Fatalf("unexpected delete result: project=%q del=%+v", lastDeleteProject, del)
	}

	if _, err := c.GetVolume(ctx, "..", ""); err == nil {
		t.Fatal("expected invalid volume_id error on GetVolume")
	}
	if _, err := c.DeleteVolume(ctx, "", ""); err == nil {
		t.Fatal("expected invalid volume_id error on DeleteVolume")
	}
}
