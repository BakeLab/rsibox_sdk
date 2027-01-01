package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSnapshotsCLIAndBoxCreateSnapshot(t *testing.T) {
	var (
		gotCreateSnapBody map[string]any
		gotCreateBoxBody  map[string]any
		deleteCount       int
		listEmpty         bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/boxes/box_abc123/snapshots":
			if err := json.NewDecoder(r.Body).Decode(&gotCreateSnapBody); err != nil {
				t.Fatalf("decode create snapshot body: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "snp_0123456789abcdef0123",
				"name":            gotCreateSnapBody["name"],
				"state":           "creating",
				"size_bytes":      0,
				"billed_gib":      0,
				"virtual_disk_mb": 51200,
				"arch":            "x86_64",
				"gpu_vendor":      "nvidia",
				"gpu_model":       "RTX 5090",
				"source_box_id":   "box_abc123",
				"region":          "us-west",
				"created_at":      1700000000000,
				"ready_at":        nil,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/snapshots":
			if r.URL.Query().Get("project") != "research" {
				t.Fatalf("expected project=research on list, got %q", r.URL.RawQuery)
			}
			if listEmpty {
				_, _ = w.Write([]byte(`{"items":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"snp_0123456789abcdef0123","name":"pre-train-v1","state":"ready","size_bytes":2147483648,"billed_gib":2,"virtual_disk_mb":51200,"arch":"x86_64","gpu_vendor":"nvidia","gpu_model":"RTX 5090","source_box_id":"box_abc123","region":"us-west","created_at":1700000000000,"ready_at":1700000010000}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/snapshots/snp_0123456789abcdef0123":
			if r.URL.Query().Get("project") != "research" {
				t.Fatalf("expected project=research on get, got %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"id":"snp_0123456789abcdef0123","name":"pre-train-v1","state":"ready","size_bytes":2147483648,"billed_gib":2,"virtual_disk_mb":51200,"arch":"x86_64","gpu_vendor":"nvidia","gpu_model":"RTX 5090","source_box_id":"box_abc123","region":"us-west","created_at":1700000000000,"ready_at":1700000010000}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/snapshots/snp_0123456789abcdef0123":
			if r.URL.Query().Get("project") != "research" {
				t.Fatalf("expected project=research on delete, got %q", r.URL.RawQuery)
			}
			deleteCount++
			_, _ = w.Write([]byte(`{"ok":true,"id":"snp_0123456789abcdef0123","deleted_at":1700000020000}`))
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/sandboxes":
			if err := json.NewDecoder(r.Body).Decode(&gotCreateBoxBody); err != nil {
				t.Fatalf("decode create sandbox body: %v", err)
			}
			_, _ = w.Write([]byte(`{"id":"box_restored","name":"restored","state":"requested","network":"gateway","allowed_hosts":[],"created_ms":1700000030000,"spec":{"runtime":"sandbox-vm","cpu":{"vcpus":4,"memory_mb":8192},"disk_mb":51200,"network":"gateway"}}`))
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	t.Setenv("RSIBOX_API_URL", srv.URL)
	t.Setenv("RSIBOX_API_KEY", testAPIKey)
	t.Setenv("RSIBOX_PROJECT", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := runCLI(t, args...)
		if err != nil {
			t.Fatalf("run %v failed: %v\nstderr: %s", args, err, stderr)
		}
		return stdout
	}

	// 1. box snapshot with --name
	out := run("box", "snapshot", "box_abc123", "--name", "pre-train-v1")
	if !strings.Contains(out, "snp_0123456789abcdef0123") || !strings.Contains(out, "pre-train-v1") || !strings.Contains(out, "creating") {
		t.Fatalf("unexpected box snapshot output:\n%s", out)
	}
	if gotCreateSnapBody["name"] != "pre-train-v1" {
		t.Fatalf("unexpected create snapshot body: %#v", gotCreateSnapBody)
	}

	// 2. box snapshot with positional name + --json
	jsonOut := run("box", "snapshot", "box_abc123", "pre-train-v2", "--json")
	var snapJSON map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &snapJSON); err != nil || snapJSON["name"] != "pre-train-v2" {
		t.Fatalf("unexpected box snapshot --json output:\n%s (err=%v)", jsonOut, err)
	}

	// 3. box snapshot validation errors
	if _, _, err := runCLI(t, "box", "snapshot", "box_abc123"); err == nil {
		t.Fatal("expected error when snapshot name is omitted")
	}
	if _, _, err := runCLI(t, "box", "snapshot", "box_abc123", "pos-name", "--name", "flag-name"); err == nil {
		t.Fatal("expected error when both positional name and --name are provided")
	}

	// 4. snapshots list + aliases + --json + empty list
	for _, listArgs := range [][]string{
		{"--project", "research", "snapshots", "list"},
		{"--project", "research", "snapshots", "ls"},
		{"--project", "research", "snapshot", "ls"},
		{"--project", "research", "snap", "list"},
	} {
		listOut := run(listArgs...)
		if !strings.Contains(listOut, "snp_0123456789abcdef0123") || !strings.Contains(listOut, "2.0 GiB") || !strings.Contains(listOut, "x86_64") {
			t.Fatalf("unexpected list output for %v:\n%s", listArgs, listOut)
		}
	}
	listJSONOut := run("--project", "research", "snapshots", "list", "--json")
	var listed map[string]any
	if err := json.Unmarshal([]byte(listJSONOut), &listed); err != nil {
		t.Fatalf("unexpected snapshots list --json output:\n%s (err=%v)", listJSONOut, err)
	}
	listEmpty = true
	if emptyOut := run("--project", "research", "snapshots", "list"); !strings.Contains(emptyOut, "No snapshots found") {
		t.Fatalf("unexpected empty list output:\n%s", emptyOut)
	}
	listEmpty = false

	// 5. snapshots get + --json
	getOut := run("--project", "research", "snapshots", "get", "snp_0123456789abcdef0123")
	if !strings.Contains(getOut, "snp_0123456789abcdef0123") || !strings.Contains(getOut, "2 GiB") || !strings.Contains(getOut, "RTX 5090") {
		t.Fatalf("unexpected get output:\n%s", getOut)
	}
	getJSONOut := run("--project", "research", "snapshots", "get", "snp_0123456789abcdef0123", "--json")
	var gotSnap map[string]any
	if err := json.Unmarshal([]byte(getJSONOut), &gotSnap); err != nil || gotSnap["id"] != "snp_0123456789abcdef0123" {
		t.Fatalf("unexpected get --json output:\n%s (err=%v)", getJSONOut, err)
	}

	// 6. snapshots delete with interactive prompt: decline cancels without API call
	{
		cmd := newRootCmd()
		var stdout, stderr bytes.Buffer
		cmd.SetIn(strings.NewReader("n\n"))
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--project", "research", "snapshots", "delete", "snp_0123456789abcdef0123"})
		if err := cmd.Execute(); err == nil {
			t.Fatal("expected cancellation error when declining delete prompt")
		}
		if deleteCount != 0 {
			t.Fatalf("expected 0 delete calls on declined prompt, got %d", deleteCount)
		}
	}

	// 7. snapshots delete with interactive prompt: confirm 'y' succeeds
	{
		cmd := newRootCmd()
		var stdout, stderr bytes.Buffer
		cmd.SetIn(strings.NewReader("y\n"))
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--project", "research", "snapshots", "delete", "snp_0123456789abcdef0123"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("confirmed delete failed: %v\nstderr: %s", err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Deleted snapshot snp_0123456789abcdef0123") || deleteCount != 1 {
			t.Fatalf("unexpected confirmed delete stdout=%q count=%d", stdout.String(), deleteCount)
		}
	}

	// 8. snapshots delete --yes and rm alias + --json
	delOut := run("--project", "research", "snapshots", "rm", "snp_0123456789abcdef0123", "--yes")
	if !strings.Contains(delOut, "Deleted snapshot snp_0123456789abcdef0123") || deleteCount != 2 {
		t.Fatalf("unexpected rm --yes output=%q count=%d", delOut, deleteCount)
	}
	delJSONOut := run("--project", "research", "snapshots", "delete", "snp_0123456789abcdef0123", "--yes", "--json")
	var delJSON map[string]any
	if err := json.Unmarshal([]byte(delJSONOut), &delJSON); err != nil || delJSON["ok"] != true || deleteCount != 3 {
		t.Fatalf("unexpected delete --yes --json output:\n%s (err=%v, count=%d)", delJSONOut, err, deleteCount)
	}

	// 9. box create --snapshot
	createOut := run("box", "create", "--name", "restored", "--snapshot", "snp_0123456789abcdef0123", "--no-wait")
	if !strings.Contains(createOut, "box_restored") {
		t.Fatalf("unexpected box create --snapshot output:\n%s", createOut)
	}
	if gotCreateBoxBody["snapshot_id"] != "snp_0123456789abcdef0123" {
		t.Fatalf("expected snapshot_id in create sandbox body, got %#v", gotCreateBoxBody)
	}
	if _, _, err := runCLI(t, "box", "create", "--snapshot", "bad_id", "--no-wait"); err == nil {
		t.Fatal("expected error for invalid --snapshot ID")
	}
}

func TestBoxPoweroffCLI(t *testing.T) {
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
		default:
			t.Fatalf("unexpected %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	t.Setenv("RSIBOX_API_URL", srv.URL)
	t.Setenv("RSIBOX_API_KEY", testAPIKey)
	t.Setenv("RSIBOX_PROJECT", "research")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	// Immediate poweroff without --wait.
	out, stderr, err := runCLI(t, "box", "poweroff", "box_pwr1")
	if err != nil {
		t.Fatalf("box poweroff failed: %v\nstderr: %s", err, stderr)
	}
	if strings.TrimSpace(out) != "box_pwr1\tpowering_off" {
		t.Fatalf("unexpected box poweroff output: %q", out)
	}
	if waitCalls != 0 {
		t.Fatalf("expected 0 wait calls without --wait, got %d", waitCalls)
	}

	// Poweroff with --wait --json.
	jsonOut, stderr, err := runCLI(t, "box", "poweroff", "box_pwr1", "--wait", "--json")
	if err != nil {
		t.Fatalf("box poweroff --wait --json failed: %v\nstderr: %s", err, stderr)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil || parsed["id"] != "box_pwr1" || parsed["state"] != "powered_off" {
		t.Fatalf("unexpected box poweroff --wait --json output:\n%s (err=%v)", jsonOut, err)
	}
	if waitCalls != 1 {
		t.Fatalf("expected 1 wait call with --wait, got %d", waitCalls)
	}

	// Help text explains retention for snapshots vs stop.
	helpOut, _, err := runCLI(t, "box", "poweroff", "--help")
	if err != nil {
		t.Fatalf("box poweroff --help failed: %v", err)
	}
	if !strings.Contains(helpOut, "snapshot") || !strings.Contains(helpOut, "stop") {
		t.Fatalf("expected poweroff help text to explain snapshot vs stop:\n%s", helpOut)
	}
}
