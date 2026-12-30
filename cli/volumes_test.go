package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	if err != nil || m.VolumeId != "vol_0123456789abcdef0123" || m.MountPath != "/workspace" || m.ReadOnly == nil || !*m.ReadOnly {
		t.Fatalf("parseVolumeMountSpec = %+v, %v", m, err)
	}
	for _, bad := range []string{"vol_0123456789abcdef0123:/", "vol_0123456789abcdef0123:relative", "vol_0123456789abcdef0123:/a/../b", "badid:/data", "vol_0123456789abcdef0123:/data:bogus"} {
		if _, err := parseVolumeMountSpec(bad); err == nil {
			t.Fatalf("parseVolumeMountSpec(%q) expected error", bad)
		}
	}
}

func TestVolumesCLIAndBoxVolumeMount(t *testing.T) {
	var gotBoxMounts []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"vol_0123456789abcdef0123","name":"exp-data","size_gib":100,"region":"us-west","state":"ready","created_ms":1700000000000}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes":
			_, _ = w.Write([]byte(`{"items":[{"id":"vol_0123456789abcdef0123","name":"exp-data","size_gib":100,"region":"us-west","state":"ready","created_ms":1700000000000,"attachments":[{"mount_path":"/workspace","read_only":false,"attached_ms":1700000005000}]}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
			_, _ = w.Write([]byte(`{"id":"vol_0123456789abcdef0123","name":"exp-data","size_gib":100,"region":"us-west","state":"ready","created_ms":1700000000000,"attachments":[{"mount_path":"/workspace","read_only":false,"attached_ms":1700000005000}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/volumes/vol_0123456789abcdef0123":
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
			_, _ = w.Write([]byte(`{"ok":true,"id":"vol_0123456789abcdef0123","released_ms":1700003600000}`))
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes":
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

	out := run("--project", "research", "volumes", "create", "--name", "exp-data", "--size", "100GiB")
	if !strings.Contains(out, "vol_0123456789abcdef0123") || !strings.Contains(out, "100 GiB") {
		t.Fatalf("unexpected create output:\n%s", out)
	}
	lsOut := run("--project", "research", "volumes", "ls")
	if !strings.Contains(lsOut, "/workspace") {
		t.Fatalf("unexpected ls output:\n%s", lsOut)
	}
	getOut := run("--project", "research", "volumes", "get", "vol_0123456789abcdef0123")
	if !strings.Contains(getOut, "MOUNT_PATH") || !strings.Contains(getOut, "/workspace") {
		t.Fatalf("unexpected get output:\n%s", getOut)
	}
	resizeOut := run("--project", "research", "volumes", "resize", "vol_0123456789abcdef0123", "--size", "200GiB")
	if !strings.Contains(resizeOut, "vol_0123456789abcdef0123") || !strings.Contains(resizeOut, "200 GiB") {
		t.Fatalf("unexpected resize output:\n%s", resizeOut)
	}
	resizeJSONOut := run("--project", "research", "volumes", "resize", "vol_0123456789abcdef0123", "--size", "1TiB", "--json")
	var resized map[string]any
	if err := json.Unmarshal([]byte(resizeJSONOut), &resized); err != nil || resized["size_gib"] != float64(1024) {
		t.Fatalf("unexpected resize --json output:\n%s (err=%v)", resizeJSONOut, err)
	}
	if _, _, err := runCLI(t, "--project", "research", "volumes", "resize", "vol_0123456789abcdef0123", "--size", "0"); err == nil {
		t.Fatal("expected error for invalid resize --size 0")
	}
	rmOut := run("--project", "research", "volumes", "rm", "vol_0123456789abcdef0123")
	if !strings.Contains(rmOut, "Deleted volume vol_0123456789abcdef0123") {
		t.Fatalf("unexpected rm output:\n%s", rmOut)
	}
	run("box", "create", "--name", "train", "--no-wait",
		"--volume", "vol_0123456789abcdef0123:/workspace",
		"--volume", "vol_fedcba9876543210fedc:/models:ro")
	if len(gotBoxMounts) != 2 || gotBoxMounts[0]["mount_path"] != "/workspace" || gotBoxMounts[1]["read_only"] != true {
		t.Fatalf("unexpected volume_mounts payload: %#v", gotBoxMounts)
	}
}
