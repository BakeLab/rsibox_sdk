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
