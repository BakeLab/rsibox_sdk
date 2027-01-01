package rsibox

import (
	"context"
	"net/http"
	"net/url"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

// ── Groups (/v1/groups*) — 4 operations ─────────────────────────────────────

// GroupRoleSpec defines a homogeneous role slice inside a multi-node sandbox group.
type GroupRoleSpec struct {
	Role  string                 `json:"role"`
	Count int                    `json:"count"`
	Spec  gen.SandboxSpecRequest `json:"spec"`
}

// CreateGroupRequest is the request body for POST /v1/groups.
type CreateGroupRequest struct {
	Name                   string          `json:"name,omitempty"`
	Region                 string          `json:"region,omitempty"`
	FailFast               *bool           `json:"fail_fast,omitempty"`
	RequireSameFabricGroup *bool           `json:"require_same_fabric_group,omitempty"`
	Roles                  []GroupRoleSpec `json:"roles"`
}

// GroupPeer describes a rank-ordered peer member in a sandbox group.
type GroupPeer struct {
	Rank      int    `json:"rank"`
	Role      string `json:"role"`
	SandboxID string `json:"sandbox_id"`
}

// GroupResponse is returned by POST /v1/groups and GET /v1/groups/{id}.
type GroupResponse struct {
	GroupID    string                `json:"group_id"`
	ProjectID  string                `json:"project_id"`
	Name       string                `json:"name"`
	FailFast   bool                  `json:"fail_fast"`
	CreatedMs  int64                 `json:"created_ms"`
	WorldSize  int                   `json:"world_size"`
	MasterAddr *string               `json:"master_addr,omitempty"`
	MasterPort int                   `json:"master_port"`
	Peers      []GroupPeer           `json:"peers"`
	Members    []gen.SandboxResponse `json:"members"`
}

// GroupListResponse is returned by GET /v1/groups.
type GroupListResponse struct {
	Items []GroupResponse `json:"items"`
}

// GroupStopResult reports the stop outcome for a single member of a deleted group.
type GroupStopResult struct {
	SandboxID string `json:"sandbox_id"`
	State     string `json:"state,omitempty"`
	Code      string `json:"code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// DeleteGroupResponse is returned by DELETE /v1/groups/{id}.
type DeleteGroupResponse struct {
	GroupID string            `json:"group_id"`
	Results []GroupStopResult `json:"results"`
}

// CreateGroup calls POST /v1/groups.
func (c *Client) CreateGroup(ctx context.Context, req CreateGroupRequest) (GroupResponse, error) {
	var out GroupResponse
	err := c.doJSONWithRetry(ctx, http.MethodPost, "/v1/groups", nil, req, &out, true, "", 0, false)
	return out, err
}

// ListGroups calls GET /v1/groups. Pass a non-empty projectSlug to filter by project.
func (c *Client) ListGroups(ctx context.Context, projectSlug string) (GroupListResponse, error) {
	var out GroupListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/groups", optionalProjectQuery(projectSlug), nil, &out, true, "", 0)
	return out, err
}

// GetGroup calls GET /v1/groups/{id}.
func (c *Client) GetGroup(ctx context.Context, groupID string) (GroupResponse, error) {
	if err := validatePathSegment(groupID, "group_id"); err != nil {
		return GroupResponse{}, err
	}
	var out GroupResponse
	path := "/v1/groups/" + url.PathEscape(groupID)
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out, true, "", 0)
	return out, err
}

// DeleteGroup calls DELETE /v1/groups/{id}.
func (c *Client) DeleteGroup(ctx context.Context, groupID string) (DeleteGroupResponse, error) {
	if err := validatePathSegment(groupID, "group_id"); err != nil {
		return DeleteGroupResponse{}, err
	}
	var out DeleteGroupResponse
	path := "/v1/groups/" + url.PathEscape(groupID)
	err := c.doJSON(ctx, http.MethodDelete, path, nil, nil, &out, true, "", 0)
	if err == nil {
		for _, r := range out.Results {
			if r.SandboxID != "" {
				c.direct.forget(r.SandboxID)
			}
		}
	}
	return out, err
}
