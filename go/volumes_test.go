package rsibox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func TestVolumeProjectDriveAndFileOperations(t *testing.T) {
	type uploadChunk struct {
		path   string
		offset int64
		data   []byte
	}
	var (
		chunks         []uploadChunk
		gotMkdirPath   string
		gotRename      [2]string
		gotDeleteCalls []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("project") != "research" {
			t.Fatalf("expected project=research on %s %s, got %q", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes":
			w.Header().Set("Content-Type", "application/json")
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create body: %v", err)
			}
			if body["kind"] != "project_drive" || body["name"] != "project-drive" || body["size_gib"] != float64(200) {
				t.Fatalf("unexpected project_drive create body: %#v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"vol_drive0123456789abcd","name":"project-drive","kind":"project_drive","size_gib":200,"used_bytes":1048576,"available_bytes":214747316224,"state":"ready","created_ms":1700000000000}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/files":
			if r.URL.Query().Get("download") == "1" {
				if r.URL.Query().Get("path") == "missing.bin" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":"file not found"}`))
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("streamed-file-content"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("path") != "datasets" {
				t.Fatalf("unexpected list path %q", r.URL.Query().Get("path"))
			}
			_, _ = w.Write([]byte(`{"path":"datasets","items":[{"name":"a.parquet","type":"file","size":4096,"mtime_ms":1700000001000}]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/files":
			w.Header().Set("Content-Type", "application/json")
			off, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
			if err != nil {
				t.Fatalf("bad offset %q: %v", r.URL.Query().Get("offset"), err)
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read upload body: %v", err)
			}
			chunks = append(chunks, uploadChunk{path: r.URL.Query().Get("path"), offset: off, data: data})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"path":   r.URL.Query().Get("path"),
				"offset": off,
				"bytes":  len(data),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/mkdir":
			w.Header().Set("Content-Type", "application/json")
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotMkdirPath = body.Path
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/rename":
			w.Header().Set("Content-Type", "application/json")
			var body struct {
				From string `json:"from"`
				To   string `json:"to"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotRename = [2]string{body.From, body.To}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/files":
			w.Header().Set("Content-Type", "application/json")
			gotDeleteCalls = append(gotDeleteCalls, r.URL.Query().Get("path")+":"+r.URL.Query().Get("recursive"))
			_, _ = w.Write([]byte(`{"ok":true}`))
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
	volID := "vol_drive0123456789abcd"

	vol, err := c.CreateVolume(ctx, CreateVolumeRequest{Name: "project-drive", Kind: "project_drive", SizeGiB: 200})
	if err != nil || vol.Kind != "project_drive" || vol.UsedBytes == nil || *vol.UsedBytes != 1048576 || vol.AvailableBytes == nil || *vol.AvailableBytes != 214747316224 {
		t.Fatalf("CreateVolume(project_drive) = %+v, %v", vol, err)
	}

	listed, err := c.ListVolumeFiles(ctx, volID, "datasets")
	if err != nil || listed.Path != "datasets" || len(listed.Items) != 1 || listed.Items[0].Name != "a.parquet" {
		t.Fatalf("ListVolumeFiles = %+v, %v", listed, err)
	}

	// Chunked upload across 3 chunks (4 + 4 + 2 = 10 bytes).
	payload := []byte("0123456789")
	written, err := c.UploadVolumeFileChunked(ctx, volID, "datasets/blob.bin", bytes.NewReader(payload), 4)
	if err != nil || written != 10 {
		t.Fatalf("UploadVolumeFileChunked = %d, %v", written, err)
	}
	if len(chunks) != 3 || chunks[0].offset != 0 || chunks[1].offset != 4 || chunks[2].offset != 8 {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	var reassembled []byte
	for _, ch := range chunks {
		reassembled = append(reassembled, ch.data...)
	}
	if !bytes.Equal(reassembled, payload) {
		t.Fatalf("reassembled = %q, want %q", reassembled, payload)
	}

	// Empty file still issues a single 0-offset PUT.
	chunks = nil
	if n, err := c.UploadVolumeFileChunked(ctx, volID, "datasets/empty.bin", bytes.NewReader(nil), 4); err != nil || n != 0 || len(chunks) != 1 || chunks[0].offset != 0 {
		t.Fatalf("empty UploadVolumeFileChunked = %d, %v, chunks=%+v", n, err, chunks)
	}

	rc, err := c.DownloadVolumeFile(ctx, volID, "datasets/blob.bin")
	if err != nil {
		t.Fatalf("DownloadVolumeFile: %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(gotBytes) != "streamed-file-content" {
		t.Fatalf("DownloadVolumeFile body = %q (%v)", gotBytes, err)
	}
	if _, err := c.DownloadVolumeFile(ctx, volID, "missing.bin"); err == nil {
		t.Fatal("expected 404 APIError on missing download")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
			t.Fatalf("expected 404 APIError, got %T %v", err, err)
		}
	}

	if err := c.MkdirVolume(ctx, volID, "datasets/sub"); err != nil || gotMkdirPath != "datasets/sub" {
		t.Fatalf("MkdirVolume = %v (path=%q)", err, gotMkdirPath)
	}
	if err := c.RenameVolumeFile(ctx, volID, "datasets/blob.bin", "datasets/blob2.bin"); err != nil || gotRename != [2]string{"datasets/blob.bin", "datasets/blob2.bin"} {
		t.Fatalf("RenameVolumeFile = %v (rename=%v)", err, gotRename)
	}
	if err := c.DeleteVolumeFile(ctx, volID, "datasets/blob2.bin", false); err != nil {
		t.Fatalf("DeleteVolumeFile(false): %v", err)
	}
	if err := c.DeleteVolumeFile(ctx, volID, "datasets/sub", true); err != nil {
		t.Fatalf("DeleteVolumeFile(true): %v", err)
	}
	if strings.Join(gotDeleteCalls, ",") != "datasets/blob2.bin:false,datasets/sub:true" {
		t.Fatalf("gotDeleteCalls = %v", gotDeleteCalls)
	}

	if _, err := c.UploadVolumeFile(ctx, volID, "a", -1, bytes.NewReader(nil)); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if err := c.RenameVolumeFile(ctx, volID, "", "b"); err == nil {
		t.Fatal("expected error for empty rename from")
	}
}
