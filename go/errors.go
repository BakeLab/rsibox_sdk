package rsibox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BakeLab/rsibox_sdk/go/gen"
)

// ErrExecWaitTimeout is returned when waiting for an exec exceeds its deadline.
var ErrExecWaitTimeout = errors.New("rsibox exec wait timed out")

// QuiesceError retains the key needed to safely retry an unconfirmed quiesce.
type QuiesceError struct {
	IdempotencyKey string
	Err            error
}

func (e *QuiesceError) Error() string {
	msg := "sandbox quiesce failed"
	if e.Err != nil {
		msg = "sandbox quiesce: " + e.Err.Error()
	}
	if e.IdempotencyKey != "" {
		msg += fmt.Sprintf(" (retry with idempotency key %s)", e.IdempotencyKey)
	}
	return msg
}
func (e *QuiesceError) Unwrap() error { return e.Err }

// APIError represents an error returned by either the /compute or /v1 gateway APIs.
type APIError struct {
	Status         int
	Code           string
	Detail         string
	Field          string
	Details        *gen.GpuRatioDetails
	RequestID      string
	RetryAfter     time.Duration
	HasRetryAfter  bool
	IdempotencyKey string
}

func (e *APIError) Error() string {
	detail := strings.TrimSpace(e.Detail)
	if detail == "" {
		detail = http.StatusText(e.Status)
	}
	msg := fmt.Sprintf("%s (HTTP %d): %s", e.Code, e.Status, detail)
	if e.Field != "" {
		msg += fmt.Sprintf(" [field=%s]", e.Field)
	}
	if e.RequestID != "" {
		msg += fmt.Sprintf(" (request ID %s)", e.RequestID)
	}
	return msg
}

// IsRetryable reports whether this response invites an automatic retry.
// Per RSIBox gateway rules, only HTTP 429, 502, or 503 with Retry-After are retried.
func (e *APIError) IsRetryable() bool {
	if !e.HasRetryAfter {
		return false
	}
	return e.Status == http.StatusTooManyRequests ||
		e.Status == http.StatusBadGateway ||
		e.Status == http.StatusServiceUnavailable
}

func parseRetryAfter(raw string) (time.Duration, bool) {
	const maxRetryAfter = 365 * 24 * time.Hour
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs >= 0 {
		if secs >= maxRetryAfter.Seconds() {
			return maxRetryAfter, true
		}
		return time.Duration(secs * float64(time.Second)), true
	}
	if when, err := http.ParseTime(raw); err == nil {
		d := time.Until(when)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func parseAPIError(res *http.Response, idempotencyKey string) *APIError {
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	retryAfter, hasRetryAfter := parseRetryAfter(res.Header.Get("Retry-After"))
	apiErr := &APIError{
		Status:         res.StatusCode,
		Code:           strings.TrimSpace(res.Header.Get("X-BB-Error-Code")),
		RequestID:      strings.TrimSpace(res.Header.Get("X-Request-Id")),
		RetryAfter:     retryAfter,
		HasRetryAfter:  hasRetryAfter,
		IdempotencyKey: idempotencyKey,
	}

	var raw struct {
		Error   json.RawMessage      `json:"error"`
		Message string               `json:"message"`
		Detail  string               `json:"detail"`
		Field   string               `json:"field"`
		Details *gen.GpuRatioDetails `json:"details"`
	}
	if json.Unmarshal(body, &raw) == nil {
		apiErr.Field = strings.TrimSpace(raw.Field)
		if raw.Details != nil {
			apiErr.Details = raw.Details
		}
		if len(raw.Error) > 0 {
			var flat string
			if json.Unmarshal(raw.Error, &flat) == nil && strings.TrimSpace(flat) != "" {
				apiErr.Code = strings.TrimSpace(flat)
			} else {
				var nested struct {
					Code    string               `json:"code"`
					Detail  string               `json:"detail"`
					Message string               `json:"message"`
					Details *gen.GpuRatioDetails `json:"details"`
				}
				if json.Unmarshal(raw.Error, &nested) == nil {
					if strings.TrimSpace(nested.Code) != "" {
						apiErr.Code = strings.TrimSpace(nested.Code)
					}
					if strings.TrimSpace(nested.Detail) != "" {
						apiErr.Detail = strings.TrimSpace(nested.Detail)
					} else if strings.TrimSpace(nested.Message) != "" {
						apiErr.Detail = strings.TrimSpace(nested.Message)
					}
					if nested.Details != nil {
						apiErr.Details = nested.Details
					}
				}
			}
		}
		if apiErr.Detail == "" {
			if strings.TrimSpace(raw.Detail) != "" {
				apiErr.Detail = strings.TrimSpace(raw.Detail)
			} else if strings.TrimSpace(raw.Message) != "" {
				apiErr.Detail = strings.TrimSpace(raw.Message)
			}
		}
	}

	if apiErr.Code == "" {
		apiErr.Code = "api_error"
	}
	if apiErr.Detail == "" {
		trimmed := strings.TrimSpace(string(body))
		if len(trimmed) > 256 {
			trimmed = trimmed[:256]
		}
		apiErr.Detail = trimmed
	}
	return apiErr
}
