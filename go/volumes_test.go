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
		path            string
		offset          int64
		uploadID        string
		final           string
		ifNoneMatch     string
		expectedMtimeMs string
		data            []byte
	}
	var (
		chunks         []uploadChunk
		gotMkdirPath   string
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
			p := r.URL.Query().Get("path")
			if strings.HasPrefix(p, "/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			if r.URL.Query().Get("download") == "1" {
				if p == "missing.bin" {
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
			if p != "datasets" {
				t.Fatalf("unexpected list path %q", p)
			}
			_, _ = w.Write([]byte(`{"path":"datasets","entries":[{"name":"a.parquet","type":"file","size":4096,"mtime_ms":1700000001000}],"truncated":false}`))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/files":
			w.Header().Set("Content-Type", "application/json")
			q := r.URL.Query()
			if strings.HasPrefix(q.Get("path"), "/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			if inm := q.Get("if_none_match"); inm != "" && inm != "*" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"if_none_match must be *"}`))
				return
			}
			if q.Get("path") == "datasets/existing.bin" && q.Get("if_none_match") == "*" {
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`{"error":"destination already exists"}`))
				return
			}
			off, err := strconv.ParseInt(q.Get("offset"), 10, 64)
			if err != nil {
				t.Fatalf("bad offset %q: %v", q.Get("offset"), err)
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read upload body: %v", err)
			}
			chunks = append(chunks, uploadChunk{
				path:            q.Get("path"),
				offset:          off,
				uploadID:        q.Get("upload_id"),
				final:           q.Get("final"),
				ifNoneMatch:     q.Get("if_none_match"),
				expectedMtimeMs: q.Get("expected_mtime_ms"),
				data:            data,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"path":   q.Get("path"),
				"offset": off,
				"bytes":  len(data),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/mkdir":
			w.Header().Set("Content-Type", "application/json")
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.HasPrefix(body.Path, "/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			gotMkdirPath = body.Path
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/volumes/vol_drive0123456789abcd/files":
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(r.URL.Query().Get("path"), "/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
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
	if err != nil || listed.Path != "datasets" || len(listed.Entries) != 1 || listed.Entries[0].Name != "a.parquet" {
		t.Fatalf("ListVolumeFiles = %+v, %v", listed, err)
	}

	// Staged multi-chunk upload across 3 chunks (4 + 4 + 2 = 10 bytes).
	payload := []byte("0123456789")
	written, err := c.UploadVolumeFileChunked(ctx, volID, "datasets/blob.bin", bytes.NewReader(payload), 4)
	if err != nil || written != 10 {
		t.Fatalf("UploadVolumeFileChunked = %d, %v", written, err)
	}
	if len(chunks) != 3 || chunks[0].offset != 0 || chunks[1].offset != 4 || chunks[2].offset != 8 {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	uploadID := chunks[0].uploadID
	if len(uploadID) != 32 {
		t.Fatalf("expected 32-char hex upload_id, got %q", uploadID)
	}
	if chunks[0].final != "0" || chunks[1].final != "0" || chunks[2].final != "1" {
		t.Fatalf("expected final=0,0,1; got %q,%q,%q", chunks[0].final, chunks[1].final, chunks[2].final)
	}
	if chunks[1].uploadID != uploadID || chunks[2].uploadID != uploadID {
		t.Fatalf("expected consistent upload_id %q across chunks, got %+v", uploadID, chunks)
	}
	var reassembled []byte
	for _, ch := range chunks {
		reassembled = append(reassembled, ch.data...)
	}
	if !bytes.Equal(reassembled, payload) {
		t.Fatalf("reassembled = %q, want %q", reassembled, payload)
	}

	// Exact multiple of chunkSize (8 bytes = 4 + 4): 2 chunks with final=0 then final=1, no trailing 0-byte chunk.
	chunks = nil
	if n, err := c.UploadVolumeFileChunked(ctx, volID, "datasets/exact8.bin", bytes.NewReader([]byte("01234567")), 4); err != nil || n != 8 {
		t.Fatalf("exact8 UploadVolumeFileChunked = %d, %v", n, err)
	}
	if len(chunks) != 2 || chunks[0].offset != 0 || chunks[1].offset != 4 || chunks[0].uploadID == "" || chunks[0].uploadID != chunks[1].uploadID || chunks[0].final != "0" || chunks[1].final != "1" {
		t.Fatalf("unexpected exact8 chunks: %+v", chunks)
	}

	// Single-chunk upload (<= chunkSize): direct single PUT without upload_id/final.
	chunks = nil
	if n, err := c.UploadVolumeFileChunked(ctx, volID, "datasets/single.bin", bytes.NewReader([]byte("abcd")), 4); err != nil || n != 4 {
		t.Fatalf("single UploadVolumeFileChunked = %d, %v", n, err)
	}
	if len(chunks) != 1 || chunks[0].offset != 0 || chunks[0].uploadID != "" || chunks[0].final != "" {
		t.Fatalf("unexpected single-chunk upload: %+v", chunks)
	}

	// Empty file still issues a single 0-offset PUT without upload_id.
	chunks = nil
	if n, err := c.UploadVolumeFileChunked(ctx, volID, "datasets/empty.bin", bytes.NewReader(nil), 4); err != nil || n != 0 || len(chunks) != 1 || chunks[0].offset != 0 || chunks[0].uploadID != "" {
		t.Fatalf("empty UploadVolumeFileChunked = %d, %v, chunks=%+v", n, err, chunks)
	}

	// Precondition options: if_none_match=* and expected_mtime_ms.
	chunks = nil
	if n, err := c.UploadVolumeFileChunkedWithOptions(ctx, volID, "datasets/guarded.bin", bytes.NewReader([]byte("hello")), 16, UploadVolumeFileOptions{
		IfNoneMatch:     "*",
		ExpectedMtimeMs: 1700000001000,
	}); err != nil || n != 5 {
		t.Fatalf("UploadVolumeFileChunkedWithOptions = %d, %v", n, err)
	}
	if len(chunks) != 1 || chunks[0].ifNoneMatch != "*" || chunks[0].expectedMtimeMs != "1700000001000" {
		t.Fatalf("unexpected guarded chunk: %+v", chunks)
	}
	if _, err := c.UploadVolumeFileChunkedWithOptions(ctx, volID, "datasets/existing.bin", bytes.NewReader([]byte("dup")), 16, UploadVolumeFileOptions{IfNoneMatch: "*"}); err == nil {
		t.Fatal("expected 412 APIError on --no-clobber conflict")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusPreconditionFailed {
			t.Fatalf("expected 412 APIError, got %T %v", err, err)
		}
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
	if err := c.DeleteVolumeFile(ctx, volID, "datasets/blob.bin", false); err != nil {
		t.Fatalf("DeleteVolumeFile(false): %v", err)
	}
	if err := c.DeleteVolumeFile(ctx, volID, "datasets/sub", true); err != nil {
		t.Fatalf("DeleteVolumeFile(true): %v", err)
	}
	if strings.Join(gotDeleteCalls, ",") != "datasets/blob.bin:false,datasets/sub:true" {
		t.Fatalf("gotDeleteCalls = %v", gotDeleteCalls)
	}

	if _, err := c.UploadVolumeFile(ctx, volID, "a", -1, bytes.NewReader(nil)); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if _, err := c.UploadVolumeFileWithOptions(ctx, volID, "a", 0, bytes.NewReader(nil), UploadVolumeFileOptions{ExpectedMtimeMs: -1}); err == nil {
		t.Fatal("expected error for negative expected_mtime_ms")
	}
}

func TestVolumeFilePathNormalization(t *testing.T) {
	var (
		gotListPaths     []string
		gotMkdirPaths    []string
		gotUploadPaths   []string
		gotDownloadPaths []string
		gotDeletePaths   []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/files":
			p := r.URL.Query().Get("path")
			if strings.HasPrefix(p, "/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			if r.URL.Query().Get("download") == "1" {
				gotDownloadPaths = append(gotDownloadPaths, p)
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("ok"))
				return
			}
			gotListPaths = append(gotListPaths, p)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"path":      p,
				"entries":   []map[string]any{{"name": "data.txt", "type": "file", "size": 2, "mtime_ms": 1700000000000}},
				"truncated": false,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/mkdir":
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(body.Path, "/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			gotMkdirPaths = append(gotMkdirPaths, body.Path)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/files":
			q := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(q.Get("path"), "/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			if inm := q.Get("if_none_match"); inm != "" && inm != "*" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"if_none_match must be *"}`))
				return
			}
			gotUploadPaths = append(gotUploadPaths, q.Get("path"))
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/files":
			w.Header().Set("Content-Type", "application/json")
			p := r.URL.Query().Get("path")
			if strings.HasPrefix(p, "/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			gotDeletePaths = append(gotDeletePaths, p)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	c, err := NewClient(WithBaseURL(srv.URL), WithAPIKey("rsi_test"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	volID := "vol_0123456789abcdef0123"

	if res, err := c.ListVolumeFiles(ctx, volID, "/"); err != nil || res.Path != "." || len(res.Entries) != 1 {
		t.Fatalf("ListVolumeFiles('/') = %+v, %v", res, err)
	}
	if res, err := c.ListVolumeFiles(ctx, volID, ""); err != nil || res.Path != "." {
		t.Fatalf("ListVolumeFiles('') = %+v, %v", res, err)
	}
	if res, err := c.ListVolumeFiles(ctx, volID, "/runs"); err != nil || res.Path != "runs" {
		t.Fatalf("ListVolumeFiles('/runs') = %+v, %v", res, err)
	}
	if strings.Join(gotListPaths, ",") != ".,.,runs" {
		t.Fatalf("gotListPaths = %v, want [., ., runs]", gotListPaths)
	}

	if err := c.MkdirVolume(ctx, volID, "/runs/data.txt"); err != nil {
		t.Fatalf("MkdirVolume: %v", err)
	}
	if strings.Join(gotMkdirPaths, ",") != "runs/data.txt" {
		t.Fatalf("gotMkdirPaths = %v, want [runs/data.txt]", gotMkdirPaths)
	}

	if _, err := c.UploadVolumeFile(ctx, volID, "/runs/data.txt", 0, bytes.NewReader([]byte("hi"))); err != nil {
		t.Fatalf("UploadVolumeFile: %v", err)
	}
	if strings.Join(gotUploadPaths, ",") != "runs/data.txt" {
		t.Fatalf("gotUploadPaths = %v, want [runs/data.txt]", gotUploadPaths)
	}

	rc, err := c.DownloadVolumeFile(ctx, volID, "/runs/data.txt")
	if err != nil {
		t.Fatalf("DownloadVolumeFile: %v", err)
	}
	_ = rc.Close()
	if strings.Join(gotDownloadPaths, ",") != "runs/data.txt" {
		t.Fatalf("gotDownloadPaths = %v, want [runs/data.txt]", gotDownloadPaths)
	}

	if err := c.DeleteVolumeFile(ctx, volID, "/runs/data.txt", false); err != nil {
		t.Fatalf("DeleteVolumeFile: %v", err)
	}
	if strings.Join(gotDeletePaths, ",") != "runs/data.txt" {
		t.Fatalf("gotDeletePaths = %v, want [runs/data.txt]", gotDeletePaths)
	}

	// Leading-slash-only path is rejected for non-list operations, and traversal segments are preserved untouched.
	if err := c.MkdirVolume(ctx, volID, "/"); err == nil {
		t.Fatal("expected error for MkdirVolume('/')")
	}
	if got := normalizeVolumeRelPath("../escape", false); got != "../escape" {
		t.Fatalf("normalizeVolumeRelPath('../escape') = %q, want '../escape'", got)
	}
}
