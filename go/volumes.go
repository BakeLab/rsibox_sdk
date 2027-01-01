package rsibox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	Path      string            `json:"path"`
	Entries   []VolumeFileEntry `json:"entries"`
	Truncated bool              `json:"truncated,omitempty"`
}

// VolumeFileWriteResponse is returned by PUT /v1/volumes/{id}/files.
type VolumeFileWriteResponse struct {
	OK     bool   `json:"ok,omitempty"`
	Path   string `json:"path,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

// UploadVolumeFileOptions configures optional staging and precondition parameters
// for PUT /v1/volumes/{volume_id}/files.
type UploadVolumeFileOptions struct {
	// UploadID identifies a staged multi-chunk upload session. When non-empty,
	// intermediate chunks are staged (Final=false -> final=0) and atomically
	// promoted to the destination path when Final=true (final=1).
	UploadID string
	// Final marks the final chunk of a staged upload session (only sent when UploadID != "").
	Final bool
	// IfNoneMatch sets the if_none_match query parameter (e.g. "*" to fail with 412
	// Precondition Failed if the destination already exists).
	IfNoneMatch string
	// ExpectedMtimeMs sets the expected_mtime_ms query parameter for optimistic
	// concurrency checks (ignored when 0).
	ExpectedMtimeMs int64
}

func generateVolumeUploadID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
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

func normalizeVolumeRelPath(raw string, allowRoot bool) string {
	p := strings.TrimLeft(strings.TrimSpace(raw), "/")
	if p == "" && allowRoot {
		return "."
	}
	return p
}

// ListVolumeFiles calls GET /v1/volumes/{volume_id}/files?path=<relPath>.
func (c *Client) ListVolumeFiles(ctx context.Context, volumeID, relPath string) (VolumeFileListResponse, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return VolumeFileListResponse{}, err
	}
	var out VolumeFileListResponse
	path := "/v1/volumes/" + url.PathEscape(volumeID) + "/files"
	q := c.volumeQuery(map[string]string{"path": normalizeVolumeRelPath(relPath, true)})
	err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out, false, "", 0)
	return out, err
}

// DownloadVolumeFile calls GET /v1/volumes/{volume_id}/files?path=<relPath>&download=1
// and returns the streaming response body. Callers must close the returned io.ReadCloser.
func (c *Client) DownloadVolumeFile(ctx context.Context, volumeID, relPath string) (io.ReadCloser, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return nil, err
	}
	relPath = normalizeVolumeRelPath(relPath, false)
	if relPath == "" {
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
	if err := c.authorize(req); err != nil {
		return nil, err
	}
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
	return c.UploadVolumeFileWithOptions(ctx, volumeID, relPath, offset, r, UploadVolumeFileOptions{})
}

// UploadVolumeFileWithOptions calls PUT /v1/volumes/{volume_id}/files with optional
// staging (upload_id + final) and precondition (if_none_match, expected_mtime_ms) parameters.
func (c *Client) UploadVolumeFileWithOptions(ctx context.Context, volumeID, relPath string, offset int64, r io.Reader, opts UploadVolumeFileOptions) (VolumeFileWriteResponse, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return VolumeFileWriteResponse{}, err
	}
	relPath = normalizeVolumeRelPath(relPath, false)
	if relPath == "" {
		return VolumeFileWriteResponse{}, errors.New("path is required")
	}
	if offset < 0 {
		return VolumeFileWriteResponse{}, errors.New("offset must be >= 0")
	}
	if opts.ExpectedMtimeMs < 0 {
		return VolumeFileWriteResponse{}, errors.New("expected_mtime_ms must be >= 0")
	}
	params := map[string]string{
		"path":   relPath,
		"offset": strconv.FormatInt(offset, 10),
	}
	if uploadID := strings.TrimSpace(opts.UploadID); uploadID != "" {
		params["upload_id"] = uploadID
		if opts.Final {
			params["final"] = "1"
		} else {
			params["final"] = "0"
		}
	}
	if ifNoneMatch := strings.TrimSpace(opts.IfNoneMatch); ifNoneMatch != "" {
		params["if_none_match"] = ifNoneMatch
	}
	if opts.ExpectedMtimeMs > 0 {
		params["expected_mtime_ms"] = strconv.FormatInt(opts.ExpectedMtimeMs, 10)
	}
	q := c.volumeQuery(params)
	target := c.baseURL + "/v1/volumes/" + url.PathEscape(volumeID) + "/files?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, r)
	if err != nil {
		return VolumeFileWriteResponse{}, err
	}
	if err := c.authorize(req); err != nil {
		return VolumeFileWriteResponse{}, err
	}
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
// (defaults to VolumeFileChunkSize = 32 MiB when chunkSize <= 0). Multi-chunk uploads
// automatically generate a random upload_id and stage chunks (final=0) until the final
// chunk (final=1) atomically promotes the file.
func (c *Client) UploadVolumeFileChunked(ctx context.Context, volumeID, relPath string, r io.Reader, chunkSize int64) (int64, error) {
	return c.UploadVolumeFileChunkedWithOptions(ctx, volumeID, relPath, r, chunkSize, UploadVolumeFileOptions{})
}

// UploadVolumeFileChunkedWithOptions streams r to relPath in chunks of at most chunkSize
// bytes with optional upload preconditions. Multi-chunk uploads automatically generate a
// random upload_id (unless opts.UploadID is already set) and send final=0 on intermediate
// chunks and final=1 on the final chunk.
func (c *Client) UploadVolumeFileChunkedWithOptions(ctx context.Context, volumeID, relPath string, r io.Reader, chunkSize int64, opts UploadVolumeFileOptions) (int64, error) {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return 0, err
	}
	relPath = normalizeVolumeRelPath(relPath, false)
	if relPath == "" {
		return 0, errors.New("path is required")
	}
	if opts.ExpectedMtimeMs < 0 {
		return 0, errors.New("expected_mtime_ms must be >= 0")
	}
	if chunkSize <= 0 {
		chunkSize = VolumeFileChunkSize
	}

	var (
		offset   int64
		carry    []byte
		uploadID = strings.TrimSpace(opts.UploadID)
	)
	for {
		need := chunkSize + 1 - int64(len(carry))
		more, err := io.ReadAll(io.LimitReader(r, need))
		if err != nil {
			return offset, err
		}
		buf := more
		if len(carry) > 0 {
			buf = make([]byte, len(carry)+len(more))
			copy(buf, carry)
			copy(buf[len(carry):], more)
			carry = nil
		}

		if len(buf) == 0 {
			if offset == 0 {
				callOpts := opts
				callOpts.UploadID = uploadID
				if uploadID != "" {
					callOpts.Final = true
				}
				if _, err := c.UploadVolumeFileWithOptions(ctx, volumeID, relPath, 0, bytes.NewReader(nil), callOpts); err != nil {
					return 0, err
				}
			}
			return offset, nil
		}

		hasMore := int64(len(buf)) > chunkSize
		chunk := buf
		if hasMore {
			chunk = buf[:chunkSize]
			carry = buf[chunkSize:]
			if uploadID == "" {
				id, err := generateVolumeUploadID()
				if err != nil {
					return offset, err
				}
				uploadID = id
			}
		}

		callOpts := opts
		callOpts.UploadID = uploadID
		if uploadID != "" {
			callOpts.Final = !hasMore
		}
		if _, err := c.UploadVolumeFileWithOptions(ctx, volumeID, relPath, offset, bytes.NewReader(chunk), callOpts); err != nil {
			return offset, err
		}
		offset += int64(len(chunk))
		if !hasMore {
			return offset, nil
		}
	}
}

// MkdirVolume calls POST /v1/volumes/{volume_id}/mkdir.
func (c *Client) MkdirVolume(ctx context.Context, volumeID, relPath string) error {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return err
	}
	relPath = normalizeVolumeRelPath(relPath, false)
	if relPath == "" {
		return errors.New("path is required")
	}
	path := "/v1/volumes/" + url.PathEscape(volumeID) + "/mkdir"
	body := struct {
		Path string `json:"path"`
	}{Path: relPath}
	return c.doJSONWithRetry(ctx, http.MethodPost, path, c.projectQuery(""), body, nil, false, "", 0, false)
}

// DeleteVolumeFile calls DELETE /v1/volumes/{volume_id}/files?path=<relPath>&recursive=<recursive>.
func (c *Client) DeleteVolumeFile(ctx context.Context, volumeID, relPath string, recursive bool) error {
	if err := validatePathSegment(volumeID, "volume_id"); err != nil {
		return err
	}
	relPath = normalizeVolumeRelPath(relPath, false)
	if relPath == "" {
		return errors.New("path is required")
	}
	path := "/v1/volumes/" + url.PathEscape(volumeID) + "/files"
	q := c.volumeQuery(map[string]string{
		"path":      relPath,
		"recursive": strconv.FormatBool(recursive),
	})
	return c.doJSON(ctx, http.MethodDelete, path, q, nil, nil, false, "", 0)
}
