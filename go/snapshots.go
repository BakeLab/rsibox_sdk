package rsibox

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

// ── Snapshots (/v1/boxes/{id}/snapshots, /v1/snapshots*) ────────────────────

// Snapshot represents a user-facing sandbox disk snapshot.
type Snapshot = gen.Snapshot

// SnapshotListResponse is returned by GET /v1/snapshots.
type SnapshotListResponse = gen.SnapshotListResponse

// CreateSnapshotRequest is the request body for POST /v1/boxes/{id}/snapshots.
type CreateSnapshotRequest = gen.CreateSnapshotRequest

// DeleteSnapshotResponse is returned by DELETE /v1/snapshots/{id}.
type DeleteSnapshotResponse = gen.DeleteSnapshotResponse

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
