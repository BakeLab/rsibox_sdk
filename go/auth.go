package rsibox

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DefaultBaseURL is the production RSIBox gateway origin.
const DefaultBaseURL = "https://rsibox.ai"

var (
	accountIDPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	projectSlugPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}$`)
	idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	errHomeDirUnavailable = errors.New("home directory unavailable")
)

// SavedSession represents a persisted RSIBox CLI/SDK login session.
type SavedSession struct {
	AccessToken string `json:"access_token"`
	ExpiresAt   int64  `json:"expires_at"`
	Account     string `json:"account,omitempty"`
}

type resolvedConfig struct {
	Workload *workloadCredential
	BaseURL  string
	Token    string
	Project  string
}

// ResolveOrigin resolves and validates the RSIBox gateway origin from raw,
// falling back to RSIBOX_API_URL and then DefaultBaseURL.
func ResolveOrigin(raw string) (string, error) {
	if raw == "" {
		raw = os.Getenv("RSIBOX_API_URL")
	}
	if raw == "" {
		raw = DefaultBaseURL
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("RSIBOX_API_URL must be an HTTPS gateway origin (HTTP is allowed on loopback hosts)")
	}
	if p := u.Port(); p != "" {
		portNum, pErr := strconv.Atoi(p)
		if pErr != nil || portNum < 1 || portNum > 65535 {
			return "", errors.New("RSIBOX_API_URL has an invalid port")
		}
	}
	if u.EscapedPath() != "" && u.EscapedPath() != "/" {
		return "", errors.New("RSIBOX_API_URL must be an origin without a path")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", errors.New("RSIBOX_API_URL must use HTTPS except on loopback hosts")
		}
	default:
		return "", errors.New("RSIBOX_API_URL must use https (or http on loopback hosts)")
	}
	return scheme + "://" + strings.ToLower(u.Host), nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidToken reports whether token is a non-empty printable ASCII credential.
func ValidToken(token string) bool {
	if token == "" {
		return false
	}
	for _, r := range token {
		if r < '!' || r > '~' {
			return false
		}
	}
	return true
}

// ConfigDir returns the RSIBox configuration directory (under XDG_CONFIG_HOME or ~/.config).
func ConfigDir() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("%w: %w", errHomeDirUnavailable, err)
		}
		base = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_CONFIG_HOME must be absolute")
	}
	return filepath.Join(base, "rsibox"), nil
}

// StateFilePath returns the hashed JSON state file path for kind and scope inside ConfigDir.
func StateFilePath(kind, scope string) (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%x.json", kind, sha256.Sum256([]byte(scope)))), nil
}

// ReadSession loads and validates the saved session for origin.
func ReadSession(origin string) (SavedSession, error) {
	path, err := StateFilePath("session", origin)
	if err != nil {
		if errors.Is(err, errHomeDirUnavailable) {
			return SavedSession{}, fmt.Errorf("no RSIBox credentials found; run rsibox login or set RSIBOX_API_KEY: %w", os.ErrNotExist)
		}
		return SavedSession{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return SavedSession{}, fmt.Errorf("no RSIBox credentials found; run rsibox login or set RSIBOX_API_KEY: %w", err)
	}
	if err != nil {
		return SavedSession{}, fmt.Errorf("cannot read RSIBox session: %w", err)
	}
	var session SavedSession
	if json.Unmarshal(data, &session) != nil || !ValidToken(session.AccessToken) {
		return SavedSession{}, errors.New("invalid RSIBox session; run rsibox login")
	}
	if user, org, ok := strings.Cut(session.Account, "/"); session.Account != "" &&
		(!ok || !accountIDPattern.MatchString(user) || !accountIDPattern.MatchString(org)) {
		session.Account = ""
	}
	return session, nil
}

func projectScope(origin string, session SavedSession) string {
	if session.Account == "" {
		return origin + "\x00" + session.AccessToken
	}
	return origin + "\x00account\x00" + session.Account
}

// CurrentProjectScope returns the project-preference scope key for the active
// credential (RSIBOX_API_KEY if set, otherwise the saved session for origin).
func CurrentProjectScope(origin string) (string, error) {
	if key := os.Getenv("RSIBOX_API_KEY"); key != "" {
		return origin + "\x00" + key, nil
	}
	session, err := ReadSession(origin)
	if err != nil {
		return "", err
	}
	return projectScope(origin, session), nil
}

func readSavedProject(scope string) (string, error) {
	path, err := StateFilePath("project", scope)
	if err != nil {
		if errors.Is(err, errHomeDirUnavailable) {
			return "", nil
		}
		return "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read saved RSIBox project: %w", err)
	}
	var slug string
	if json.Unmarshal(data, &slug) != nil || !projectSlugPattern.MatchString(slug) {
		return "", errors.New("invalid saved RSIBox project; choose one with rsibox project use SLUG")
	}
	return slug, nil
}

func resolveConfig(baseURL, token, project string, guestAvailable func() bool) (resolvedConfig, error) {
	origin, err := ResolveOrigin(baseURL)
	if err != nil {
		return resolvedConfig{}, err
	}

	var scope string
	var workload *workloadCredential
	switch {
	case token != "":
		if !ValidToken(token) {
			return resolvedConfig{}, errors.New("invalid RSIBox API token")
		}
		scope = origin + "\x00" + token
	case os.Getenv("RSIBOX_API_KEY") != "":
		token = os.Getenv("RSIBOX_API_KEY")
		if !ValidToken(token) {
			return resolvedConfig{}, errors.New("invalid RSIBOX_API_KEY")
		}
		scope = origin + "\x00" + token
	default:
		session, err := ReadSession(origin)
		switch {
		case err == nil:
			token = session.AccessToken
			scope = projectScope(origin, session)
		case errors.Is(err, os.ErrNotExist) && origin == DefaultBaseURL && guestAvailable():
			workload = &workloadCredential{request: requestWorkloadProof}
		default:
			return resolvedConfig{}, err
		}
	}

	if project == "" {
		project = os.Getenv("RSIBOX_PROJECT")
	}
	if project == "" && workload == nil {
		saved, err := readSavedProject(scope)
		if err != nil {
			return resolvedConfig{}, err
		}
		project = saved
	}
	if project != "" && !projectSlugPattern.MatchString(project) {
		return resolvedConfig{}, fmt.Errorf("invalid project slug %q", project)
	}

	return resolvedConfig{
		BaseURL:  origin,
		Workload: workload,
		Token:    token,
		Project:  project,
	}, nil
}
