package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseVolumeSizeAndMountSpec(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{{"100", 100}, {"50GiB", 50}, {"2TiB", 2048}} {
		if got, err := parseVolumeSizeGiB(tc.raw); err != nil || got != tc.want {
			t.Fatalf("parseVolumeSizeGiB(%q) = %d, %v; want %d", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "0", "-5", "100MB", "2000TiB"} {
		if _, err := parseVolumeSizeGiB(bad); err == nil {
			t.Fatalf("parseVolumeSizeGiB(%q) expected error", bad)
		}
	}

	m, err := parseVolumeMountSpec("vol_0123456789abcdef0123:/workspace:ro")
	if err != nil || m.VolumeId != "vol_0123456789abcdef0123" || m.MountPath != "/workspace" || m.ReadOnly == nil || !*m.ReadOnly || m.SharedRw != nil {
		t.Fatalf("parseVolumeMountSpec(ro) = %+v, %v", m, err)
	}
	mRW, err := parseVolumeMountSpec("vol_0123456789abcdef0123:/workspace:rw")
	if err != nil || mRW.ReadOnly != nil || mRW.SharedRw != nil {
		t.Fatalf("parseVolumeMountSpec(rw) = %+v, %v", mRW, err)
	}
	mShared, err := parseVolumeMountSpec("vol_0123456789abcdef0123:/project:shared_rw")
	if err != nil || mShared.VolumeId != "vol_0123456789abcdef0123" || mShared.MountPath != "/project" ||
		mShared.ReadOnly == nil || *mShared.ReadOnly || mShared.SharedRw == nil || !*mShared.SharedRw {
		t.Fatalf("parseVolumeMountSpec(shared_rw) = %+v, %v", mShared, err)
	}
	for _, bad := range []string{"vol_0123456789abcdef0123:/", "vol_0123456789abcdef0123:relative", "vol_0123456789abcdef0123:/a/../b", "badid:/data", "vol_0123456789abcdef0123:/data:bogus"} {
		if _, err := parseVolumeMountSpec(bad); err == nil {
			t.Fatalf("parseVolumeMountSpec(%q) expected error", bad)
		}
	}
}

func TestVolumesCLIAndBoxVolumeMount(t *testing.T) {
	var (
		gotBoxMounts   []map[string]any
		gotCreateBody  map[string]any
		uploadedBytes  []byte
		gotIfNoneMatch []string
		gotMkdirPath   string
		gotDeleteFile  string
		gotDeleteRec   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewDecoder(r.Body).Decode(&gotCreateBody)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "vol_0123456789abcdef0123",
				"name":            gotCreateBody["name"],
				"kind":            gotCreateBody["kind"],
				"size_gib":        gotCreateBody["size_gib"],
				"used_bytes":      int64(512 << 20),
				"available_bytes": int64(99 << 30),
				"region":          "us-west",
				"state":           "ready",
				"created_ms":      1700000000000,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":"vol_0123456789abcdef0123","name":"project-drive","kind":"project_drive","size_gib":100,"used_bytes":536870912,"region":"us-west","state":"ready","created_ms":1700000000000,"attachments":[{"mount_path":"/workspace","read_only":false,"attached_ms":1700000005000}]}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"vol_0123456789abcdef0123","name":"exp-data","kind":"project_drive","size_gib":100,"used_bytes":536870912,"region":"us-west","state":"ready","created_ms":1700000000000,"attachments":[{"mount_path":"/workspace","read_only":false,"attached_ms":1700000005000}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			w.Header().Set("Content-Type", "application/json")
			var body struct {
				SizeGiB int    `json:"size_gib"`
				Project string `json:"project"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode resize body: %v", err)
			}
			if body.Project != "research" {
				t.Fatalf("expected project=research, got %q", body.Project)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "vol_0123456789abcdef0123",
				"name":       "exp-data",
				"size_gib":   body.SizeGiB,
				"region":     "us-west",
				"state":      "ready",
				"generation": 2,
				"created_ms": 1700000000000,
				"updated_ms": 1700001000000,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"id":"vol_0123456789abcdef0123","released_ms":1700003600000}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/files":
			p := r.URL.Query().Get("path")
			if strings.HasPrefix(p, "/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			if r.URL.Query().Get("download") == "1" {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write([]byte("hello volume drive"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"path": p,
				"entries": []map[string]any{
					{"name": "train.csv", "type": "file", "size": 2048, "mtime_ms": 1700000000000},
					{"name": "checkpoints", "type": "dir", "mtime_ms": 1700000000000},
				},
				"truncated": false,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/files":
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
			gotIfNoneMatch = append(gotIfNoneMatch, q.Get("if_none_match"))
			if q.Get("path") == "data/existing.txt" && q.Get("if_none_match") == "*" {
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`{"error":"file already exists"}`))
				return
			}
			chunk, _ := io.ReadAll(r.Body)
			uploadedBytes = append(uploadedBytes, chunk...)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/mkdir":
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
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123/files":
			w.Header().Set("Content-Type", "application/json")
			p := r.URL.Query().Get("path")
			if strings.HasPrefix(p, "/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"path must be relative"}`))
				return
			}
			gotDeleteFile = p
			gotDeleteRec = r.URL.Query().Get("recursive")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			var body struct {
				Spec struct {
					VolumeMounts []map[string]any `json:"volume_mounts"`
				} `json:"spec"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotBoxMounts = body.Spec.VolumeMounts
			_, _ = w.Write([]byte(`{"id":"sb_1","name":"train","state":"running","spec":{"runtime":"sandbox-vm"}}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	t.Setenv("RSIBOX_API_URL", srv.URL)
	t.Setenv("RSIBOX_API_KEY", "rsi_test")
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("%v failed: %v (out=%s stderr=%s)", args, err, out, stderr)
		}
		return out
	}

	out := run("--project", "research", "storage", "create", "--name", "exp-data", "--size", "100GiB")
	if !strings.Contains(out, "vol_0123456789abcdef0123") || !strings.Contains(out, "exp-data") {
		t.Fatalf("unexpected create output:\n%s", out)
	}
	if gotCreateBody["name"] != "exp-data" {
		t.Fatalf("unexpected create payload: %#v", gotCreateBody)
	}
	if _, hasKind := gotCreateBody["kind"]; hasKind {
		t.Fatalf("expected no kind in create payload, got %#v", gotCreateBody)
	}
	if _, _, err := runCLI(t, "--project", "research", "storage", "create", "--size", "100GiB"); err == nil {
		t.Fatal("expected error when --name is omitted")
	}

	for _, listArgs := range [][]string{
		{"--project", "research", "storage", "list"},
		{"--project", "research", "storage", "ls"},
		{"--project", "research", "volumes", "list"},
		{"--project", "research", "vol", "ls"},
	} {
		listOut := run(listArgs...)
		if strings.Contains(listOut, "KIND") || !strings.Contains(listOut, "USED") || !strings.Contains(listOut, "512.0 MiB") {
			t.Fatalf("unexpected list output for %v:\n%s", listArgs, listOut)
		}
	}
	getOut := run("--project", "research", "storage", "get", "vol_0123456789abcdef0123")
	if !strings.Contains(getOut, "MOUNT_PATH") || !strings.Contains(getOut, "/workspace") {
		t.Fatalf("unexpected get output:\n%s", getOut)
	}
	resizeOut := run("--project", "research", "storage", "resize", "vol_0123456789abcdef0123", "--size", "200GiB")
	if !strings.Contains(resizeOut, "vol_0123456789abcdef0123") || !strings.Contains(resizeOut, "200 GiB") {
		t.Fatalf("unexpected resize output:\n%s", resizeOut)
	}
	resizeJSONOut := run("--project", "research", "storage", "resize", "vol_0123456789abcdef0123", "--size", "1TiB", "--json")
	var resized map[string]any
	if err := json.Unmarshal([]byte(resizeJSONOut), &resized); err != nil || resized["size_gib"] != float64(1024) {
		t.Fatalf("unexpected resize --json output:\n%s (err=%v)", resizeJSONOut, err)
	}
	if _, _, err := runCLI(t, "--project", "research", "storage", "resize", "vol_0123456789abcdef0123", "--size", "0"); err == nil {
		t.Fatal("expected error for invalid resize --size 0")
	}

	// File subcommands under `storage files` (and `file` alias)
	lsOut := run("--project", "research", "storage", "files", "ls", "vol_0123456789abcdef0123", "data")
	if !strings.Contains(lsOut, "train.csv") || !strings.Contains(lsOut, "checkpoints") {
		t.Fatalf("unexpected storage files ls output:\n%s", lsOut)
	}
	if rootLsOut := run("--project", "research", "storage", "files", "ls", "vol_0123456789abcdef0123", "/"); !strings.Contains(rootLsOut, "train.csv") {
		t.Fatalf("unexpected storage files ls / output:\n%s", rootLsOut)
	}
	if aliasOut := run("--project", "research", "volumes", "file", "ls", "vol_0123456789abcdef0123", "data"); !strings.Contains(aliasOut, "train.csv") {
		t.Fatalf("unexpected volumes file ls output:\n%s", aliasOut)
	}
	run("--project", "research", "storage", "files", "mkdir", "vol_0123456789abcdef0123", "/data/sub")
	if gotMkdirPath != "data/sub" {
		t.Fatalf("mkdir path = %q, want data/sub", gotMkdirPath)
	}

	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "in.txt")
	if err := os.WriteFile(srcFile, []byte("upload payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("--project", "research", "storage", "files", "upload", "vol_0123456789abcdef0123", srcFile, "data/in.txt")
	if string(uploadedBytes) != "upload payload" {
		t.Fatalf("uploadedBytes = %q, want %q", uploadedBytes, "upload payload")
	}
	if len(gotIfNoneMatch) != 1 || gotIfNoneMatch[0] != "" {
		t.Fatalf("expected empty if_none_match without --no-clobber, got %v", gotIfNoneMatch)
	}

	uploadedBytes = nil
	run("--project", "research", "storage", "files", "upload", "--no-clobber", "vol_0123456789abcdef0123", srcFile, "data/new.txt")
	if string(uploadedBytes) != "upload payload" || len(gotIfNoneMatch) != 2 || gotIfNoneMatch[1] != "*" {
		t.Fatalf("expected --no-clobber to send if_none_match=*, got bytes=%q headers=%v", uploadedBytes, gotIfNoneMatch)
	}
	if _, _, err := runCLI(t, "--project", "research", "storage", "files", "upload", "--no-clobber", "vol_0123456789abcdef0123", srcFile, "data/existing.txt"); err == nil {
		t.Fatal("expected error when --no-clobber hits 412 Precondition Failed")
	}

	dstFile := filepath.Join(tmpDir, "out.txt")
	run("--project", "research", "storage", "files", "download", "vol_0123456789abcdef0123", "data/in.txt", dstFile)
	gotDownloaded, err := os.ReadFile(dstFile)
	if err != nil || string(gotDownloaded) != "hello volume drive" {
		t.Fatalf("downloaded = %q (%v), want %q", gotDownloaded, err, "hello volume drive")
	}

	if helpOut := run("storage", "files", "--help"); strings.Contains(helpOut, "rename") {
		t.Fatalf("expected `storage files --help` to omit removed rename subcommand:\n%s", helpOut)
	}
	run("--project", "research", "storage", "files", "rm", "vol_0123456789abcdef0123", "data/sub", "-r")
	if gotDeleteFile != "data/sub" || gotDeleteRec != "true" {
		t.Fatalf("rm = path:%q recursive:%q", gotDeleteFile, gotDeleteRec)
	}

	delOut := run("--project", "research", "storage", "delete", "vol_0123456789abcdef0123")
	if !strings.Contains(delOut, "Deleted volume vol_0123456789abcdef0123") {
		t.Fatalf("unexpected delete output:\n%s", delOut)
	}
	rmVolOut := run("--project", "research", "storage", "rm", "vol_0123456789abcdef0123")
	if !strings.Contains(rmVolOut, "Deleted volume vol_0123456789abcdef0123") {
		t.Fatalf("unexpected storage rm output:\n%s", rmVolOut)
	}

	run("box", "create", "--name", "train", "--no-wait",
		"--storage", "vol_0123456789abcdef0123:/workspace",
		"--storage", "vol_fedcba9876543210fedc:/models:ro",
		"--storage", "vol_11223344556677889900:/project:shared_rw")
	if len(gotBoxMounts) != 3 ||
		gotBoxMounts[0]["mount_path"] != "/workspace" ||
		gotBoxMounts[1]["read_only"] != true ||
		gotBoxMounts[2]["mount_path"] != "/project" ||
		gotBoxMounts[2]["read_only"] != false ||
		gotBoxMounts[2]["shared_rw"] != true {
		t.Fatalf("unexpected --storage volume_mounts payload: %#v", gotBoxMounts)
	}

	// Verify --volume alias works both standalone and combined with --storage.
	gotBoxMounts = nil
	run("box", "create", "--name", "train", "--no-wait",
		"--storage", "vol_0123456789abcdef0123:/workspace",
		"--volume", "vol_11223344556677889900:/project:shared_rw")
	if len(gotBoxMounts) != 2 ||
		gotBoxMounts[0]["mount_path"] != "/workspace" ||
		gotBoxMounts[1]["mount_path"] != "/project" ||
		gotBoxMounts[1]["read_only"] != false ||
		gotBoxMounts[1]["shared_rw"] != true {
		t.Fatalf("unexpected mixed --storage/--volume payload: %#v", gotBoxMounts)
	}
}
