package rsibox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

const (
	// Version is the Go SDK version sent in User-Agent headers.
	Version = "1.7.0"

	userAgent         = "rsibox-go/" + Version
	defaultTimeout    = 30 * time.Second
	defaultMaxRetries = 5
	maxRetryWait      = 25 * time.Second
)

// Client is a pure-Go HTTP and P2P client for the RSIBox 1.7.0 public API.
type Client struct {
	baseURL    string
	token      string
	workload   *workloadCredential
	project    string
	http       *http.Client
	maxRetries int
	direct     *directTransferCache
}

type directTransferCache struct {
	mu          sync.Mutex
	unavailable map[string]time.Time
	order       []string
	now         func() time.Time
	ttl         time.Duration
}

// Option configures NewClient.
type Option func(*clientOptions)

type clientOptions struct {
	baseURL    string
	apiKey     string
	project    string
	httpClient *http.Client
	timeout    time.Duration
	maxRetries *int
}

// WithBaseURL overrides RSIBOX_API_URL / DefaultBaseURL.
func WithBaseURL(raw string) Option {
	return func(o *clientOptions) { o.baseURL = raw }
}

// WithAPIKey overrides RSIBOX_API_KEY and saved CLI sessions.
func WithAPIKey(token string) Option {
	return func(o *clientOptions) { o.apiKey = token }
}

// WithProject overrides RSIBOX_PROJECT and saved CLI project selections.
func WithProject(slug string) Option {
	return func(o *clientOptions) { o.project = slug }
}

// WithHTTPClient provides a custom *http.Client.
func WithHTTPClient(hc *http.Client) Option {
	return func(o *clientOptions) { o.httpClient = hc }
}

// WithTimeout sets the default per-request HTTP timeout when no custom client is provided.
func WithTimeout(d time.Duration) Option {
	return func(o *clientOptions) { o.timeout = d }
}

// WithMaxRetries sets the maximum number of automatic retries on retryable responses.
func WithMaxRetries(n int) Option {
	return func(o *clientOptions) { o.maxRetries = &n }
}

// NewClient creates a configured RSIBox client using explicit options, environment
// variables, or saved CLI credentials under ~/.config/rsibox.
func NewClient(opts ...Option) (*Client, error) {
	var cfgOpts clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfgOpts)
		}
	}
	resolved, err := resolveConfig(cfgOpts.baseURL, cfgOpts.apiKey, cfgOpts.project, hasGuestAgent)
	if err != nil {
		return nil, err
	}

	hc := cfgOpts.httpClient
	if hc == nil {
		timeout := cfgOpts.timeout
		if timeout <= 0 {
			timeout = defaultTimeout
		}
		hc = &http.Client{
			Timeout:       timeout,
			CheckRedirect: rejectCrossOriginRedirect,
		}
	}

	if resolved.Workload != nil {
		// Even a custom client must not forward a VM proof outside the compute API.
		clone := *hc
		clone.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
		hc = &clone
	}

	maxRetries := defaultMaxRetries
	if cfgOpts.maxRetries != nil && *cfgOpts.maxRetries >= 0 {
		maxRetries = *cfgOpts.maxRetries
	}

	return &Client{
		baseURL:    resolved.BaseURL,
		token:      resolved.Token,
		workload:   resolved.Workload,
		project:    resolved.Project,
		http:       hc,
		maxRetries: maxRetries,
		direct:     newDirectTransferCache(),
	}, nil
}

// UsesWorkloadIdentity reports whether compute requests use the guest agent.
// Availability and permission are checked on the first request.
func (c *Client) UsesWorkloadIdentity() bool { return c.workload != nil }

// BaseURL returns the normalized gateway origin.
func (c *Client) BaseURL() string { return c.baseURL }

// Project returns the resolved default project slug, or empty string if none.
func (c *Client) Project() string { return c.project }

func rejectCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 {
		prev := via[0].URL
		if !strings.EqualFold(prev.Scheme, req.URL.Scheme) || !strings.EqualFold(prev.Host, req.URL.Host) {
			return errors.New("refusing cross-origin redirect with credentials")
		}
	}
	return nil
}

func generateIdempotencyKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "rsibox-" + hex.EncodeToString(b[:])
}

func idempotencyKey(opts []KeyedOption) (string, error) {
	var kc keyedConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&kc)
		}
	}
	if kc.idempotencyKey == nil {
		return generateIdempotencyKey(), nil
	}
	key := *kc.idempotencyKey
	if !idempotencyKeyPattern.MatchString(key) {
		return "", errors.New("invalid Idempotency-Key")
	}
	return key, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) httpClientFor(timeout time.Duration) *http.Client {
	if timeout <= 0 || c.http.Timeout == 0 || timeout <= c.http.Timeout {
		return c.http
	}
	clone := *c.http
	clone.Timeout = timeout
	return &clone
}

func (c *Client) streamHTTPClient() *http.Client {
	clone := *c.http
	clone.Timeout = 0
	return &clone
}

func rejectAllRedirects(_ *http.Request, _ []*http.Request) error {
	return errors.New("refusing redirect on direct file transfer")
}

func (c *Client) directStreamHTTPClient() *http.Client {
	clone := *c.http
	clone.Timeout = 0
	clone.CheckRedirect = rejectAllRedirects
	return &clone
}

func validatePathSegment(val, name string) error {
	if val == "" || val == "." || val == ".." || strings.IndexFunc(val, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid %s", name)
	}
	return nil
}

func (c *Client) doJSON(
	ctx context.Context,
	method, path string,
	query url.Values,
	body any,
	out any,
	compute bool,
	idempotencyKey string,
	minTimeout time.Duration,
) error {
	return c.doJSONWithRetry(ctx, method, path, query, body, out, compute, idempotencyKey, minTimeout, true)
}

func (c *Client) doJSONWithRetry(
	ctx context.Context,
	method, path string,
	query url.Values,
	body any,
	out any,
	compute bool,
	idempotencyKey string,
	minTimeout time.Duration,
	retry bool,
) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}

	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	hc := c.httpClientFor(minTimeout)
	maxRetries := c.maxRetries
	if !retry {
		maxRetries = 0
	}

	for attempt := 0; ; attempt++ {
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
		if err != nil {
			return err
		}
		if err := c.authorize(req); err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", userAgent)
		if compute && c.project != "" {
			req.Header.Set("X-Breadboard-Project", c.project)
		}
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		res, err := hc.Do(req)
		if err != nil {
			return err
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			var decodeErr error
			if out == nil {
				_, _ = io.CopyN(io.Discard, res.Body, 4096)
			} else {
				decodeErr = json.NewDecoder(res.Body).Decode(out)
				_, _ = io.CopyN(io.Discard, res.Body, 4096)
			}
			_ = res.Body.Close()
			return decodeErr
		}

		apiErr := parseAPIError(res, idempotencyKey)
		_ = res.Body.Close()

		if apiErr.IsRetryable() && attempt < maxRetries {
			delay := min(apiErr.RetryAfter, maxRetryWait)
			if err := sleepContext(ctx, delay); err != nil {
				return err
			}
			continue
		}
		return apiErr
	}
}

// ── Compute (/compute/*) ────────────────────────────────────────────────────

// ComputeHealth calls GET /compute/healthz.
func (c *Client) ComputeHealth(ctx context.Context) (gen.ComputeHealthResponse, error) {
	var out gen.ComputeHealthResponse
	err := c.doJSON(ctx, http.MethodGet, "/compute/healthz", nil, nil, &out, true, "", 0)
	return out, err
}

// KeyedOption configures idempotency for sandbox creation, extend, exec and quiesce.
type KeyedOption func(*keyedConfig)

type keyedConfig struct {
	idempotencyKey *string
}

// WithIdempotencyKey sets an explicit Idempotency-Key header.
func WithIdempotencyKey(key string) KeyedOption {
	return func(c *keyedConfig) { c.idempotencyKey = &key }
}

// CreateSandbox calls POST /compute/v1/sandboxes.
func (c *Client) CreateSandbox(ctx context.Context, req gen.CreateSandboxRequest, opts ...KeyedOption) (gen.SandboxResponse, error) {
	key, err := idempotencyKey(opts)
	if err != nil {
		return gen.SandboxResponse{}, err
	}
	var out gen.SandboxResponse
	err = c.doJSON(ctx, http.MethodPost, "/compute/v1/sandboxes", nil, req, &out, true, key, 0)
	if err == nil && out.Id != "" {
		c.direct.forget(out.Id)
	}
	return out, err
}

// GetSandboxByCreateKey calls GET /compute/v1/sandboxes/by-create-key?key=...
func (c *Client) GetSandboxByCreateKey(ctx context.Context, key string) (gen.SandboxResponse, error) {
	var out gen.SandboxResponse
	q := url.Values{"key": {key}}
	err := c.doJSON(ctx, http.MethodGet, "/compute/v1/sandboxes/by-create-key", q, nil, &out, true, "", 0)
	return out, err
}

// ListSandboxesOptions configures filtering and pagination for ListSandboxes.
type ListSandboxesOptions struct {
	Limit   int
	Cursor  string
	States  []string
	Runtime gen.SandboxRuntime
}

// ListSandboxes calls GET /compute/v1/sandboxes.
func (c *Client) ListSandboxes(ctx context.Context, opts *ListSandboxesOptions) (gen.SandboxListResponse, error) {
	q := url.Values{}
	if opts != nil {
		if opts.Limit > 0 {
			q.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			q.Set("cursor", opts.Cursor)
		}
		for _, s := range opts.States {
			q.Add("state", s)
		}
		if opts.Runtime != "" {
			q.Set("runtime", string(opts.Runtime))
		}
	}
	var out gen.SandboxListResponse
	err := c.doJSON(ctx, http.MethodGet, "/compute/v1/sandboxes", q, nil, &out, true, "", 0)
	return out, err
}

// GetSandbox calls GET /compute/v1/sandboxes/{sandbox_id}.
func (c *Client) GetSandbox(ctx context.Context, sandboxID string) (gen.SandboxResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.SandboxResponse{}, err
	}
	var out gen.SandboxResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID)
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out, true, "", 0)
	return out, err
}

// WaitSandbox calls GET /compute/v1/sandboxes/{sandbox_id}/wait.
func (c *Client) WaitSandbox(ctx context.Context, sandboxID, whileState string, waitS float64) (gen.SandboxResponse, error) {
	return c.waitSandbox(ctx, sandboxID, "while_state", whileState, waitS)
}

func (c *Client) waitSandbox(ctx context.Context, sandboxID, param, state string, waitS float64) (gen.SandboxResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.SandboxResponse{}, err
	}
	q := url.Values{
		param:    {state},
		"wait_s": {strconv.FormatFloat(waitS, 'f', -1, 64)},
	}
	var out gen.SandboxResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/wait"
	minTimeout := time.Duration(waitS*float64(time.Second)) + 15*time.Second
	err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out, true, "", minTimeout)
	if err == nil {
		c.direct.forget(sandboxID)
	}
	return out, err
}

// GetSandboxGPUStatus calls GET /compute/v1/sandboxes/{sandbox_id}/gpu.
func (c *Client) GetSandboxGPUStatus(ctx context.Context, sandboxID string) (gen.SandboxGPUStatus, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.SandboxGPUStatus{}, err
	}
	var out gen.SandboxGPUStatus
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/gpu"
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out, true, "", 0)
	return out, err
}

// GetSandboxEvents calls GET /compute/v1/sandboxes/{sandbox_id}/events.
func (c *Client) GetSandboxEvents(ctx context.Context, sandboxID string, afterSeq int64, waitS float64) (gen.SandboxLifecycleEventsResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.SandboxLifecycleEventsResponse{}, err
	}
	q := url.Values{
		"after_seq": {strconv.FormatInt(afterSeq, 10)},
		"wait_s":    {strconv.FormatFloat(waitS, 'f', -1, 64)},
	}
	var out gen.SandboxLifecycleEventsResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/events"
	minTimeout := time.Duration(waitS*float64(time.Second)) + 15*time.Second
	err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out, true, "", minTimeout)
	return out, err
}

// SetSandboxNetwork calls POST /compute/v1/sandboxes/{sandbox_id}/network.
func (c *Client) SetSandboxNetwork(ctx context.Context, sandboxID string, req gen.SandboxNetworkRequest, waitS float64) (gen.SandboxNetworkResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.SandboxNetworkResponse{}, err
	}
	q := url.Values{"wait_s": {strconv.FormatFloat(waitS, 'f', -1, 64)}}
	var out gen.SandboxNetworkResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/network"
	minTimeout := time.Duration(waitS*float64(time.Second)) + 15*time.Second
	err := c.doJSON(ctx, http.MethodPost, path, q, req, &out, true, "", minTimeout)
	return out, err
}

// ExtendSandboxRequest is the request body for POST /compute/v1/sandboxes/{sandbox_id}/extend.
type ExtendSandboxRequest struct {
	Duration          string `json:"duration"`
	ExpectedExpiresMs *int64 `json:"expected_expires_ms,omitempty"`
}

// ExtendSandbox calls POST /compute/v1/sandboxes/{sandbox_id}/extend.
func (c *Client) ExtendSandbox(ctx context.Context, sandboxID string, req ExtendSandboxRequest, opts ...KeyedOption) (gen.SandboxResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.SandboxResponse{}, err
	}
	req.Duration = strings.TrimSpace(req.Duration)
	if req.Duration == "" {
		return gen.SandboxResponse{}, errors.New("duration is required")
	}
	if req.ExpectedExpiresMs != nil && *req.ExpectedExpiresMs <= 0 {
		return gen.SandboxResponse{}, errors.New("expected_expires_ms must be a positive Unix timestamp in milliseconds")
	}
	key, err := idempotencyKey(opts)
	if err != nil {
		return gen.SandboxResponse{}, err
	}
	var out gen.SandboxResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/extend"
	err = c.doJSON(ctx, http.MethodPost, path, nil, req, &out, true, key, 0)
	return out, err
}

// StopSandbox calls POST /compute/v1/sandboxes/{sandbox_id}/stop.
func (c *Client) StopSandbox(ctx context.Context, sandboxID string) (gen.SandboxStopResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.SandboxStopResponse{}, err
	}
	c.direct.forget(sandboxID)
	var out gen.SandboxStopResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/stop"
	err := c.doJSON(ctx, http.MethodPost, path, nil, struct{}{}, &out, true, "", 0)
	return out, err
}

// QuiesceSandbox stops managed workloads and verifies GPU idleness, retaining
// the VM and its disk. Retry uncertain outcomes with the same idempotency key.
func (c *Client) QuiesceSandbox(ctx context.Context, sandboxID string, opts ...KeyedOption) (gen.ExecResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.ExecResponse{}, err
	}
	key, err := idempotencyKey(opts)
	if err != nil {
		return gen.ExecResponse{}, err
	}
	// Successful quiesce may report null, but a missing oom_killed is invalid.
	out := gen.ExecResponse{OomKilled: Ptr(true)}
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/quiesce"
	err = c.doJSON(ctx, http.MethodPost, path, nil, nil, &out, true, key, 0)
	if err == nil && (out.SandboxId != sandboxID || out.ExecId == "" || out.RunId == "" || out.State != gen.Done ||
		out.ExitCode == nil || *out.ExitCode != 0 || (out.OomKilled != nil && *out.OomKilled)) {
		err = errors.New("server did not confirm successful completion")
	}
	if err != nil {
		return gen.ExecResponse{}, &QuiesceError{IdempotencyKey: key, Err: err}
	}
	return out, nil
}

// ExecSandbox submits an execution without waiting for output.
func (c *Client) ExecSandbox(ctx context.Context, sandboxID string, req gen.ExecSandboxRequest, opts ...KeyedOption) (gen.ExecCreatedResponse, error) {
	return c.ExecSandboxWithWait(ctx, sandboxID, req, 0, opts...)
}

// ExecSandboxWithWait requests an inline output page after waiting up to waitS seconds.
func (c *Client) ExecSandboxWithWait(ctx context.Context, sandboxID string, req gen.ExecSandboxRequest, waitS float64, opts ...KeyedOption) (gen.ExecCreatedResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.ExecCreatedResponse{}, err
	}
	if !(waitS >= 0 && waitS <= 25) {
		return gen.ExecCreatedResponse{}, errors.New("wait_s must be between 0 and 25")
	}
	key, err := idempotencyKey(opts)
	if err != nil {
		return gen.ExecCreatedResponse{}, err
	}
	var q url.Values
	var minTimeout time.Duration
	if waitS > 0 {
		q = url.Values{"wait_s": {strconv.FormatFloat(waitS, 'f', -1, 64)}}
		minTimeout = time.Duration(waitS*float64(time.Second)) + 15*time.Second
	}
	var out gen.ExecCreatedResponse
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/exec"
	err = c.doJSON(ctx, http.MethodPost, path, q, req, &out, true, key, minTimeout)
	return out, err
}

// GetExec calls GET /compute/v1/execs/{exec_id}.
func (c *Client) GetExec(ctx context.Context, execID string, waitS float64) (gen.ExecResponse, error) {
	if err := validatePathSegment(execID, "exec_id"); err != nil {
		return gen.ExecResponse{}, err
	}
	q := url.Values{"wait_s": {strconv.FormatFloat(waitS, 'f', -1, 64)}}
	var out gen.ExecResponse
	path := "/compute/v1/execs/" + url.PathEscape(execID)
	minTimeout := time.Duration(waitS*float64(time.Second)) + 15*time.Second
	err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out, true, "", minTimeout)
	return out, err
}

// GetExecOutput calls GET /compute/v1/execs/{exec_id}/output.
func (c *Client) GetExecOutput(ctx context.Context, execID string, stdoutSince, stderrSince int64, waitS float64) (gen.ExecOutputResponse, error) {
	if err := validatePathSegment(execID, "exec_id"); err != nil {
		return gen.ExecOutputResponse{}, err
	}
	q := url.Values{
		"stdout_since": {strconv.FormatInt(stdoutSince, 10)},
		"stderr_since": {strconv.FormatInt(stderrSince, 10)},
		"wait_s":       {strconv.FormatFloat(waitS, 'f', -1, 64)},
	}
	var out gen.ExecOutputResponse
	path := "/compute/v1/execs/" + url.PathEscape(execID) + "/output"
	minTimeout := time.Duration(waitS*float64(time.Second)) + 15*time.Second
	err := c.doJSON(ctx, http.MethodGet, path, q, nil, &out, true, "", minTimeout)
	return out, err
}

// CreateSandboxDirectFileTransfer calls POST /compute/v1/sandboxes/{sandbox_id}/files/direct-transfer.
func (c *Client) CreateSandboxDirectFileTransfer(ctx context.Context, sandboxID string, req gen.DirectFileTransferRequest) (gen.DirectFileTransferResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.DirectFileTransferResponse{}, err
	}
	// A missing, null, or transient unavailability allows fallback for this request only.
	var out struct {
		gen.DirectFileTransferResponse
		Available *bool `json:"available"`
	}
	path := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/files/direct-transfer"
	err := c.doJSON(ctx, http.MethodPost, path, nil, req, &out, true, "", 0)
	if err == nil && out.Available != nil {
		out.DirectFileTransferResponse.Available = *out.Available
		if *out.Available {
			c.direct.forget(sandboxID)
		} else if out.Reason != nil && isCacheableDirectUnavailableReason(*out.Reason) {
			c.direct.disable(sandboxID)
		}
	}
	return out.DirectFileTransferResponse, err
}

// ── Discovery (/v1/*) — 6 operations ────────────────────────────────────────

// GetMe calls GET /v1/me.
func (c *Client) GetMe(ctx context.Context) (gen.MeResponse, error) {
	var out gen.MeResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/me", nil, nil, &out, false, "", 0)
	return out, err
}

// ListProjects calls GET /v1/projects.
func (c *Client) ListProjects(ctx context.Context) (gen.ProjectListResponse, error) {
	var out gen.ProjectListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/projects", nil, nil, &out, false, "", 0)
	return out, err
}

// GetProjectOffers calls GET /v1/projects/{slug}/offers.
func (c *Client) GetProjectOffers(ctx context.Context, slug string) (gen.ProjectOffersResponse, error) {
	if err := validatePathSegment(slug, "project slug"); err != nil {
		return gen.ProjectOffersResponse{}, err
	}
	var out gen.ProjectOffersResponse
	path := "/v1/projects/" + url.PathEscape(slug) + "/offers"
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out, false, "", 0)
	return out, err
}

// ListPrices calls GET /v1/prices. Pass an empty project to use the gateway default.
func (c *Client) ListPrices(ctx context.Context, project string) (gen.PriceListResponse, error) {
	q := url.Values{}
	if project != "" {
		q.Set("project", project)
	}
	var out gen.PriceListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/prices", q, nil, &out, false, "", 0)
	return out, err
}

// ListHardware calls GET /v1/hardware. Pass an empty project to use the gateway default.
func (c *Client) ListHardware(ctx context.Context, project string) (gen.HardwareListResponse, error) {
	q := url.Values{}
	if project != "" {
		q.Set("project", project)
	}
	var out gen.HardwareListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/hardware", q, nil, &out, false, "", 0)
	return out, err
}

// GetCredits calls GET /v1/credits.
func (c *Client) GetCredits(ctx context.Context) (gen.CreditsResponse, error) {
	var out gen.CreditsResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/credits", nil, nil, &out, false, "", 0)
	return out, err
}

// ── BYO Nodes (/v1/nodes*) — 4 operations ───────────────────────────────────

// CreateNodeEnrollTicket calls POST /v1/nodes/enroll-ticket.
func (c *Client) CreateNodeEnrollTicket(ctx context.Context, req gen.CreateNodeEnrollTicketRequest) (gen.NodeEnrollTicketResponse, error) {
	var out gen.NodeEnrollTicketResponse
	err := c.doJSONWithRetry(ctx, http.MethodPost, "/v1/nodes/enroll-ticket", nil, req, &out, false, "", 0, false)
	return out, err
}

// ListEnrolledNodesOptions configures optional org/project filters for ListEnrolledNodes.
type ListEnrolledNodesOptions struct {
	Org     string
	Project string
}

// ListEnrolledNodes calls GET /v1/nodes.
func (c *Client) ListEnrolledNodes(ctx context.Context, opts *ListEnrolledNodesOptions) (gen.EnrolledNodeListResponse, error) {
	q := url.Values{}
	if opts != nil {
		if opts.Org != "" {
			q.Set("org", opts.Org)
		}
		if opts.Project != "" {
			q.Set("project", opts.Project)
		}
	}
	var out gen.EnrolledNodeListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/nodes", q, nil, &out, false, "", 0)
	return out, err
}

// SetNodeProjects replaces access without a revision check. To reject stale
// edits, pass the listed node's region and revision to SetNodeProjectsWithOptions.
func (c *Client) SetNodeProjects(ctx context.Context, node string, projects []string, org string) (gen.SetNodeProjectsResponse, error) {
	return c.SetNodeProjectsWithOptions(ctx, node, projects, SetNodeProjectsOptions{Org: org})
}

type SetNodeProjectsOptions struct {
	Org      string
	Region   string
	Revision *int64
}

var regionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// SetNodeProjectsWithOptions sends a conditional replacement when Revision is set.
func (c *Client) SetNodeProjectsWithOptions(ctx context.Context, node string, projects []string, opts SetNodeProjectsOptions) (gen.SetNodeProjectsResponse, error) {
	var out gen.SetNodeProjectsResponse
	if err := validatePathSegment(node, "node"); err != nil {
		return out, err
	}
	if opts.Revision != nil && (*opts.Revision < 0 || *opts.Revision > 1<<53-1) {
		return out, errors.New("revision must be a non-negative safe integer")
	}
	q := url.Values{}
	if opts.Org != "" {
		q.Set("org", opts.Org)
	}
	if opts.Region != "" {
		if !regionPattern.MatchString(opts.Region) {
			return out, errors.New("invalid node region")
		}
		q.Set("region", opts.Region)
	}
	if projects == nil {
		projects = []string{}
	}
	path := "/v1/nodes/" + url.PathEscape(node) + "/projects"
	body := gen.SetNodeProjectsRequest{Projects: projects, Revision: opts.Revision}
	err := c.doJSON(ctx, http.MethodPut, path, q, body, &out, false, "", 0)
	return out, err
}

// UnenrollNode calls DELETE /v1/nodes/{node}.
func (c *Client) UnenrollNode(ctx context.Context, node, org string) (gen.UnenrollNodeResponse, error) {
	if err := validatePathSegment(node, "node"); err != nil {
		return gen.UnenrollNodeResponse{}, err
	}
	q := url.Values{}
	if org != "" {
		q.Set("org", org)
	}
	var out gen.UnenrollNodeResponse
	path := "/v1/nodes/" + url.PathEscape(node)
	err := c.doJSON(ctx, http.MethodDelete, path, q, nil, &out, false, "", 0)
	return out, err
}

// ── Datasets (/v1/datasets*) — 4 operations ─────────────────────────────────

// ImportDataset calls POST /v1/datasets/import (HTTP 202 Accepted).
func (c *Client) ImportDataset(ctx context.Context, req gen.ImportDatasetRequest) (gen.ImportDatasetResponse, error) {
	var out gen.ImportDatasetResponse
	err := c.doJSONWithRetry(ctx, http.MethodPost, "/v1/datasets/import", nil, req, &out, false, "", 0, false)
	return out, err
}

// ListDatasets calls GET /v1/datasets.
func (c *Client) ListDatasets(ctx context.Context) (gen.DatasetListResponse, error) {
	var out gen.DatasetListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/datasets", nil, nil, &out, false, "", 0)
	return out, err
}

// GetDataset calls GET /v1/datasets/{id}.
func (c *Client) GetDataset(ctx context.Context, id string) (gen.DatasetDetailResponse, error) {
	if err := validatePathSegment(id, "dataset id"); err != nil {
		return gen.DatasetDetailResponse{}, err
	}
	var out gen.DatasetDetailResponse
	path := "/v1/datasets/" + url.PathEscape(id)
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out, false, "", 0)
	return out, err
}

// DeleteDataset calls DELETE /v1/datasets/{id}.
func (c *Client) DeleteDataset(ctx context.Context, id string) (gen.DeleteDatasetResponse, error) {
	if err := validatePathSegment(id, "dataset id"); err != nil {
		return gen.DeleteDatasetResponse{}, err
	}
	var out gen.DeleteDatasetResponse
	path := "/v1/datasets/" + url.PathEscape(id)
	err := c.doJSON(ctx, http.MethodDelete, path, nil, nil, &out, false, "", 0)
	return out, err
}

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
	q := url.Values{}
	if projectSlug != "" {
		q.Set("project", projectSlug)
	}
	var out GroupListResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/groups", q, nil, &out, true, "", 0)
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

// Ptr returns a pointer to v. Useful for setting optional fields on gen.* request structs.
func Ptr[T any](v T) *T { return &v }

func joinReason(code, reason *string) string {
	var parts []string
	if code != nil && *code != "" {
		parts = append(parts, *code)
	}
	if reason != nil && *reason != "" {
		parts = append(parts, *reason)
	}
	return strings.Join(parts, ": ")
}

func formatTerminalSandboxError(sandboxID, state string, code, reason *string) error {
	if detail := joinReason(code, reason); detail != "" {
		return fmt.Errorf("sandbox %s entered terminal state %q (%s)", sandboxID, state, detail)
	}
	return fmt.Errorf("sandbox %s entered terminal state %q", sandboxID, state)
}
