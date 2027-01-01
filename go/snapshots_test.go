package rsibox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

func TestSnapshotOperationsAndPublicBoundary(t *testing.T) {
	var gotCreateSandboxBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/boxes/box_abc123/snapshots":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create snapshot body: %v", err)
			}
			if body["name"] != "pre-train-v1" {
				t.Fatalf("unexpected create snapshot body: %#v", body)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"snp_0123456789abcdef0123","name":"pre-train-v1","state":"creating","size_bytes":0,"billed_gib":0,"virtual_disk_mb":51200,"arch":"x86_64","gpu_vendor":"nvidia","gpu_model":"RTX 5090","source_box_id":"box_abc123","region":"us-west","created_at":1700000000000,"ready_at":null,"bb_snapshot_id":"internal_snap","backend_id":"be_1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/snapshots":
			if got := r.URL.Query().Get("project"); got != "research" {
				t.Fatalf("expected project=research, got %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"snp_0123456789abcdef0123","name":"pre-train-v1","state":"ready","size_bytes":2147483648,"billed_gib":2,"virtual_disk_mb":51200,"arch":"x86_64","gpu_vendor":"nvidia","gpu_model":"RTX 5090","source_box_id":"box_abc123","region":"us-west","created_at":1700000000000,"ready_at":1700000010000}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/snapshots/snp_0123456789abcdef0123":
			if got := r.URL.Query().Get("project"); got != "override-proj" {
				t.Fatalf("expected project=override-proj, got %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"id":"snp_0123456789abcdef0123","name":"pre-train-v1","state":"ready","size_bytes":2147483648,"billed_gib":2,"virtual_disk_mb":51200,"arch":"x86_64","gpu_vendor":"nvidia","gpu_model":"RTX 5090","source_box_id":"box_abc123","region":"us-west","created_at":1700000000000,"ready_at":1700000010000}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/snapshots/snp_0123456789abcdef0123":
			if got := r.URL.Query().Get("project"); got != "research" {
				t.Fatalf("expected project=research, got %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"ok":true,"id":"snp_0123456789abcdef0123","deleted_at":1700000020000}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/boxes/box_running/snapshots":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"sandbox_not_stopped","detail":"Stop the box before taking a snapshot"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes":
			if err := json.NewDecoder(r.Body).Decode(&gotCreateSandboxBody); err != nil {
				t.Fatalf("decode create sandbox body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"box_restored","name":"restored","state":"requested","network":"gateway","allowed_hosts":[],"created_ms":1700000030000,"spec":{"runtime":"sandbox-vm","cpu":{"vcpus":4,"memory_mb":8192},"disk_mb":51200,"network":"gateway"}}`))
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

	snap, err := c.CreateBoxSnapshot(ctx, "box_abc123", CreateSnapshotRequest{Name: " pre-train-v1 "})
	if err != nil {
		t.Fatalf("CreateBoxSnapshot error: %v", err)
	}
	if snap.ID != "snp_0123456789abcdef0123" || snap.Name != "pre-train-v1" || snap.State != "creating" || snap.VirtualDiskMB != 51200 || snap.Arch != "x86_64" {
		t.Fatalf("unexpected CreateBoxSnapshot response: %+v", snap)
	}
	if snap.SourceBoxID == nil || *snap.SourceBoxID != "box_abc123" || snap.Region == nil || *snap.Region != "us-west" {
		t.Fatalf("unexpected optional fields: %+v", snap)
	}
	raw, _ := json.Marshal(snap)
	for _, forbidden := range []string{"bb_snapshot_id", "backend_id"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("Snapshot JSON leaked %q: %s", forbidden, raw)
		}
	}

	listed, err := c.ListSnapshots(ctx, nil)
	if err != nil || len(listed.Items) != 1 || listed.Items[0].State != "ready" || listed.Items[0].BilledGiB != 2 {
		t.Fatalf("ListSnapshots = %+v, %v", listed, err)
	}
	if listed.Items[0].ReadyAt == nil || *listed.Items[0].ReadyAt != 1700000010000 {
		t.Fatalf("expected ready_at=1700000010000, got %+v", listed.Items[0].ReadyAt)
	}

	got, err := c.GetSnapshot(ctx, snap.ID, &SnapshotOptions{Project: "override-proj"})
	if err != nil || got.ID != snap.ID || got.SizeBytes != 2147483648 {
		t.Fatalf("GetSnapshot = %+v, %v", got, err)
	}

	del, err := c.DeleteSnapshot(ctx, snap.ID, nil)
	if err != nil || !del.OK || del.ID != snap.ID || del.DeletedAt != 1700000020000 {
		t.Fatalf("DeleteSnapshot = %+v, %v", del, err)
	}

	// Conflict error propagates as APIError.
	if _, err := c.CreateBoxSnapshot(ctx, "box_running", CreateSnapshotRequest{Name: "snap1"}); err == nil {
		t.Fatal("expected conflict error")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
			t.Fatalf("expected 409 APIError, got %T %v", err, err)
		}
	}

	// Input validation.
	if _, err := c.CreateBoxSnapshot(ctx, "", CreateSnapshotRequest{Name: "snap1"}); err == nil {
		t.Fatal("expected invalid box_id error")
	}
	if _, err := c.CreateBoxSnapshot(ctx, "box_abc123", CreateSnapshotRequest{Name: "   "}); err == nil {
		t.Fatal("expected empty name error")
	}
	if _, err := c.GetSnapshot(ctx, "..", nil); err == nil {
		t.Fatal("expected invalid snapshot_id error on GetSnapshot")
	}
	if _, err := c.DeleteSnapshot(ctx, "", nil); err == nil {
		t.Fatal("expected invalid snapshot_id error on DeleteSnapshot")
	}

	// CreateSandbox with optional snapshot_id.
	created, err := c.CreateSandbox(ctx, gen.CreateSandboxRequest{
		Name:       Ptr("restored"),
		SnapshotId: Ptr("snp_0123456789abcdef0123"),
		Spec:       &gen.SandboxSpecRequest{},
	})
	if err != nil || created.Id != "box_restored" {
		t.Fatalf("CreateSandbox with snapshot_id = %+v, %v", created, err)
	}
	if gotCreateSandboxBody["snapshot_id"] != "snp_0123456789abcdef0123" {
		t.Fatalf("expected snapshot_id in CreateSandbox body, got %#v", gotCreateSandboxBody)
	}
}

func TestPoweroffSandboxAndWaitUntilPoweredOff(t *testing.T) {
	waitCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/box_pwr1/poweroff":
			_, _ = w.Write([]byte(`{"id":"box_pwr1","name":"demo","state":"powering_off","network":"gateway","allowed_hosts":[],"created_ms":1700000000000,"spec":{"runtime":"sandbox-vm","cpu":{"vcpus":4,"memory_mb":8192},"disk_mb":51200,"network":"gateway"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/box_pwr1":
			_, _ = w.Write([]byte(`{"id":"box_pwr1","name":"demo","state":"powering_off","network":"gateway","allowed_hosts":[],"created_ms":1700000000000,"spec":{"runtime":"sandbox-vm","cpu":{"vcpus":4,"memory_mb":8192},"disk_mb":51200,"network":"gateway"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/sandboxes/box_pwr1/wait":
			waitCalls++
			if got := r.URL.Query().Get("while_state"); got != "powering_off" {
				t.Fatalf("expected while_state=powering_off, got %q", got)
			}
			_, _ = w.Write([]byte(`{"id":"box_pwr1","name":"demo","state":"powered_off","network":"gateway","allowed_hosts":[],"created_ms":1700000000000,"spec":{"runtime":"sandbox-vm","cpu":{"vcpus":4,"memory_mb":8192},"disk_mb":51200,"network":"gateway"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes/box_terminated/poweroff":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"sandbox_not_poweroffable","detail":"Cannot power off a terminated or failed box"}}`))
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

	box, err := c.PoweroffSandbox(ctx, "box_pwr1")
	if err != nil || box.Id != "box_pwr1" || box.State != "powering_off" {
		t.Fatalf("PoweroffSandbox = %+v, %v", box, err)
	}

	off, err := c.WaitUntilPoweredOff(ctx, "box_pwr1")
	if err != nil || off.State != "powered_off" || waitCalls != 1 {
		t.Fatalf("WaitUntilPoweredOff = %+v, %v (waitCalls=%d)", off, err, waitCalls)
	}

	if _, err := c.PoweroffSandbox(ctx, "box_terminated"); err == nil {
		t.Fatal("expected 409 conflict error")
	} else {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
			t.Fatalf("expected 409 APIError, got %T %v", err, err)
		}
	}

	if _, err := c.PoweroffSandbox(ctx, ".."); err == nil {
		t.Fatal("expected invalid sandbox_id error")
	}
}
