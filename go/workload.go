package rsibox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	guestAgent             = "/usr/bin/bb-guest-agent"
	maxWorkloadProofTTL    = 60
	workloadClockSkewSlack = 15
	workloadRefreshMargin  = 10
)

func hasGuestAgent() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	info, err := os.Stat(guestAgent)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

func requestWorkloadProof(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, guestAgent, "secret", "request", "@bb-workload", "--path", "/v1/workload/identity").Output()
}

type workloadProof struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
}

// Keep proofs in memory for this client only. Long polls and retries can
// outlive the original proof, so resolve it at each request boundary.
type workloadCredential struct {
	mu      sync.Mutex
	request func(context.Context) ([]byte, error)
	proof   workloadProof
}

func (w *workloadCredential) token(ctx context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now().Unix()
	if w.proof.ExpiresAt > now+workloadRefreshMargin {
		return w.proof.Token, nil
	}
	raw, err := w.request(ctx)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var proof workloadProof
	now = time.Now().Unix()
	if err != nil || json.Unmarshal(raw, &proof) != nil ||
		!strings.HasPrefix(proof.Token, "bbw1.") || !ValidToken(proof.Token) ||
		proof.ExpiresAt <= now || proof.ExpiresAt > now+maxWorkloadProofTTL+workloadClockSkewSlack {
		return "", errors.New("Box identity unavailable or expired. Use a Box created with --recursive or supply an API key")
	}
	// Cap the cached expiry to the local TTL bound so positive control-plane
	// clock skew cannot delay proof refresh past the server-side lifetime.
	if maxExp := now + maxWorkloadProofTTL; proof.ExpiresAt > maxExp {
		proof.ExpiresAt = maxExp
	}
	w.proof = proof
	return proof.Token, nil
}

func (c *Client) authorize(req *http.Request) error {
	token := c.token
	if c.workload != nil {
		if req.URL.Scheme+"://"+req.URL.Host != DefaultBaseURL || !strings.HasPrefix(req.URL.Path, "/compute/") {
			return errors.New("Box identity is only available for project compute at rsibox.ai")
		}
		var err error
		token, err = c.workload.token(req.Context())
		if err != nil {
			return err
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}
