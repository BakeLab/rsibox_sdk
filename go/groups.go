package rsibox

import (
	"context"
	"net/http"
	"net/url"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

// ── Groups (/v1/groups*) — 4 operations ─────────────────────────────────────

// GroupRoleSpec defines a homogeneous role slice inside a multi-node sandbox group.
type GroupRoleSpec = gen.GroupRoleSpec

// CreateGroupRequest is the request body for POST /v1/groups.
type CreateGroupRequest = gen.CreateGroupRequest

// GroupPeer describes a rank-ordered peer member in a sandbox group.
type GroupPeer = gen.GroupPeer

// GroupResponse is returned by POST /v1/groups and GET /v1/groups/{id}.
type GroupResponse = gen.GroupResponse

// GroupListResponse is returned by GET /v1/groups.
type GroupListResponse = gen.GroupListResponse

// GroupStopResult reports the stop outcome for a single member of a deleted group.
type GroupStopResult = gen.GroupStopResult

// DeleteGroupResponse is returned by DELETE /v1/groups/{id}.
type DeleteGroupResponse = gen.DeleteGroupResponse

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
