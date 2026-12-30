package rsibox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVolumeOperationsAndPublicBoundary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			if body["name"] != "checkpoints" || body["size_gib"] != float64(100) || body["project"] != "research" {
				t.Fatalf("unexpected create body: %#v", body)
			}
			if _, leaked := body["pool_id"]; leaked {
				t.Fatalf("unexpected pool_id in create request: %#v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"vol_0123456789abcdef0123","name":"checkpoints","size_gib":100,"region":"us-west","state":"ready","created_ms":1700000000000,"attachments":[],"bb_volume_id":"internal","pool_id":"zfs-main","fsid":"fsid-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes":
			if r.URL.Query().Get("project") != "research" {
				t.Fatalf("expected project=research, got %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"vol_0123456789abcdef0123","name":"checkpoints","size_gib":100,"region":"us-west","state":"ready","created_ms":1700000000000,"attachments":[{"mount_path":"/workspace","read_only":false,"attached_ms":1700000005000,"node_id":"host-1"}]}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			_, _ = w.Write([]byte(`{"id":"vol_0123456789abcdef0123","name":"checkpoints","size_gib":100,"region":"us-west","state":"ready","created_ms":1700000000000}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			if r.URL.Query().Get("project") != "research" {
				t.Fatalf("expected project=research, got %q", r.URL.RawQuery)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode resize body: %v", err)
			}
			if body["size_gib"] != float64(200) || body["project"] != "research" {
				t.Fatalf("unexpected resize body: %#v", body)
			}
			_, _ = w.Write([]byte(`{"id":"vol_0123456789abcdef0123","name":"checkpoints","size_gib":200,"region":"us-west","state":"ready","generation":2,"created_ms":1700000000000,"updated_ms":1700001000000}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/volumes/vol_shrink_err":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"volume cannot be shrunk"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			_, _ = w.Write([]byte(`{"ok":true,"id":"vol_0123456789abcdef0123","released_ms":1700003600000}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	c, err := NewClient(WithBaseURL(srv.URL), WithAPIKey("rsi_test"), WithProject("research"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	vol, err := c.CreateVolume(ctx, CreateVolumeRequest{Name: "checkpoints", SizeGiB: 100})
	if err != nil || vol.ID != "vol_0123456789abcdef0123" || vol.SizeGiB != 100 {
		t.Fatalf("CreateVolume = %+v, %v", vol, err)
	}
	raw, _ := json.Marshal(vol)
	for _, forbidden := range []string{"bb_volume_id", "pool_id", "fsid", "node_id", "sandbox_id"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("Volume JSON leaked %q: %s", forbidden, raw)
		}
	}

	listed, err := c.ListVolumes(ctx, "")
	if err != nil || len(listed.Items) != 1 || len(listed.Items[0].Attachments) != 1 || listed.Items[0].Attachments[0].MountPath != "/workspace" {
		t.Fatalf("ListVolumes = %+v, %v", listed, err)
	}
	if got, err := c.GetVolume(ctx, vol.ID, ""); err != nil || got.ID != vol.ID {
		t.Fatalf("GetVolume = %+v, %v", got, err)
	}
	if resized, err := c.ResizeVolume(ctx, vol.ID, ResizeVolumeRequest{SizeGiB: 200}); err != nil || resized.SizeGiB != 200 || resized.Generation != 2 {
		t.Fatalf("ResizeVolume = %+v, %v", resized, err)
	}
	if _, err := c.ResizeVolume(ctx, "", ResizeVolumeRequest{SizeGiB: 200}); err == nil {
		t.Fatal("expected invalid volume_id error on ResizeVolume")
	}
	for _, badSize := range []int{0, -10} {
		if _, err := c.ResizeVolume(ctx, vol.ID, ResizeVolumeRequest{SizeGiB: badSize}); err == nil {
			t.Fatalf("expected invalid size_gib error for %d", badSize)
		}
	}
	if _, err := c.ResizeVolume(ctx, "vol_shrink_err", ResizeVolumeRequest{SizeGiB: 50}); err == nil {
		t.Fatal("expected API error on shrink")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("expected 400 APIError, got %T %v", err, err)
		}
	}
	if del, err := c.DeleteVolume(ctx, vol.ID, ""); err != nil || !del.OK {
		t.Fatalf("DeleteVolume = %+v, %v", del, err)
	}
	if _, err := c.GetVolume(ctx, "", ""); err == nil {
		t.Fatal("expected invalid volume_id error")
	}
}
