package rsibox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// VolumeFileChunkSize is the maximum per-request chunk size (32 MiB) used when uploading volume files.
const VolumeFileChunkSize int64 = 32 << 20

// ── Volumes (/v1/volumes*) ──────────────────────────────────────────────────

// VolumeAttachment describes an active sandbox mount of a persistent regional volume.
type VolumeAttachment struct {
	MountPath  string `json:"mount_path"`
	ReadOnly   bool   `json:"read_only"`
	AttachedMs int64  `json:"attached_ms,omitempty"`
}

// Volume represents a user-facing persistent regional volume.
type Volume struct {
	ID             string             `json:"id"`
	Name           *string            `json:"name,omitempty"`
	Kind           string             `json:"kind,omitempty"`
	SizeGiB        int                `json:"size_gib"`
	UsedBytes      *int64             `json:"used_bytes,omitempty"`
	AvailableBytes *int64             `json:"available_bytes,omitempty"`
	Region         *string            `json:"region,omitempty"`
	ReadOnly       bool               `json:"read_only,omitempty"`
	State          string             `json:"state,omitempty"`
	Generation     int64              `json:"generation,omitempty"`
	CreatedMs      int64              `json:"created_ms"`
	UpdatedMs      int64              `json:"updated_ms,omitempty"`
	Attachments    []VolumeAttachment `json:"attachments,omitempty"`
}

// VolumeListResponse is returned by GET /v1/volumes.
type VolumeListResponse struct {
	Items []Volume `json:"items"`
}

// CreateVolumeRequest is the request body for POST /v1/volumes.
type CreateVolumeRequest struct {
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"`
	SizeGiB  int    `json:"size_gib"`
	Region   string `json:"region,omitempty"`
	ReadOnly *bool  `json:"read_only,omitempty"`
	Project  string `json:"project,omitempty"`
}

// ResizeVolumeRequest is the request body for PATCH /v1/volumes/{id}.
type ResizeVolumeRequest struct {
	SizeGiB int    `json:"size_gib"`
	Project string `json:"project,omitempty"`
}

// DeleteVolumeResponse is returned by DELETE /v1/volumes/{id}.
type DeleteVolumeResponse struct {
	OK         bool   `json:"ok"`
	ID         string `json:"id"`
	ReleasedMs int64  `json:"released_ms,omitempty"`
}

// VolumeFileEntry describes a file or directory inside a persistent volume.
type VolumeFileEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path,omitempty"`
	Type    string `json:"type"`
	Size    int64  `json:"size,omitempty"`
	Mode    string `json:"mode,omitempty"`
	MtimeMs int64  `json:"mtime_ms,omitempty"`
}

// VolumeFileListResponse is returned by GET /v1/volumes/{id}/files.
type VolumeFileListResponse struct {
	Path  string            `json:"path"`
	Items []VolumeFileEntry `json:"items"`
}

// VolumeFileWriteResponse is returned by PUT /v1/volumes/{id}/files.
type VolumeFileWriteResponse struct {
	OK     bool   `json:"ok,omitempty"`
	Path   string `json:"path,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	Size   int64  `json:"size,omitempty"`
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

func (c *Client) volumeQuery(extra map[string]string) url.Values {
	q := c.projectQuery("")
	if q == nil {
		q = url.Values{}
	}
	for k, v := range extra {
		q.Set(k, v)
	}
	if len(q) == 0 {
		return nil
	}
	return q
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

// ResizeVolume calls PATCH /v1/volumes/{volume_id}.
func (c *Client) ResizeVolume(ctx context.Context, volumeID string, req ResizeVolumeRequest) (Volume, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return Volume{}, err
	}
	if req.SizeGiB < 1 {
		return Volume{}, errors.New("size_gib must be >= 1")
	}
	if strings.TrimSpace(req.Project) == "" && c.project != "" {
		req.Project = c.project
	}
	var out Volume
	path := "/v1/volumes/" + url.PathEscape(volumeID)
	err := c.doJSONWithRetry(ctx, http.MethodPatch, path, c.projectQuery(req.Project), req, &out, false, "", 0, false)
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

// ListVolumeFiles calls GET /v1/volumes/{volume_id}/files?path=<relPath>.
func (c *Client) ListVolumeFiles(ctx context.Context, volumeID, relPath string) (VolumeFileListResponse, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return VolumeFileListResponse{}, err
	}
	var out VolumeFileListResponse
	path := "/v1/volumes/" + url.PathEscape(volumeID) + "/files"
	q := c.volumeQuery(map[string]string{"path": relPath})
	err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out, false, "", 0)
	return out, err
}

// DownloadVolumeFile calls GET /v1/volumes/{volume_id}/files?path=<relPath>&download=1
// and returns the streaming response body. Callers must close the returned io.ReadCloser.
func (c *Client) DownloadVolumeFile(ctx context.Context, volumeID, relPath string) (io.ReadCloser, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(relPath) == "" {
		return nil, errors.New("path is required")
	}
	q := c.volumeQuery(map[string]string{
		"path":     relPath,
		"download": "1",
	})
	target := c.baseURL + "/v1/volumes/" + url.PathEscape(volumeID) + "/files?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", userAgent)

	res, err := c.streamHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		apiErr := parseAPIError(res, "")
		_ = res.Body.Close()
		return nil, apiErr
	}
	return res.Body, nil
}

// UploadVolumeFile calls PUT /v1/volumes/{volume_id}/files?path=<relPath>&offset=<offset>.
func (c *Client) UploadVolumeFile(ctx context.Context, volumeID, relPath string, offset int64, r io.Reader) (VolumeFileWriteResponse, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return VolumeFileWriteResponse{}, err
	}
	if strings.TrimSpace(relPath) == "" {
		return VolumeFileWriteResponse{}, errors.New("path is required")
	}
	if offset < 0 {
		return VolumeFileWriteResponse{}, errors.New("offset must be >= 0")
	}
	q := c.volumeQuery(map[string]string{
		"path":   relPath,
		"offset": strconv.FormatInt(offset, 10),
	})
	target := c.baseURL + "/v1/volumes/" + url.PathEscape(volumeID) + "/files?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, r)
	if err != nil {
		return VolumeFileWriteResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", userAgent)

	res, err := c.streamHTTPClient().Do(req)
	if err != nil {
		return VolumeFileWriteResponse{}, err
	}
	defer func() {
		_, _ = io.CopyN(io.Discard, res.Body, 4096)
		_ = res.Body.Close()
	}()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return VolumeFileWriteResponse{}, parseAPIError(res, "")
	}
	var out VolumeFileWriteResponse
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return VolumeFileWriteResponse{}, err
	}
	return out, nil
}

// UploadVolumeFileChunked streams r to relPath in chunks of at most chunkSize bytes
// (defaults to VolumeFileChunkSize = 32 MiB when chunkSize <= 0) using offset-based PUTs.
func (c *Client) UploadVolumeFileChunked(ctx context.Context, volumeID, relPath string, r io.Reader, chunkSize int64) (int64, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return 0, err
	}
	if strings.TrimSpace(relPath) == "" {
		return 0, errors.New("path is required")
	}
	if chunkSize <= 0 {
		chunkSize = VolumeFileChunkSize
	}
	var offset int64
	for {
		chunk, err := io.ReadAll(io.LimitReader(r, chunkSize))
		if err != nil {
			return offset, err
		}
		if len(chunk) == 0 {
			if offset == 0 {
				if _, err := c.UploadVolumeFile(ctx, volumeID, relPath, 0, bytes.NewReader(nil)); err != nil {
					return 0, err
				}
			}
			return offset, nil
		}
		if _, err := c.UploadVolumeFile(ctx, volumeID, relPath, offset, bytes.NewReader(chunk)); err != nil {
			return offset, err
		}
		offset += int64(len(chunk))
		if int64(len(chunk)) < chunkSize {
			return offset, nil
		}
	}
}

// MkdirVolume calls POST /v1/volumes/{volume_id}/mkdir.
func (c *Client) MkdirVolume(ctx context.Context, volumeID, relPath string) error {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return err
	}
	if strings.TrimSpace(relPath) == "" {
		return errors.New("path is required")
	}
	path := "/v1/volumes/" + url.PathEscape(volumeID) + "/mkdir"
	body := struct {
		Path string `json:"path"`
	}{Path: relPath}
	return c.doJSONWithRetry(ctx, http.MethodPost, path, c.projectQuery(""), body, nil, false, "", 0, false)
}

// RenameVolumeFile calls POST /v1/volumes/{volume_id}/rename.
func (c *Client) RenameVolumeFile(ctx context.Context, volumeID, from, to string) error {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return err
	}
	if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
		return errors.New("from and to paths are required")
	}
	path := "/v1/volumes/" + url.PathEscape(volumeID) + "/rename"
	body := struct {
		From string `json:"from"`
		To   string `json:"to"`
	}{From: from, To: to}
	return c.doJSONWithRetry(ctx, http.MethodPost, path, c.projectQuery(""), body, nil, false, "", 0, false)
}

// DeleteVolumeFile calls DELETE /v1/volumes/{volume_id}/files?path=<relPath>&recursive=<recursive>.
func (c *Client) DeleteVolumeFile(ctx context.Context, volumeID, relPath string, recursive bool) error {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return err
	}
	if strings.TrimSpace(relPath) == "" {
		return errors.New("path is required")
	}
	path := "/v1/volumes/" + url.PathEscape(volumeID) + "/files"
	q := c.volumeQuery(map[string]string{
		"path":      relPath,
		"recursive": strconv.FormatBool(recursive),
	})
	return c.doJSON(ctx, http.MethodDelete, path, q, nil, nil, false, "", 0)
}
