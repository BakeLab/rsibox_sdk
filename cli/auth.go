package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	rsibox "github.com/BakeLab/rsibox_sdk/go"
	"github.com/spf13/cobra"
)

const (
	deviceClientID  = "rsibox-cli"
	deviceCodeGrant = "urn:ietf:params:oauth:grant-type:device_code"
)

var (
	accountIDRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	projectSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}$`)
	userCodeRe    = regexp.MustCompile(`^[A-Za-z0-9-]{4,32}$`)

	// deviceDefaultPollInterval and devicePollMinInterval can be lowered in tests.
	deviceDefaultPollInterval = 5 * time.Second
	devicePollMinInterval     = time.Second
)

func writePrivateJSON(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, ".rsibox-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

type authAPIError struct {
	status int
	code   string
	detail string
}

func (e *authAPIError) Error() string {
	if e.detail != "" {
		return fmt.Sprintf("%s (HTTP %d): %s", e.code, e.status, e.detail)
	}
	return fmt.Sprintf("%s (HTTP %d)", e.code, e.status)
}

func authPostJSON(ctx context.Context, hc *http.Client, origin, path, bearer string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "rsibox-cli/"+version)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if out == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			return nil
		}
		return json.NewDecoder(res.Body).Decode(out)
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
	var parsed struct {
		Error            json.RawMessage `json:"error"`
		ErrorDescription string          `json:"error_description"`
		Detail           string          `json:"detail"`
		Message          string          `json:"message"`
	}
	ae := &authAPIError{status: res.StatusCode, code: "gateway_error"}
	if json.Unmarshal(raw, &parsed) == nil {
		var flat string
		if len(parsed.Error) > 0 && json.Unmarshal(parsed.Error, &flat) == nil && flat != "" {
			ae.code = strings.TrimSpace(flat)
		} else {
			var nested struct {
				Code   string `json:"code"`
				Detail string `json:"detail"`
			}
			if len(parsed.Error) > 0 && json.Unmarshal(parsed.Error, &nested) == nil {
				if nested.Code != "" {
					ae.code = strings.TrimSpace(nested.Code)
				}
				ae.detail = strings.TrimSpace(nested.Detail)
			}
		}
		if ae.detail == "" {
			for _, cand := range []string{parsed.ErrorDescription, parsed.Detail, parsed.Message} {
				if strings.TrimSpace(cand) != "" {
					ae.detail = strings.TrimSpace(cand)
					break
				}
			}
		}
	}
	return ae
}

func newAuthHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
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
		},
	}
}

func sameOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func loginCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "login",
		Short: "Sign in with a browser (OAuth Device Flow) or verify RSIBOX_API_KEY",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if os.Getenv("RSIBOX_API_KEY") != "" {
				c, err := rsibox.NewClient()
				if err != nil {
					return err
				}
				if _, err := c.ListProjects(ctx); err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "Authenticated with RSIBOX_API_KEY")
				return err
			}

			origin, err := rsibox.ResolveOrigin("")
			if err != nil {
				return err
			}
			session, err := runDeviceLogin(ctx, origin, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			// Fetch account identity so project preferences persist across re-logins.
			if c, err := rsibox.NewClient(rsibox.WithBaseURL(origin), rsibox.WithAPIKey(session.AccessToken)); err == nil {
				if me, err := c.GetMe(ctx); err == nil && me.User != nil && me.Organization != nil &&
					accountIDRe.MatchString(me.User.Id) && accountIDRe.MatchString(me.Organization.Id) {
					session.Account = me.User.Id + "/" + me.Organization.Id
				}
			}

			path, err := rsibox.StateFilePath("session", origin)
			if err != nil {
				return err
			}
			if err := writePrivateJSON(path, session); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Signed in to "+origin)
			return err
		},
	}
}

func runDeviceLogin(ctx context.Context, origin string, errOut io.Writer) (rsibox.SavedSession, error) {
	hc := newAuthHTTPClient(30 * time.Second)
	var device struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	err := authPostJSON(ctx, hc, origin, "/api/auth/device/code", "", map[string]string{
		"client_id": deviceClientID,
	}, &device)
	if err != nil {
		return rsibox.SavedSession{}, err
	}
	if !sameOrigin(device.VerificationURI, origin) || !userCodeRe.MatchString(device.UserCode) ||
		device.DeviceCode == "" || device.ExpiresIn <= 0 || device.ExpiresIn > 86400 ||
		device.Interval < 0 || device.Interval > device.ExpiresIn {
		return rsibox.SavedSession{}, errors.New("invalid RSIBox device authorization response")
	}

	if _, err := fmt.Fprintf(errOut, "Open %s and enter code %s\n", device.VerificationURI, device.UserCode); err != nil {
		return rsibox.SavedSession{}, err
	}

	pollCtx, cancel := context.WithTimeout(ctx, time.Duration(device.ExpiresIn)*time.Second)
	defer cancel()

	interval := time.Duration(device.Interval) * time.Second
	if interval == 0 {
		interval = deviceDefaultPollInterval
	}
	if interval < devicePollMinInterval {
		interval = devicePollMinInterval
	}

	reqBody := map[string]string{
		"client_id":   deviceClientID,
		"grant_type":  deviceCodeGrant,
		"device_code": device.DeviceCode,
	}
	for {
		timer := time.NewTimer(interval)
		select {
		case <-pollCtx.Done():
			timer.Stop()
			if errors.Is(pollCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return rsibox.SavedSession{}, errors.New("device code expired; run rsibox login again")
			}
			return rsibox.SavedSession{}, pollCtx.Err()
		case <-timer.C:
		}

		var grant struct {
			AccessToken string `json:"access_token"`
			TokenType   string `json:"token_type"`
			ExpiresIn   int64  `json:"expires_in"`
		}
		err := authPostJSON(pollCtx, hc, origin, "/api/auth/device/token", "", reqBody, &grant)
		var ae *authAPIError
		if errors.As(err, &ae) && ae.status == http.StatusBadRequest {
			switch ae.code {
			case "authorization_pending":
				continue
			case "slow_down":
				interval += 5 * time.Second
				continue
			}
		}
		if err != nil {
			return rsibox.SavedSession{}, err
		}
		if !rsibox.ValidToken(grant.AccessToken) || strings.HasPrefix(grant.AccessToken, "rsi_") ||
			!strings.EqualFold(grant.TokenType, "Bearer") || grant.ExpiresIn <= 0 || grant.ExpiresIn > 366*86400 {
			return rsibox.SavedSession{}, errors.New("invalid RSIBox session token response")
		}
		return rsibox.SavedSession{
			AccessToken: grant.AccessToken,
			ExpiresAt:   time.Now().Unix() + grant.ExpiresIn,
		}, nil
	}
}

func logoutCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Sign out and remove the saved gateway session",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			origin, err := rsibox.ResolveOrigin("")
			if err != nil {
				return err
			}
			path, err := rsibox.StateFilePath("session", origin)
			if err != nil {
				return err
			}
			session, readErr := rsibox.ReadSession(origin)
			var revokeErr error
			if readErr == nil {
				revokeCtx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
				defer cancel()
				hc := newAuthHTTPClient(15 * time.Second)
				err := authPostJSON(revokeCtx, hc, origin, "/api/auth/sign-out", session.AccessToken, struct{}{}, nil)
				var ae *authAPIError
				if err != nil && !(errors.As(err, &ae) && ae.status == http.StatusUnauthorized) {
					revokeErr = err
				}
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if revokeErr != nil {
				return fmt.Errorf("removed local session for %s, but gateway sign-out failed: %w", origin, revokeErr)
			}
			if errors.Is(readErr, os.ErrNotExist) {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "No saved session for "+origin)
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Signed out of "+origin)
			return err
		},
	}
}

type doctorCheck struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	LatencyMs *int64 `json:"latency_ms,omitempty"`
	Hint      string `json:"hint,omitempty"`
}

type doctorReport struct {
	OK     bool          `json:"ok"`
	Checks []doctorCheck `json:"checks"`
}

func doctorCommand(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose CLI configuration, authentication, API connectivity, and project",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			checks := runDoctorChecks(cmd.Context(), a)
			report := doctorReport{
				OK:     !slices.ContainsFunc(checks, func(c doctorCheck) bool { return c.Status == "fail" }),
				Checks: checks,
			}
			if asJSON {
				if err := writeJSON(cmd.OutOrStdout(), report); err != nil {
					return err
				}
			} else {
				badges := map[string]string{"ok": "[OK]  ", "warn": "[WARN]", "fail": "[FAIL]"}
				for _, c := range report.Checks {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %-8s %s\n", badges[c.Status], c.Name, c.Detail); err != nil {
						return err
					}
					if c.Hint != "" && c.Status != "ok" {
						if _, err := fmt.Fprintf(cmd.OutOrStdout(), "       Hint: %s\n", c.Hint); err != nil {
							return err
						}
					}
				}
			}
			if !report.OK {
				return &exitError{code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output diagnostics as JSON")
	return cmd
}

func runDoctorChecks(ctx context.Context, a *app) []doctorCheck {
	bin := invokedName()
	checks := []doctorCheck{
		{
			Name:   "cli",
			Status: "ok",
			Detail: fmt.Sprintf("%s %s (%s %s/%s)", bin, version, runtime.Version(), runtime.GOOS, runtime.GOARCH),
		},
	}

	origin, originErr := rsibox.ResolveOrigin("")
	cfgDir, cfgErr := rsibox.ConfigDir()
	if originErr != nil {
		return append(checks,
			doctorCheck{Name: "config", Status: "fail", Detail: originErr.Error(), Hint: "Set RSIBOX_API_URL to https://rsibox.ai or unset it"},
			doctorCheck{Name: "auth", Status: "fail", Detail: "skipped (invalid API URL)", Hint: "Fix RSIBOX_API_URL and retry"},
			doctorCheck{Name: "api", Status: "fail", Detail: "skipped (invalid API URL)"},
			doctorCheck{Name: "project", Status: "warn", Detail: "skipped (invalid API URL)"},
		)
	}
	c, err := a.client()
	if cfgErr != nil {
		if err == nil && os.Getenv("XDG_CONFIG_HOME") == "" {
			checks = append(checks, doctorCheck{Name: "config", Status: "ok", Detail: fmt.Sprintf("%s (no config dir: %v)", origin, cfgErr)})
		} else {
			hint := "Set XDG_CONFIG_HOME to an absolute path or unset it"
			if os.Getenv("XDG_CONFIG_HOME") == "" {
				hint = "Set HOME or XDG_CONFIG_HOME to an absolute path"
			}
			checks = append(checks, doctorCheck{Name: "config", Status: "fail", Detail: cfgErr.Error(), Hint: hint})
		}
	} else {
		checks = append(checks, doctorCheck{Name: "config", Status: "ok", Detail: fmt.Sprintf("%s (config: %s)", origin, cfgDir)})
	}

	if err != nil {
		return append(checks,
			doctorCheck{Name: "auth", Status: "fail", Detail: err.Error(), Hint: fmt.Sprintf("Run '%s login' or set RSIBOX_API_KEY", bin)},
			doctorCheck{Name: "api", Status: "fail", Detail: "skipped (no credentials)"},
			doctorCheck{Name: "project", Status: "warn", Detail: "skipped (no credentials)"},
		)
	}

	if c.UsesWorkloadIdentity() {
		// The Box proof is intentionally scoped to compute. Health also verifies
		// the source Box and its current project membership at the gateway.
		start := time.Now()
		health, err := c.ComputeHealth(ctx)
		ms := time.Since(start).Milliseconds()
		if err != nil {
			return append(checks, doctorCheck{Name: "auth", Status: "fail", Detail: err.Error(), LatencyMs: &ms, Hint: "Check that this Box was created with --recursive and can reach rsibox.ai"})
		}
		api := doctorCheck{Name: "api", Status: "ok", Detail: "compute gateway healthy", LatencyMs: &ms}
		if !health.Ok {
			api.Status = "fail"
			api.Detail = "compute gateway reported ok=false"
		}
		return append(checks,
			doctorCheck{Name: "auth", Status: "ok", Detail: "Box workload identity"},
			api,
			doctorCheck{Name: "project", Status: "ok", Detail: "Bound to the creating project"},
		)
	}

	// Auth check: GET /v1/me
	start := time.Now()
	me, meErr := c.GetMe(ctx)
	meMs := time.Since(start).Milliseconds()
	if meErr != nil {
		checks = append(checks, doctorCheck{
			Name: "auth", Status: "fail", Detail: meErr.Error(), LatencyMs: &meMs,
			Hint: fmt.Sprintf("Run '%s login' or verify RSIBOX_API_KEY", bin),
		})
	} else {
		userEmail := "unknown"
		if me.User != nil && me.User.Email != "" {
			userEmail = me.User.Email
		}
		orgSlug := "unknown"
		if me.Organization != nil && me.Organization.Slug != "" {
			orgSlug = me.Organization.Slug
		}
		checks = append(checks, doctorCheck{
			Name: "auth", Status: "ok",
			Detail:    fmt.Sprintf("%s (%s via %s)", userEmail, orgSlug, me.Via),
			LatencyMs: &meMs,
		})
	}

	// API check: GET /compute/healthz
	start = time.Now()
	health, healthErr := c.ComputeHealth(ctx)
	healthMs := time.Since(start).Milliseconds()
	if healthErr != nil {
		checks = append(checks, doctorCheck{Name: "api", Status: "fail", Detail: healthErr.Error(), LatencyMs: &healthMs})
	} else if !health.Ok {
		checks = append(checks, doctorCheck{Name: "api", Status: "fail", Detail: "compute gateway reported ok=false", LatencyMs: &healthMs})
	} else {
		checks = append(checks, doctorCheck{Name: "api", Status: "ok", Detail: fmt.Sprintf("healthy (%dms)", healthMs), LatencyMs: &healthMs})
	}

	// Project check: GET /v1/projects
	projects, projErr := c.ListProjects(ctx)
	if projErr != nil {
		checks = append(checks, doctorCheck{Name: "project", Status: "warn", Detail: "could not list projects: " + projErr.Error()})
		return checks
	}
	active := c.Project()
	if active == "" {
		checks = append(checks, doctorCheck{
			Name: "project", Status: "warn",
			Detail: fmt.Sprintf("no default project selected (%d accessible)", len(projects.Items)),
			Hint:   fmt.Sprintf("Run '%s project use <slug>' (see '%s project list')", bin, bin),
		})
		return checks
	}
	found := false
	for _, p := range projects.Items {
		if p.Slug == active {
			found = true
			break
		}
	}
	if !found {
		checks = append(checks, doctorCheck{
			Name: "project", Status: "fail",
			Detail: fmt.Sprintf("project %q not found or not accessible", active),
			Hint:   fmt.Sprintf("Run '%s project list' to see accessible projects", bin),
		})
	} else {
		checks = append(checks, doctorCheck{Name: "project", Status: "ok", Detail: active})
	}
	return checks
}
