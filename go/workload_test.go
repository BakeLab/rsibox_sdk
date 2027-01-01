package rsibox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkloadProofBoundaries(t *testing.T) {
	calls := 0
	w := &workloadCredential{request: func(context.Context) ([]byte, error) {
		calls++
		return []byte(fmt.Sprintf(`{"token":"bbw1.proof%d","expires_at":%d}`, calls, time.Now().Unix()+55)), nil
	}}
	client := &Client{workload: w}
	for _, target := range []string{"https://other.example/compute/v1/sandboxes", DefaultBaseURL + "/v1/keys"} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		if client.authorize(req) == nil || calls != 0 || req.Header.Get("Authorization") != "" {
			t.Fatal("proof outside compute")
		}
	}
	for i, want := range []string{"bbw1.proof1", "bbw1.proof1", "bbw1.proof2"} {
		if i == 2 {
			w.proof.ExpiresAt = time.Now().Unix() + 2
		}
		req, _ := http.NewRequest(http.MethodGet, DefaultBaseURL+"/compute/v1/sandboxes", nil)
		if err := client.authorize(req); err != nil || req.Header.Get("Authorization") != "Bearer "+want {
			t.Fatalf("request %d: %v", i, err)
		}
	}
}

func TestWorkloadProofFailsClosed(t *testing.T) {
	for _, raw := range []string{"secret", `{"token":"bbw1.secret","expires_at":1}`, `{"token":"other.secret","expires_at":9999999999}`, ""} {
		w := &workloadCredential{request: func(context.Context) ([]byte, error) {
			if raw == "" {
				return nil, errors.New("secret diagnostic")
			}
			return []byte(raw), nil
		}}
		if got, err := w.token(t.Context()); err == nil || got != "" || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid proof accepted or disclosed")
		}
	}
}

func TestWorkloadCredentialSelection(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("RSIBOX_API_URL", "")
	t.Setenv("RSIBOX_PROJECT", "")
	t.Setenv("RSIBOX_API_KEY", "")
	available := func() bool { return true }
	if _, err := resolveConfig("https://other.example", "", "", available); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected credential for custom origin")
	}
	if _, err := resolveConfig("", "", "", func() bool { return false }); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected credential outside guest")
	}
	cfg, err := resolveConfig("", "", "", available)
	if err != nil || cfg.Workload == nil || cfg.Token != "" || cfg.Project != "" {
		t.Fatal("guest identity not selected")
	}
	path, err := StateFilePath("session", DefaultBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"access_token":"saved"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"saved", "env", "explicit"} {
		option := ""
		if want == "env" {
			t.Setenv("RSIBOX_API_KEY", want)
		}
		if want == "explicit" {
			option = want
		}
		cfg, err = resolveConfig("", option, "", available)
		if err != nil || cfg.Workload != nil || cfg.Token != want {
			t.Fatalf("credential precedence for %s", want)
		}
	}
}

func TestWorkloadProofClockSkewTolerance(t *testing.T) {
	// Proofs slightly past +60s due to CP/guest clock skew (up to +maxWorkloadProofTTL+workloadClockSkewSlack)
	// should be accepted, while proofs beyond the slack must still be rejected.
	for _, offset := range []int64{61, maxWorkloadProofTTL + workloadClockSkewSlack} {
		w := &workloadCredential{request: func(context.Context) ([]byte, error) {
			return []byte(fmt.Sprintf(`{"token":"bbw1.skew_%d","expires_at":%d}`, offset, time.Now().Unix()+offset)), nil
		}}
		before := time.Now().Unix()
		tok, err := w.token(t.Context())
		after := time.Now().Unix()
		if err != nil {
			t.Fatalf("offset +%ds rejected: %v", offset, err)
		}
		want := fmt.Sprintf("bbw1.skew_%d", offset)
		if tok != want {
			t.Fatalf("offset +%ds token = %q, want %q", offset, tok, want)
		}
		// Cached expiry must be capped to local TTL so refresh margin stays clean.
		if w.proof.ExpiresAt > after+maxWorkloadProofTTL || w.proof.ExpiresAt < before+maxWorkloadProofTTL {
			t.Fatalf("offset +%ds cached ExpiresAt = %d, want in [%d, %d]", offset, w.proof.ExpiresAt, before+maxWorkloadProofTTL, after+maxWorkloadProofTTL)
		}
	}

	// Beyond maxWorkloadProofTTL + workloadClockSkewSlack must fail closed.
	w := &workloadCredential{request: func(context.Context) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"token":"bbw1.too_far","expires_at":%d}`, time.Now().Unix()+maxWorkloadProofTTL+workloadClockSkewSlack+2)), nil
	}}
	if got, err := w.token(t.Context()); err == nil || got != "" {
		t.Fatalf("excessive skew proof accepted: tok=%q err=%v", got, err)
	}
}

func TestWorkloadFallbackWithUnsetHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("RSIBOX_API_URL", "")
	t.Setenv("RSIBOX_PROJECT", "")
	t.Setenv("RSIBOX_API_KEY", "")

	// ReadSession treats unavailable HOME as absent session (os.ErrNotExist) rather than fatal.
	if _, err := ReadSession(DefaultBaseURL); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadSession with unset HOME: err = %v, want os.ErrNotExist", err)
	}

	// In a recursive guest VM, unset HOME cleanly falls back to @bb-workload identity.
	cfg, err := resolveConfig("", "", "", func() bool { return true })
	if err != nil || cfg.Workload == nil || cfg.Token != "" {
		t.Fatalf("resolveConfig with unset HOME in guest: cfg=%+v err=%v", cfg, err)
	}

	// Outside a guest VM, unset HOME still returns os.ErrNotExist.
	if _, err := resolveConfig("", "", "", func() bool { return false }); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolveConfig with unset HOME outside guest: err = %v, want os.ErrNotExist", err)
	}

	// Explicit API key with unset HOME and no RSIBOX_PROJECT should also succeed
	// without failing in readSavedProject.
	cfg, err = resolveConfig("", "rsi_explicit_token", "", func() bool { return false })
	if err != nil || cfg.Token != "rsi_explicit_token" || cfg.Workload != nil {
		t.Fatalf("resolveConfig with explicit token and unset HOME: cfg=%+v err=%v", cfg, err)
	}

	// Explicit invalid XDG_CONFIG_HOME must still fail rather than silently falling back.
	t.Setenv("XDG_CONFIG_HOME", "relative/path")
	if _, err := resolveConfig("", "", "", func() bool { return true }); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolveConfig with relative XDG_CONFIG_HOME: err = %v, want non-NotExist error", err)
	}
}
