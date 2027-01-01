package rsibox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

var (
	archX86Hosts = []string{"geo.mirror.pkgbuild.com", "archive.archlinux.org"}
	archARMHosts = []string{"mirror.archlinuxarm.org", "*.mirror.archlinuxarm.org"}
)

func isTerminalSandboxState(state string) bool {
	return state == "failed" || state == "terminated"
}

func isTerminalExecState(state gen.ExecState) bool {
	switch state {
	case gen.Done, gen.Failed, gen.Cancelled:
		return true
	default:
		return false
	}
}

// WaitUntilRunning waits until the sandbox reaches the running state or a terminal failure.
func (c *Client) WaitUntilRunning(ctx context.Context, sandboxID string) (gen.SandboxResponse, error) {
	var box gen.SandboxResponse
	var err error
	for {
		if box.State == "running" {
			c.direct.forget(sandboxID)
			return box, nil
		}
		if isTerminalSandboxState(box.State) {
			return box, formatTerminalSandboxError(sandboxID, box.State, box.StateReasonCode, box.StateReason)
		}
		waitS := 25.0
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline).Seconds()
			if remaining <= 0 {
				return box, context.DeadlineExceeded
			}
			waitS = min(waitS, remaining)
		}
		box, err = c.waitSandbox(ctx, sandboxID, "until_state", "running", waitS)
		if err != nil {
			return gen.SandboxResponse{}, err
		}
		if box.State == "" {
			return gen.SandboxResponse{}, errors.New("sandbox response missing state")
		}
	}
}

// WaitUntilPoweredOff waits until the sandbox reaches the powered_off state or a terminal state.
func (c *Client) WaitUntilPoweredOff(ctx context.Context, sandboxID string) (gen.SandboxResponse, error) {
	box, err := c.GetSandbox(ctx, sandboxID)
	if err != nil {
		return gen.SandboxResponse{}, err
	}
	for {
		if box.State == "powered_off" {
			c.direct.forget(sandboxID)
			return box, nil
		}
		if isTerminalSandboxState(box.State) {
			return box, formatTerminalSandboxError(sandboxID, box.State, box.StateReasonCode, box.StateReason)
		}
		if box.State == "" {
			return gen.SandboxResponse{}, errors.New("sandbox response missing state")
		}
		waitS := 25.0
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline).Seconds()
			if remaining <= 0 {
				return box, context.DeadlineExceeded
			}
			waitS = min(waitS, remaining)
		}
		box, err = c.WaitSandbox(ctx, sandboxID, box.State, waitS)
		if err != nil {
			return gen.SandboxResponse{}, err
		}
		if box.State == "" {
			return gen.SandboxResponse{}, errors.New("sandbox response missing state")
		}
	}
}

// RunResult holds the completed status and captured output of RunCommand.
type RunResult struct {
	ExecID    string
	RunID     string
	State     string
	ExitCode  *int
	OOMKilled *bool
	Stdout    string
	Stderr    string
}

// RunOption configures RunCommand.
type RunOption func(*runOptions)

type runOptions struct {
	stdout io.Writer
	stderr io.Writer
	keyed  KeyedOption
}

// WithStdout streams stdout chunks to w as they arrive (in addition to RunResult.Stdout).
func WithStdout(w io.Writer) RunOption {
	return func(o *runOptions) { o.stdout = w }
}

// WithStderr streams stderr chunks to w as they arrive (in addition to RunResult.Stderr).
func WithStderr(w io.Writer) RunOption {
	return func(o *runOptions) { o.stderr = w }
}

// WithRunIdempotencyKey sets an explicit Idempotency-Key for the exec submission.
func WithRunIdempotencyKey(key string) RunOption {
	return func(o *runOptions) { o.keyed = WithIdempotencyKey(key) }
}

// RunCommand executes req in sandboxID and drains both stdout and stderr cursors
// until output_complete is true.
func (c *Client) RunCommand(ctx context.Context, sandboxID string, req gen.ExecSandboxRequest, opts ...RunOption) (RunResult, error) {
	var ro runOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&ro)
		}
	}
	wait := 25.0
	if ro.stdout != nil || ro.stderr != nil {
		wait = 0 // Streaming writers must see output before the command finishes.
	} else if ctxDeadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(ctxDeadline).Seconds()
		if remaining <= 0 {
			return RunResult{}, context.DeadlineExceeded
		}
		wait = min(wait, remaining)
	}
	started := time.Now()
	created, err := c.ExecSandboxWithWait(ctx, sandboxID, req, wait, ro.keyed)
	if err != nil {
		return RunResult{}, err
	}
	if created.ExecId == "" || created.RunId == "" {
		return RunResult{}, errors.New("server returned invalid execution IDs")
	}
	inline := created.Exec != nil || created.Stdout != nil || created.Stderr != nil || created.OutputComplete != nil
	if inline && (created.Exec == nil || created.Stdout == nil || created.Stderr == nil || created.OutputComplete == nil) {
		return RunResult{}, errors.New("server returned a partial inline output page")
	}

	var stdoutBuf, stderrBuf strings.Builder
	var stdoutSince, stderrSince int64
	var deadline time.Time
	if req.TimeoutS != nil && *req.TimeoutS > 0 {
		deadline = started.Add(time.Duration(*req.TimeoutS+30) * time.Second)
	}

	for {
		began := time.Now()
		waitS := 0.0
		var page gen.ExecOutputResponse
		if inline {
			inline = false
			page = gen.ExecOutputResponse{
				Exec: *created.Exec, Stdout: *created.Stdout, Stderr: *created.Stderr, OutputComplete: *created.OutputComplete,
			}
		} else {
			waitS = 25.0
			if !deadline.IsZero() {
				remaining := time.Until(deadline).Seconds()
				if remaining <= 0 {
					return RunResult{}, fmt.Errorf("%w: exec %s did not finish in %ds", ErrExecWaitTimeout, created.ExecId, *req.TimeoutS)
				}
				waitS = min(waitS, remaining)
			}
			if ctxDeadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(ctxDeadline).Seconds()
				if remaining <= 0 {
					return RunResult{}, context.DeadlineExceeded
				}
				waitS = min(waitS, remaining)
			}
			page, err = c.GetExecOutput(ctx, created.ExecId, stdoutSince, stderrSince, waitS)
			if err != nil {
				return RunResult{}, err
			}
		}
		if page.Exec.ExecId != created.ExecId || page.Exec.RunId != created.RunId || page.Exec.SandboxId != sandboxID {
			return RunResult{}, errors.New("server returned output for a different execution")
		}
		terminal := isTerminalExecState(page.Exec.State)
		if !terminal && page.Exec.State != gen.Pending {
			return RunResult{}, errors.New("server returned an unknown execution state")
		}
		if page.OutputComplete && !terminal {
			return RunResult{}, errors.New("server marked a non-terminal execution's output complete")
		}
		if page.Stdout.NextSince < stdoutSince || (len(page.Stdout.Segments) > 0 && page.Stdout.NextSince == stdoutSince) {
			return RunResult{}, errors.New("stdout log cursor did not advance")
		}
		if page.Stderr.NextSince < stderrSince || (len(page.Stderr.Segments) > 0 && page.Stderr.NextSince == stderrSince) {
			return RunResult{}, errors.New("stderr log cursor did not advance")
		}

		for _, seg := range page.Stdout.Segments {
			stdoutBuf.WriteString(seg.Data)
			if ro.stdout != nil {
				if _, err := io.WriteString(ro.stdout, seg.Data); err != nil {
					return RunResult{}, err
				}
			}
		}
		for _, seg := range page.Stderr.Segments {
			stderrBuf.WriteString(seg.Data)
			if ro.stderr != nil {
				if _, err := io.WriteString(ro.stderr, seg.Data); err != nil {
					return RunResult{}, err
				}
			}
		}
		stdoutSince = page.Stdout.NextSince
		stderrSince = page.Stderr.NextSince

		if page.OutputComplete {
			return RunResult{
				ExecID:    page.Exec.ExecId,
				RunID:     page.Exec.RunId,
				State:     string(page.Exec.State),
				ExitCode:  page.Exec.ExitCode,
				OOMKilled: page.Exec.OomKilled,
				Stdout:    stdoutBuf.String(),
				Stderr:    stderrBuf.String(),
			}, nil
		}

		if len(page.Stdout.Segments) == 0 && len(page.Stderr.Segments) == 0 &&
			time.Since(began) < time.Duration(waitS*500)*time.Millisecond {
			if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
				return RunResult{}, err
			}
		}
	}
}

// PackageSetOption configures PackageSet.
type PackageSetOption func(*packageSetOptions)

type packageSetOptions struct {
	timeoutS int
	stdout   io.Writer
	stderr   io.Writer
}

// WithPackageSetTimeout sets the command timeout in seconds (default 1800).
func WithPackageSetTimeout(timeoutS int) PackageSetOption {
	return func(o *packageSetOptions) { o.timeoutS = timeoutS }
}

// WithPackageSetStdout streams stdout during package-set installation.
func WithPackageSetStdout(w io.Writer) PackageSetOption {
	return func(o *packageSetOptions) { o.stdout = w }
}

// WithPackageSetStderr streams stderr during package-set installation.
func WithPackageSetStderr(w io.Writer) PackageSetOption {
	return func(o *packageSetOptions) { o.stderr = w }
}

// PackageSet installs a base package set (e.g. "gpu", "docker", or the
// backward-compatible alias "accelerator") inside a running sandbox-vm as root,
// temporarily enabling package mirror egress when needed and restoring the
// original network policy afterward.
func (c *Client) PackageSet(ctx context.Context, sandboxID, preset string, opts ...PackageSetOption) (res RunResult, err error) {
	guestPreset := preset
	if guestPreset == "gpu" {
		guestPreset = "accelerator"
	}
	po := packageSetOptions{timeoutS: 1800}
	for _, opt := range opts {
		if opt != nil {
			opt(&po)
		}
	}
	box, err := c.GetSandbox(ctx, sandboxID)
	if err != nil {
		return RunResult{}, err
	}
	if box.State != "running" || box.Spec.Runtime != gen.SandboxVm {
		return RunResult{}, errors.New("package-set requires a running sandbox-vm")
	}

	var arch string
	if box.Hardware != nil && box.Hardware.Cpu != nil {
		arch = strings.ToLower(box.Hardware.Cpu.Arch)
	}
	required := archX86Hosts
	if arch == "arm64" || arch == "aarch64" {
		required = archARMHosts
	}

	origHosts := slices.Clone(box.AllowedHosts)
	alreadyOK := box.Network == gen.Gateway && (len(origHosts) == 0 || hostsSatisfied(origHosts, required))

	runOpts := []RunOption{}
	if po.stdout != nil {
		runOpts = append(runOpts, WithStdout(po.stdout))
	}
	if po.stderr != nil {
		runOpts = append(runOpts, WithStderr(po.stderr))
	}
	execReq := gen.ExecSandboxRequest{
		Cmd:      []string{"bb-guest-agent", "package-set", guestPreset},
		User:     Ptr("root"),
		TimeoutS: Ptr(po.timeoutS),
	}

	if alreadyOK {
		return c.RunCommand(ctx, sandboxID, execReq, runOpts...)
	}

	applyNetwork := func(callCtx context.Context, mode gen.SandboxNetworkMode, hosts []string) error {
		req := gen.SandboxNetworkRequest{Network: mode}
		if mode == gen.Gateway {
			req.AllowedHosts = &hosts
		} else {
			empty := []string{}
			req.AllowedHosts = &empty
		}
		applied, netErr := c.SetSandboxNetwork(callCtx, sandboxID, req, 25)
		if netErr != nil {
			return netErr
		}
		wantHosts := hosts
		if mode == gen.None {
			wantHosts = nil
		}
		if applied.Network != mode || !sameHostSet(applied.AllowedHosts, wantHosts) {
			return errors.New("sandbox has not confirmed the requested network policy")
		}
		return nil
	}

	tempHosts := slices.Clone(origHosts)
	for _, h := range required {
		if !slices.Contains(tempHosts, h) {
			tempHosts = append(tempHosts, h)
		}
	}
	mutated := false
	defer func() {
		if !mutated {
			return
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		if restoreErr := applyNetwork(restoreCtx, box.Network, origHosts); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore sandbox network to %s: %w", box.Network, restoreErr))
		}
	}()
	mutated = true
	if err = applyNetwork(ctx, gen.Gateway, tempHosts); err != nil {
		return RunResult{}, err
	}

	return c.RunCommand(ctx, sandboxID, execReq, runOpts...)
}

func sameHostSet(a, b []string) bool {
	setA := make(map[string]struct{}, len(a))
	for _, h := range a {
		setA[h] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, h := range b {
		setB[h] = struct{}{}
	}
	if len(setA) != len(setB) {
		return false
	}
	for h := range setA {
		if _, ok := setB[h]; !ok {
			return false
		}
	}
	return true
}

func hostsSatisfied(allowed, required []string) bool {
	if slices.Contains(allowed, "*") {
		return true
	}
	for _, host := range required {
		if !slices.Contains(allowed, host) {
			return false
		}
	}
	return true
}

// ── File Transfers (direct-first with fallback to /files) ───────────────────

const (
	directUploadMinBytes = 64 << 10
	maxDirectUnavailable = 256
	directUnavailableTTL = 60 * time.Second
)

func newDirectTransferCache() *directTransferCache {
	return &directTransferCache{
		unavailable: make(map[string]time.Time),
		now:         time.Now,
		ttl:         directUnavailableTTL,
	}
}

func isCacheableDirectUnavailableReason(reason string) bool {
	switch reason {
	case "node_no_direct_file", "invalid_tunnel_domain":
		return true
	default:
		return false
	}
}

func (d *directTransferCache) nowLocked() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *directTransferCache) ttlLocked() time.Duration {
	if d.ttl > 0 {
		return d.ttl
	}
	return directUnavailableTTL
}

func (d *directTransferCache) removeOrderLocked(sandboxID string) {
	if i := slices.Index(d.order, sandboxID); i >= 0 {
		copy(d.order[i:], d.order[i+1:])
		d.order[len(d.order)-1] = ""
		d.order = d.order[:len(d.order)-1]
	}
}

func (d *directTransferCache) pruneExpiredLocked(now time.Time) {
	if len(d.order) == 0 {
		return
	}
	kept := d.order[:0]
	for _, sid := range d.order {
		if exp, ok := d.unavailable[sid]; ok && now.Before(exp) {
			kept = append(kept, sid)
		} else {
			delete(d.unavailable, sid)
		}
	}
	clear(d.order[len(kept):])
	d.order = kept
}

func (d *directTransferCache) disabled(sandboxID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	exp, ok := d.unavailable[sandboxID]
	if !ok {
		return false
	}
	if !d.nowLocked().Before(exp) {
		delete(d.unavailable, sandboxID)
		d.removeOrderLocked(sandboxID)
		return false
	}
	return true
}

func (d *directTransferCache) disable(sandboxID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unavailable == nil {
		d.unavailable = make(map[string]time.Time)
	}
	now := d.nowLocked()
	d.pruneExpiredLocked(now)
	if _, exists := d.unavailable[sandboxID]; exists {
		d.removeOrderLocked(sandboxID)
	} else if len(d.order) >= maxDirectUnavailable {
		oldest := d.order[0]
		delete(d.unavailable, oldest)
		d.removeOrderLocked(oldest)
	}
	d.unavailable[sandboxID] = now.Add(d.ttlLocked())
	d.order = append(d.order, sandboxID)
}

func (d *directTransferCache) forget(sandboxID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.unavailable[sandboxID]; ok {
		delete(d.unavailable, sandboxID)
		d.removeOrderLocked(sandboxID)
	}
}

func validateDirectTransferURL(rawURL, baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if p := u.Port(); p != "" {
		portNum, pErr := strconv.Atoi(p)
		if pErr != nil || portNum < 1 || portNum > 65535 {
			return false
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return true
	case "http":
		return strings.HasPrefix(baseURL, "http://") && isLoopbackHost(u.Hostname())
	default:
		return false
	}
}

func (c *Client) tryDirectFileTransfer(ctx context.Context, sandboxID string, req gen.DirectFileTransferRequest, size *int64) (directURL, token string, ok bool, err error) {
	if c.direct.disabled(sandboxID) {
		return "", "", false, nil
	}
	ticket, err := c.CreateSandboxDirectFileTransfer(ctx, sandboxID, req)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound ||
			apiErr.Status == http.StatusMethodNotAllowed ||
			apiErr.Status == http.StatusNotImplemented) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	if !ticket.Available || ticket.Url == nil || ticket.Token == nil {
		return "", "", false, nil
	}
	if !ValidToken(*ticket.Token) {
		return "", "", false, nil
	}
	if ticket.Method != nil && !strings.EqualFold(string(*ticket.Method), string(req.Op)) {
		return "", "", false, nil
	}
	if ticket.ExpiresAt != nil && !ticket.ExpiresAt.After(time.Now()) {
		return "", "", false, nil
	}
	if ticket.MaxBytes != nil && (*ticket.MaxBytes < 1 || (size != nil && *size > *ticket.MaxBytes)) {
		return "", "", false, nil
	}
	trimmedURL := strings.TrimSpace(*ticket.Url)
	if !validateDirectTransferURL(trimmedURL, c.baseURL) {
		return "", "", false, nil
	}
	return trimmedURL, *ticket.Token, true, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func inferReaderSize(r io.Reader) (*int64, error) {
	if sized, ok := r.(interface{ Len() int }); ok {
		if n := sized.Len(); n >= 0 {
			return Ptr(int64(n)), nil
		}
	}
	if rs, ok := r.(io.ReadSeeker); ok {
		cur, err := rs.Seek(0, io.SeekCurrent)
		if err == nil {
			end, err := rs.Seek(0, io.SeekEnd)
			if err == nil {
				if _, backErr := rs.Seek(cur, io.SeekStart); backErr != nil {
					return nil, fmt.Errorf("restore upload offset: %w", backErr)
				}
				if end >= cur {
					return Ptr(end - cur), nil
				}
			}
		}
	}
	return nil, nil
}

func (c *Client) uploadFileDirect(ctx context.Context, directURL, token string, src io.Reader, uo uploadOptions) (gen.FilePutResponse, error) {
	hasher := sha256.New()
	counter := &countingReader{r: io.TeeReader(src, hasher)}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, directURL, counter)
	if err != nil {
		return gen.FilePutResponse{}, err
	}
	// Never send RSIBox API key or X-Breadboard-Project to the direct node URL.
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/octet-stream")
	if uo.size != nil {
		req.ContentLength = *uo.size
		req.Header.Set("X-BB-File-Size", strconv.FormatInt(*uo.size, 10))
	}
	if uo.sha256 != "" {
		req.Header.Set("X-BB-File-SHA256", strings.ToLower(uo.sha256))
	}

	res, err := c.directStreamHTTPClient().Do(req)
	if err != nil {
		return gen.FilePutResponse{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if err := checkHTTPStatus(res); err != nil {
		return gen.FilePutResponse{}, err
	}

	var receipt gen.FilePutResponse
	if err := json.NewDecoder(res.Body).Decode(&receipt); err != nil {
		return gen.FilePutResponse{}, fmt.Errorf("invalid upload receipt: %w", err)
	}
	actualDigest := hex.EncodeToString(hasher.Sum(nil))
	if receipt.Size != counter.n || !strings.EqualFold(receipt.Sha256, actualDigest) {
		return gen.FilePutResponse{}, errors.New("upload receipt does not match source size and SHA-256; reconcile destination before retrying")
	}
	return receipt, nil
}

func decodeDownloadResponse(res *http.Response, dst io.Writer) (gen.FileDownloadReceipt, error) {
	defer func() { _ = res.Body.Close() }()
	if err := checkHTTPStatus(res); err != nil {
		return gen.FileDownloadReceipt{}, err
	}
	media, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil {
		return gen.FileDownloadReceipt{}, fmt.Errorf("invalid download content type: %w", err)
	}
	if media != "multipart/mixed" || params["boundary"] == "" {
		return gen.FileDownloadReceipt{}, fmt.Errorf("unsupported download content type %q: multipart/mixed required", media)
	}
	return readMultipartDownload(res.Body, params["boundary"], dst)
}

func normalizeGuestPath(raw string) (string, error) {
	if raw == "" || len(raw) > 4096 || strings.ContainsAny(raw, "\x00\r\n") ||
		strings.HasPrefix(raw, `\`) || (len(raw) > 1 && raw[1] == ':') {
		return "", errors.New("guest file path must be a relative Unix path such as tmp/file")
	}
	normalized := strings.TrimLeft(raw, "/")
	if normalized == "" || strings.HasSuffix(normalized, "/") || strings.HasSuffix(normalized, `\`) {
		return "", errors.New("guest file path must name a file, not a directory")
	}
	segments := strings.Split(normalized, "/")
	depth := 0
	for _, seg := range segments {
		switch seg {
		case "..":
			depth--
			if depth < 0 {
				return "", errors.New("guest file path escapes the guest root")
			}
		case "", ".":
		default:
			depth++
		}
	}
	last := segments[len(segments)-1]
	if depth == 0 || last == "." || last == ".." {
		return "", errors.New("guest file path must name a file, not a directory")
	}
	return normalized, nil
}

// UploadOption configures UploadFile.
type UploadOption func(*uploadOptions)

type uploadOptions struct {
	mode     *int
	size     *int64
	sha256   string
	filename string
}

// WithFileMode sets X-BB-File-Mode (POSIX permissions 0..0777).
func WithFileMode(mode int) UploadOption {
	return func(o *uploadOptions) { o.mode = &mode }
}

// WithFileSize sets X-BB-File-Size for server-side size verification.
func WithFileSize(size int64) UploadOption {
	return func(o *uploadOptions) { o.size = &size }
}

// WithFileSHA256 sets X-BB-File-SHA256 for server-side digest verification.
func WithFileSHA256(sumHex string) UploadOption {
	return func(o *uploadOptions) { o.sha256 = sumHex }
}

// WithFilename sets the multipart filename metadata.
func WithFilename(name string) UploadOption {
	return func(o *uploadOptions) { o.filename = name }
}

// UploadFile verifies the size and SHA-256 receipt against the transmitted bytes.
// Known sizes under 64 KiB skip the direct ticket and go straight to the gateway.
func (c *Client) UploadFile(ctx context.Context, sandboxID, guestPath string, src io.Reader, opts ...UploadOption) (gen.FilePutResponse, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.FilePutResponse{}, err
	}
	dest, err := normalizeGuestPath(guestPath)
	if err != nil {
		return gen.FilePutResponse{}, err
	}
	var uo uploadOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&uo)
		}
	}
	if uo.mode != nil && (*uo.mode < 0 || *uo.mode > 0o777) {
		return gen.FilePutResponse{}, errors.New("file mode must be between 0 and 0777")
	}

	if uo.size == nil {
		uo.size, err = inferReaderSize(src)
		if err != nil {
			return gen.FilePutResponse{}, err
		}
	} else if *uo.size < 0 {
		return gen.FilePutResponse{}, errors.New("file size cannot be negative")
	}
	if uo.size == nil || *uo.size >= directUploadMinBytes {
		directURL, token, ok, err := c.tryDirectFileTransfer(ctx, sandboxID, gen.DirectFileTransferRequest{
			Op: gen.Put, Path: dest, Mode: uo.mode,
		}, uo.size)
		if err != nil {
			return gen.FilePutResponse{}, err
		}
		if ok {
			return c.uploadFileDirect(ctx, directURL, token, src, uo)
		}
	}

	filename := uo.filename
	if filename == "" {
		filename = path.Base(dest)
	}

	hasher := sha256.New()
	var sentBytes int64
	pipeR, pipeW := io.Pipe()
	mw := multipart.NewWriter(pipeW)
	contentType := mw.FormDataContentType()

	reqPath := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/files"
	req, err := c.newAuthorizedRequest(ctx, http.MethodPost, reqPath, nil, pipeR, true)
	if err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		return gen.FilePutResponse{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-BB-File-Path", dest)
	if uo.mode != nil {
		req.Header.Set("X-BB-File-Mode", strconv.Itoa(*uo.mode))
	}
	if uo.size != nil {
		req.Header.Set("X-BB-File-Size", strconv.FormatInt(*uo.size, 10))
	}
	if uo.sha256 != "" {
		req.Header.Set("X-BB-File-SHA256", strings.ToLower(uo.sha256))
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		part, pErr := mw.CreateFormFile("file", filename)
		if pErr == nil {
			sentBytes, pErr = io.Copy(io.MultiWriter(part, hasher), src)
		}
		if closeErr := mw.Close(); pErr == nil {
			pErr = closeErr
		}
		_ = pipeW.CloseWithError(pErr)
	}()

	res, err := c.streamHTTPClient().Do(req)
	_ = pipeR.Close()
	<-done
	if err != nil {
		return gen.FilePutResponse{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if err := checkHTTPStatus(res); err != nil {
		return gen.FilePutResponse{}, err
	}

	var receipt gen.FilePutResponse
	if err := json.NewDecoder(res.Body).Decode(&receipt); err != nil {
		return gen.FilePutResponse{}, fmt.Errorf("invalid upload receipt: %w", err)
	}
	actualDigest := hex.EncodeToString(hasher.Sum(nil))
	if receipt.Size != sentBytes || !strings.EqualFold(receipt.Sha256, actualDigest) {
		return gen.FilePutResponse{}, errors.New("upload receipt does not match source size and SHA-256; reconcile destination before retrying")
	}
	return receipt, nil
}

// DownloadFile streams guestPath from sandboxID into dst using direct-to-node transfer
// when available, falling back transparently to GET /compute/v1/sandboxes/{sandbox_id}/files,
// and strictly verifies the trailing multipart/mixed JSON {size, sha256} receipt.
func (c *Client) DownloadFile(ctx context.Context, sandboxID, guestPath string, dst io.Writer) (gen.FileDownloadReceipt, error) {
	if err := validatePathSegment(sandboxID, "sandbox_id"); err != nil {
		return gen.FileDownloadReceipt{}, err
	}
	source, err := normalizeGuestPath(guestPath)
	if err != nil {
		return gen.FileDownloadReceipt{}, err
	}

	if directURL, ticketToken, ok, err := c.tryDirectFileTransfer(ctx, sandboxID, gen.DirectFileTransferRequest{
		Op:   gen.Get,
		Path: source,
	}, nil); err != nil {
		return gen.FileDownloadReceipt{}, err
	} else if ok {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, directURL, nil)
		if err != nil {
			return gen.FileDownloadReceipt{}, err
		}
		// Never send RSIBox API key or X-Breadboard-Project to the direct node URL.
		req.Header.Set("Authorization", "Bearer "+ticketToken)
		req.Header.Set("Accept", "multipart/mixed")
		req.Header.Set("User-Agent", userAgent)

		res, err := c.directStreamHTTPClient().Do(req)
		if err != nil {
			return gen.FileDownloadReceipt{}, err
		}
		return decodeDownloadResponse(res, dst)
	}

	q := url.Values{"path": {source}}
	reqPath := "/compute/v1/sandboxes/" + url.PathEscape(sandboxID) + "/files"
	req, err := c.newAuthorizedRequest(ctx, http.MethodGet, reqPath, q, nil, true)
	if err != nil {
		return gen.FileDownloadReceipt{}, err
	}
	req.Header.Set("Accept", "multipart/mixed")

	res, err := c.streamHTTPClient().Do(req)
	if err != nil {
		return gen.FileDownloadReceipt{}, err
	}
	return decodeDownloadResponse(res, dst)
}

type stickyErrReader struct {
	r   io.Reader
	err error
}

func (s *stickyErrReader) Read(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, err := s.r.Read(p)
	s.err = err
	return n, err
}

func nextDownloadPart(mr *multipart.Reader, expectedMedia string) (*multipart.Part, error) {
	part, err := mr.NextRawPart()
	if err != nil {
		return nil, fmt.Errorf("missing download %s part: %w", expectedMedia, err)
	}
	media, _, err := mime.ParseMediaType(part.Header.Get("Content-Type"))
	if err != nil || media != expectedMedia || part.Header.Get("Content-Transfer-Encoding") != "" {
		return nil, fmt.Errorf("invalid download %s part", expectedMedia)
	}
	return part, nil
}

func readMultipartDownload(body io.Reader, boundary string, dst io.Writer) (gen.FileDownloadReceipt, error) {
	tracked := &stickyErrReader{r: body}
	mr := multipart.NewReader(tracked, boundary)

	filePart, err := nextDownloadPart(mr, "application/octet-stream")
	if err != nil {
		return gen.FileDownloadReceipt{}, err
	}
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(dst, hasher), filePart)
	if err != nil {
		return gen.FileDownloadReceipt{}, fmt.Errorf("incomplete download: %w", err)
	}

	receiptPart, err := nextDownloadPart(mr, "application/json")
	if err != nil {
		return gen.FileDownloadReceipt{}, err
	}
	raw, err := io.ReadAll(io.LimitReader(receiptPart, 1025))
	if err != nil || len(raw) > 1024 {
		return gen.FileDownloadReceipt{}, errors.New("download receipt is incomplete or too large")
	}

	var parsed struct {
		Size   *int64 `json:"size"`
		SHA256 string `json:"sha256"`
	}
	actualDigest := hex.EncodeToString(hasher.Sum(nil))
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Size == nil ||
		*parsed.Size != size || !strings.EqualFold(parsed.SHA256, actualDigest) {
		return gen.FileDownloadReceipt{}, errors.New("download size or SHA-256 receipt missing or invalid")
	}

	if _, err := mr.NextRawPart(); err == nil {
		return gen.FileDownloadReceipt{}, errors.New("unexpected part after download receipt")
	} else if !errors.Is(err, io.EOF) {
		return gen.FileDownloadReceipt{}, fmt.Errorf("download must end after completion receipt: %w", err)
	}
	// Drain to transport EOF so a late disconnect cannot publish a successful download.
	if _, err := io.Copy(io.Discard, tracked); err != nil {
		return gen.FileDownloadReceipt{}, fmt.Errorf("incomplete download response: %w", err)
	}
	return gen.FileDownloadReceipt{Size: size, Sha256: actualDigest}, nil
}
