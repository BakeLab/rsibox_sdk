package rsibox

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// ── Volumes (/v1/volumes*) — 4 operations ───────────────────────────────────

// VolumeAttachment describes an active sandbox mount of a persistent regional volume.
type VolumeAttachment struct {
	VolumeID   string `json:"volume_id"`
	SandboxID  string `json:"sandbox_id"`
	MountPath  string `json:"mount_path"`
	ReadOnly   bool   `json:"read_only"`
	Generation int64  `json:"generation,omitempty"`
	AttachedMs int64  `json:"attached_ms,omitempty"`
}

// Volume represents a user-facing persistent regional volume.
type Volume struct {
	ID          string             `json:"id"`
	Name        *string            `json:"name,omitempty"`
	SizeGiB     int                `json:"size_gib"`
	Region      *string            `json:"region,omitempty"`
	ReadOnly    bool               `json:"read_only,omitempty"`
	State       string             `json:"state,omitempty"`
	Generation  int64              `json:"generation,omitempty"`
	CreatedMs   int64              `json:"created_ms"`
	UpdatedMs   int64              `json:"updated_ms,omitempty"`
	Attachments []VolumeAttachment `json:"attachments,omitempty"`
}

// VolumeListResponse is returned by GET /v1/volumes.
type VolumeListResponse struct {
	Items []Volume `json:"items"`
}

// CreateVolumeRequest is the request body for POST /v1/volumes.
type CreateVolumeRequest struct {
	Name     string `json:"name"`
	SizeGiB  int    `json:"size_gib"`
	Region   string `json:"region,omitempty"`
	ReadOnly *bool  `json:"read_only,omitempty"`
	Project  string `json:"project,omitempty"`
}

// DeleteVolumeResponse is returned by DELETE /v1/volumes/{id}.
type DeleteVolumeResponse struct {
	OK         bool   `json:"ok"`
	ID         string `json:"id"`
	ReleasedMs int64  `json:"released_ms,omitempty"`
}

func (c *Client) projectQuery(explicit string) url.Values {
	slug := strings.TrimSpace(explicit)
	if slug == "" {
		slug = c.project
	}
	if slug == "" {
		return nil
	}
	return url.Values{"project": {slug}}
}

// ListVolumes calls GET /v1/volumes. Pass a non-empty projectSlug to override the client default project.
func (c *Client) ListVolumes(ctx context.Context, projectSlug string) (VolumeListResponse, error) {
	var out VolumeListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/volumes", c.projectQuery(projectSlug), nil, &out, false, "", 0)
	return out, err
}

// CreateVolume calls POST /v1/volumes.
func (c *Client) CreateVolume(ctx context.Context, req CreateVolumeRequest) (Volume, error) {
	if strings.TrimSpace(req.Project) == "" && c.project != "" {
		req.Project = c.project
	}
	var out Volume
	err := c.doJSONWithRetry(ctx, http.MethodPost, "/v1/volumes", c.projectQuery(req.Project), req, &out, false, "", 0, false)
	return out, err
}

// GetVolume calls GET /v1/volumes/{volume_id}. Pass a non-empty projectSlug to override the client default project.
func (c *Client) GetVolume(ctx context.Context, volumeID, projectSlug string) (Volume, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return Volume{}, err
	}
	var out Volume
	path := "/v1/volumes/" + url.PathEscape(volumeID)
	err := c.doJSON(ctx, http.MethodGet, path, c.projectQuery(projectSlug), nil, &out, false, "", 0)
	return out, err
}

// DeleteVolume calls DELETE /v1/volumes/{volume_id}. Pass a non-empty projectSlug to override the client default project.
func (c *Client) DeleteVolume(ctx context.Context, volumeID, projectSlug string) (DeleteVolumeResponse, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return DeleteVolumeResponse{}, err
	}
	var out DeleteVolumeResponse
	path := "/v1/volumes/" + url.PathEscape(volumeID)
	err := c.doJSON(ctx, http.MethodDelete, path, c.projectQuery(projectSlug), nil, &out, false, "", 0)
	return out, err
}
