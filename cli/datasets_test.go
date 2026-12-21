package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BakeLab/inf_rsibox_sdk/go/gen"
)

func TestDatasetsCLICommands(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/datasets/import":
			var req gen.ImportDatasetRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode import body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			version := "v1"
			if req.Version != nil {
				version = *req.Version
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{
				"dataset": {
					"id": "ds_01",
					"team_id": "team_1",
					"name": "`+req.Name+`",
					"visibility": "private",
					"source_type": "`+string(req.SourceType)+`",
					"source_uri": "`+req.SourceUri+`",
					"size_bytes": 0,
					"status": "pending",
					"created_at": 1700000000000,
					"updated_at": 1700000000000,
					"deleted_at": null
				},
				"version": {
					"id": "dsv_01",
					"dataset_id": "ds_01",
					"version": "`+version+`",
					"digest": null,
					"size_bytes": 0,
					"status": "pending",
					"created_at": 1700000000000,
					"ready_at": null
				},
				"import_job": {
					"id": "dij_01",
					"dataset_id": "ds_01",
					"version_id": "dsv_01",
					"team_id": "team_1",
					"source_type": "`+string(req.SourceType)+`",
					"source_uri": "`+req.SourceUri+`",
					"status": "queued",
					"error_message": null,
					"billed_cents": 0,
					"created_at": 1700000000000,
					"updated_at": 1700000000000
				}
			}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/datasets":
			_, _ = io.WriteString(w, `{
				"items": [
					{
						"id": "ds_01",
						"team_id": "team_1",
						"name": "fineweb-edu",
						"visibility": "private",
						"source_type": "huggingface",
						"source_uri": "HuggingFaceFW/fineweb-edu",
						"size_bytes": 2147483648,
						"status": "ready",
						"created_at": 1700000000000,
						"updated_at": 1700000001000,
						"deleted_at": null
					}
				],
				"storage": {
					"used_bytes": 2147483648,
					"free_tier_bytes": 107374182400,
					"billable_overage_bytes": 0
				}
			}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/datasets/ds_01":
			_, _ = io.WriteString(w, `{
				"dataset": {
					"id": "ds_01",
					"team_id": "team_1",
					"name": "fineweb-edu",
					"visibility": "private",
					"source_type": "huggingface",
					"source_uri": "HuggingFaceFW/fineweb-edu",
					"size_bytes": 2147483648,
					"status": "ready",
					"created_at": 1700000000000,
					"updated_at": 1700000001000,
					"deleted_at": null
				},
				"versions": [
					{
						"id": "dsv_01",
						"dataset_id": "ds_01",
						"version": "v2",
						"digest": "sha256:deadbeef",
						"size_bytes": 2147483648,
						"status": "ready",
						"created_at": 1700000000000,
						"ready_at": 1700000001000
					}
				],
				"latest_import_job": {
					"id": "dij_01",
					"dataset_id": "ds_01",
					"version_id": "dsv_01",
					"team_id": "team_1",
					"source_type": "huggingface",
					"source_uri": "HuggingFaceFW/fineweb-edu",
					"status": "succeeded",
					"error_message": null,
					"billed_cents": 0,
					"created_at": 1700000000000,
					"updated_at": 1700000001000
				}
			}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/datasets/ds_01":
			_, _ = io.WriteString(w, `{"id":"ds_01","deleted":true,"deleted_at":1700000002000}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not_found","message":"Dataset not found"}`)
		}
	}))
	defer server.Close()

	setupCLIEnv(t, server.URL, testAPIKey)

	out, _, err := runCLI(t, "datasets", "import", "fineweb-edu", "--source-type", "huggingface", "--source-uri", "HuggingFaceFW/fineweb-edu", "--version", "v2")
	if err != nil {
		t.Fatalf("datasets import: %v", err)
	}
	if !strings.Contains(out, "ds_01") || !strings.Contains(out, "dij_01") || !strings.Contains(out, "v2") {
		t.Fatalf("unexpected import output:\n%s", out)
	}

	out, _, err = runCLI(t, "datasets", "import", "fineweb-edu", "--source-type", "invalid", "--source-uri", "HuggingFaceFW/fineweb-edu")
	if err == nil || !strings.Contains(err.Error(), "--source-type") {
		t.Fatalf("expected --source-type validation error, got out=%q err=%v", out, err)
	}

	out, _, err = runCLI(t, "datasets", "list")
	if err != nil {
		t.Fatalf("datasets list: %v", err)
	}
	if !strings.Contains(out, "ds_01") || !strings.Contains(out, "fineweb-edu") || !strings.Contains(out, "2.00 GiB / 100.00 GiB free tier") {
		t.Fatalf("unexpected list output:\n%s", out)
	}

	out, _, err = runCLI(t, "datasets", "list", "--json")
	if err != nil {
		t.Fatalf("datasets list --json: %v", err)
	}
	if !strings.Contains(out, `"billable_overage_bytes": 0`) {
		t.Fatalf("unexpected list json output:\n%s", out)
	}

	out, _, err = runCLI(t, "datasets", "get", "ds_01")
	if err != nil {
		t.Fatalf("datasets get: %v", err)
	}
	if !strings.Contains(out, "ds_01") || !strings.Contains(out, "dsv_01") || !strings.Contains(out, "dij_01") || !strings.Contains(out, "sha256:deadbeef") {
		t.Fatalf("unexpected get output:\n%s", out)
	}

	out, _, err = runCLI(t, "datasets", "rm", "ds_01")
	if err != nil {
		t.Fatalf("datasets rm: %v", err)
	}
	if !strings.Contains(out, "Deleted dataset ds_01") {
		t.Fatalf("unexpected rm output:\n%s", out)
	}

	out, _, err = runCLI(t, "datasets", "rm", "ds_01", "--json")
	if err != nil {
		t.Fatalf("datasets rm --json: %v", err)
	}
	if !strings.Contains(out, `"deleted": true`) {
		t.Fatalf("unexpected rm json output:\n%s", out)
	}
}
