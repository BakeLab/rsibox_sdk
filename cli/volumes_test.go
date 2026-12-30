package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

func TestVolumesCLICommands(t *testing.T) {
	var (
		lastCreateBody    map[string]any
		lastCreateProject string
		lastListProject   string
		lastGetProject    string
		lastDeleteProject string
		emptyList         bool
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/volumes":
			lastCreateProject = r.URL.Query().Get("project")
			lastCreateBody = nil
			if err := json.NewDecoder(r.Body).Decode(&lastCreateBody); err != nil {
				t.Errorf("decode create volume body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ro := false
			if v, ok := lastCreateBody["read_only"].(bool); ok {
				ro = v
			}
			region := "us-east"
			if v, ok := lastCreateBody["region"].(string); ok && v != "" {
				region = v
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "vol_0123456789abcdef0123",
				"bb_volume_id": "vol_InternalBBID00000001",
				"name":         lastCreateBody["name"],
				"size_gib":     lastCreateBody["size_gib"],
				"region":       region,
				"pool_id":      "zfs-internal-pool",
				"fsid":         "fsid-secret-1",
				"read_only":    ro,
				"state":        "ready",
				"generation":   1,
				"created_ms":   1700000000000,
				"updated_ms":   1700000001000,
				"attachments":  []any{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/volumes":
			lastListProject = r.URL.Query().Get("project")
			if emptyList {
				_, _ = io.WriteString(w, `{"items":[]}`)
				return
			}
			_, _ = io.WriteString(w, `{
				"items": [
					{
						"id": "vol_0123456789abcdef0123",
						"bb_volume_id": "vol_InternalBBID00000001",
						"name": "checkpoints",
						"size_gib": 100,
						"region": "us-east",
						"pool_id": "zfs-internal-pool",
						"fsid": "fsid-secret-1",
						"read_only": false,
						"state": "ready",
						"created_ms": 1700000000000,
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
				"fsid": "fsid-secret-1",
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
			_, _ = io.WriteString(w, `{"error":"not_found","message":"No such Volume"}`)
		}
	}))
	defer server.Close()

	setupCLIEnv(t, server.URL, testAPIKey)

	assertNoInternalFields := func(t *testing.T, output string) {
		t.Helper()
		for _, secret := range []string{"pool_id", "zfs-internal-pool", "fsid", "fsid-secret-1", "bb_volume_id", "vol_InternalBBID00000001", "node_id", "internal-host-01"} {
			if strings.Contains(output, secret) {
				t.Fatalf("output leaked internal topology field %q:\n%s", secret, output)
			}
		}
	}

	// volumes create (table output, integer size, region, read-only, project)
	out, _, err := runCLI(t, "volumes", "create", "--name", "weights", "--size", "500", "--region", "sg", "--read-only", "--project", "research")
	if err != nil {
		t.Fatalf("volumes create: %v", err)
	}
	if !strings.Contains(out, "vol_0123456789abcdef0123") || !strings.Contains(out, "weights") || !strings.Contains(out, "500 GiB") || !strings.Contains(out, "ro") {
		t.Fatalf("unexpected create output:\n%s", out)
	}
	assertNoInternalFields(t, out)
	if lastCreateProject != "research" || lastCreateBody["project"] != "research" || lastCreateBody["read_only"] != true || lastCreateBody["region"] != "sg" {
		t.Fatalf("unexpected create request: project=%q body=%+v", lastCreateProject, lastCreateBody)
	}
	if _, hasPool := lastCreateBody["pool_id"]; hasPool {
		t.Fatalf("create request must not send pool_id: %+v", lastCreateBody)
	}

	// volumes create with TiB unit and --json
	out, _, err = runCLI(t, "vol", "create", "--name", "checkpoints", "--size", "1TiB", "--json")
	if err != nil {
		t.Fatalf("vol create --json: %v", err)
	}
	assertNoInternalFields(t, out)
	if !strings.Contains(out, `"size_gib": 1024`) {
		t.Fatalf("expected 1024 GiB in json output:\n%s", out)
	}

	// volumes create validation errors
	if _, _, err := runCLI(t, "volumes", "create", "--name", "-bad", "--size", "10"); err == nil || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("expected --name validation error, got %v", err)
	}
	if _, _, err := runCLI(t, "volumes", "create", "--name", "ok", "--size", "0"); err == nil || !strings.Contains(err.Error(), "--size") {
		t.Fatalf("expected --size validation error, got %v", err)
	}
	if _, _, err := runCLI(t, "volumes", "create", "--name", "ok", "--size", "10MB"); err == nil || !strings.Contains(err.Error(), "unsupported unit") {
		t.Fatalf("expected unsupported unit error, got %v", err)
	}
	if _, _, err := runCLI(t, "volumes", "create", "--name", "ok", "--size", "10", "--region", "INVALID_REGION"); err == nil || !strings.Contains(err.Error(), "--region") {
		t.Fatalf("expected --region validation error, got %v", err)
	}

	// volumes list (table + alias ls + --project)
	out, _, err = runCLI(t, "volumes", "ls", "--project", "team-a")
	if err != nil {
		t.Fatalf("volumes ls: %v", err)
	}
	if lastListProject != "team-a" {
		t.Fatalf("expected project=team-a, got %q", lastListProject)
	}
	if !strings.Contains(out, "vol_0123456789abcdef0123") || !strings.Contains(out, "checkpoints") || !strings.Contains(out, "100 GiB") || !strings.Contains(out, "sbx_01") {
		t.Fatalf("unexpected list output:\n%s", out)
	}
	assertNoInternalFields(t, out)

	// volumes list --json
	out, _, err = runCLI(t, "volume", "list", "--json")
	if err != nil {
		t.Fatalf("volume list --json: %v", err)
	}
	if !strings.Contains(out, `"id": "vol_0123456789abcdef0123"`) {
		t.Fatalf("unexpected list json output:\n%s", out)
	}
	assertNoInternalFields(t, out)

	// volumes list empty
	emptyList = true
	out, _, err = runCLI(t, "volumes", "list")
	if err != nil {
		t.Fatalf("volumes list empty: %v", err)
	}
	if !strings.Contains(out, "No volumes found") {
		t.Fatalf("unexpected empty list output:\n%s", out)
	}
	emptyList = false

	// volumes get (table + attachments + --project)
	out, _, err = runCLI(t, "volumes", "get", "vol_0123456789abcdef0123", "--project", "team-b")
	if err != nil {
		t.Fatalf("volumes get: %v", err)
	}
	if lastGetProject != "team-b" {
		t.Fatalf("expected project=team-b, got %q", lastGetProject)
	}
	if !strings.Contains(out, "vol_0123456789abcdef0123") || !strings.Contains(out, "sbx_01") || !strings.Contains(out, "/workspace") {
		t.Fatalf("unexpected get output:\n%s", out)
	}
	assertNoInternalFields(t, out)

	// volumes get --json
	out, _, err = runCLI(t, "volumes", "get", "vol_0123456789abcdef0123", "--json")
	if err != nil {
		t.Fatalf("volumes get --json: %v", err)
	}
	if !strings.Contains(out, `"mount_path": "/workspace"`) {
		t.Fatalf("unexpected get json output:\n%s", out)
	}
	assertNoInternalFields(t, out)

	// volumes delete (alias rm + --project)
	out, _, err = runCLI(t, "volumes", "rm", "vol_0123456789abcdef0123", "--project", "team-c")
	if err != nil {
		t.Fatalf("volumes rm: %v", err)
	}
	if lastDeleteProject != "team-c" {
		t.Fatalf("expected project=team-c, got %q", lastDeleteProject)
	}
	if !strings.Contains(out, "Deleted volume vol_0123456789abcdef0123") {
		t.Fatalf("unexpected rm output:\n%s", out)
	}

	// volumes delete --json
	out, _, err = runCLI(t, "volumes", "delete", "vol_0123456789abcdef0123", "--json")
	if err != nil {
		t.Fatalf("volumes delete --json: %v", err)
	}
	if !strings.Contains(out, `"ok": true`) {
		t.Fatalf("unexpected delete json output:\n%s", out)
	}
}

func TestParseVolumeMountSpec(t *testing.T) {
	t.Run("valid rw default", func(t *testing.T) {
		m, err := parseVolumeMountSpec("vol_0123456789abcdef0123:/workspace")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if m.VolumeId != "vol_0123456789abcdef0123" || m.MountPath != "/workspace" || m.ReadOnly != nil {
			t.Fatalf("unexpected mount: %+v", m)
		}
	})

	t.Run("valid ro", func(t *testing.T) {
		m, err := parseVolumeMountSpec("vol_0123456789abcdef0123:/models/llama:ro")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if m.VolumeId != "vol_0123456789abcdef0123" || m.MountPath != "/models/llama" || m.ReadOnly == nil || !*m.ReadOnly {
			t.Fatalf("unexpected mount: %+v", m)
		}
	})

	t.Run("valid explicit rw", func(t *testing.T) {
		m, err := parseVolumeMountSpec("vol_0123456789abcdef0123:/data:rw")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if m.MountPath != "/data" || m.ReadOnly != nil {
			t.Fatalf("unexpected mount: %+v", m)
		}
	})

	invalid := []string{
		"vol_0123456789abcdef0123",
		"badid:/workspace",
		"vol_0123456789abcdef0123:relative/path",
		"vol_0123456789abcdef0123:/",
		"vol_0123456789abcdef0123:/mnt/../escape",
		"vol_0123456789abcdef0123:/workspace:badmode",
		"vol_0123456789abcdef0123:/workspace:ro:extra",
	}
	for _, raw := range invalid {
		if _, err := parseVolumeMountSpec(raw); err == nil {
			t.Fatalf("expected error for %q, got nil", raw)
		}
	}
}

func TestBoxCreateWithVolumeMounts(t *testing.T) {
	mg := newMockGateway(t)
	setupCLIEnv(t, mg.server.URL, testAPIKey)

	out, _, err := runCLI(t, "box", "create",
		"--no-wait",
		"--volume", "vol_0123456789abcdef0123:/workspace",
		"--volume", "vol_fedcba9876543210fedc:/models:ro",
	)
	if err != nil {
		t.Fatalf("box create --volume: %v (out=%s)", err, out)
	}

	var req gen.CreateSandboxRequest
	if err := json.Unmarshal(mg.lastCreateBody, &req); err != nil {
		t.Fatalf("unmarshal create body: %v", err)
	}
	if req.Spec == nil || req.Spec.VolumeMounts == nil {
		t.Fatalf("expected spec.volume_mounts in create body: %s", string(mg.lastCreateBody))
	}
	mounts := *req.Spec.VolumeMounts
	if len(mounts) != 2 {
		t.Fatalf("expected 2 volume mounts, got %d: %+v", len(mounts), mounts)
	}
	if mounts[0].VolumeId != "vol_0123456789abcdef0123" || mounts[0].MountPath != "/workspace" || mounts[0].ReadOnly != nil {
		t.Fatalf("unexpected first mount: %+v", mounts[0])
	}
	if mounts[1].VolumeId != "vol_fedcba9876543210fedc" || mounts[1].MountPath != "/models" || mounts[1].ReadOnly == nil || !*mounts[1].ReadOnly {
		t.Fatalf("unexpected second mount: %+v", mounts[1])
	}

	// Duplicate volume ID rejected
	if _, _, err := runCLI(t, "box", "create", "--no-wait",
		"--volume", "vol_0123456789abcdef0123:/a",
		"--volume", "vol_0123456789abcdef0123:/b",
	); err == nil || !strings.Contains(err.Error(), "duplicate --volume ID") {
		t.Fatalf("expected duplicate volume ID error, got %v", err)
	}

	// Duplicate mount path rejected
	if _, _, err := runCLI(t, "box", "create", "--no-wait",
		"--volume", "vol_0123456789abcdef0123:/workspace",
		"--volume", "vol_fedcba9876543210fedc:/workspace",
	); err == nil || !strings.Contains(err.Error(), "duplicate --volume mount path") {
		t.Fatalf("expected duplicate mount path error, got %v", err)
	}

	// Root mount path rejected
	if _, _, err := runCLI(t, "box", "create", "--no-wait",
		"--volume", "vol_0123456789abcdef0123:/",
	); err == nil || !strings.Contains(err.Error(), `cannot be "/"`) {
		t.Fatalf("expected root mount path error, got %v", err)
	}
}
