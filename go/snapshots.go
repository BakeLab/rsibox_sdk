package rsibox

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// ── Snapshots (/v1/boxes/{id}/snapshots, /v1/snapshots*) ────────────────────

// Snapshot represents a user-facing sandbox disk snapshot.
type Snapshot struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	State         string  `json:"state"`
	SizeBytes     int64   `json:"size_bytes"`
	BilledGiB     int     `json:"billed_gib"`
	VirtualDiskMB int64   `json:"virtual_disk_mb"`
	Arch          string  `json:"arch"`
	GPUVendor     *string `json:"gpu_vendor,omitempty"`
	GPUModel      *string `json:"gpu_model,omitempty"`
	SourceBoxID   *string `json:"source_box_id,omitempty"`
	Region        *string `json:"region,omitempty"`
	CreatedAt     int64   `json:"created_at"`
	ReadyAt       *int64  `json:"ready_at,omitempty"`
}

// SnapshotListResponse is returned by GET /v1/snapshots.
type SnapshotListResponse struct {
	Items []Snapshot `json:"items"`
}

// CreateSnapshotRequest is the request body for POST /v1/boxes/{id}/snapshots.
type CreateSnapshotRequest struct {
	Name string `json:"name"`
}

// DeleteSnapshotResponse is returned by DELETE /v1/snapshots/{id}.
type DeleteSnapshotResponse struct {
	OK        bool  `json:"ok"`
	ID        string `json:"id"`
	DeletedAt int64 `json:"deleted_at,omitempty"`
}

// SnapshotOptions configures optional query parameters for snapshot operations.
type SnapshotOptions struct {
	Project string
}

func snapshotProject(opts *SnapshotOptions) string {
	if opts == nil {
		return ""
	}
	return opts.Project
}

// CreateBoxSnapshot calls POST /v1/boxes/{box_id}/snapshots (HTTP 202 Accepted).
func (c *Client) CreateBoxSnapshot(ctx context.Context, boxID string, req CreateSnapshotRequest) (Snapshot, error) {
	if err := validatePathSegment(boxID, "box_id"); err != nil {
		return Snapshot{}, err
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return Snapshot{}, errors.New("name is required")
	}
	var out Snapshot
	path := "/v1/boxes/" + url.PathEscape(boxID) + "/snapshots"
	err := c.doJSONWithRetry(ctx, http.MethodPost, path, nil, req, &out, false, "", 0, false)
	return out, err
}

// ListSnapshots calls GET /v1/snapshots.
func (c *Client) ListSnapshots(ctx context.Context, opts *SnapshotOptions) (SnapshotListResponse, error) {
	var out SnapshotListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/snapshots", c.projectQuery(snapshotProject(opts)), nil, &out, false, "", 0)
	return out, err
}

// GetSnapshot calls GET /v1/snapshots/{snapshot_id}.
func (c *Client) GetSnapshot(ctx context.Context, snapshotID string, opts *SnapshotOptions) (Snapshot, error) {
	if err := validatePathSegment(snapshotID, "snapshot_id"); err != nil {
		return Snapshot{}, err
	}
	var out Snapshot
	path := "/v1/snapshots/" + url.PathEscape(snapshotID)
	err := c.doJSON(ctx, http.MethodGet, path, c.projectQuery(snapshotProject(opts)), nil, &out, false, "", 0)
	return out, err
}

// DeleteSnapshot calls DELETE /v1/snapshots/{snapshot_id}.
func (c *Client) DeleteSnapshot(ctx context.Context, snapshotID string, opts *SnapshotOptions) (DeleteSnapshotResponse, error) {
	if err := validatePathSegment(snapshotID, "snapshot_id"); err != nil {
		return DeleteSnapshotResponse{}, err
	}
	var out DeleteSnapshotResponse
	path := "/v1/snapshots/" + url.PathEscape(snapshotID)
	err := c.doJSON(ctx, http.MethodDelete, path, c.projectQuery(snapshotProject(opts)), nil, &out, false, "", 0)
	return out, err
}
