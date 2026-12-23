package hub

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestIsHubEndpointMissing_StructuredVsBare guards the prod incident
// where a 404 "module not found" (structured hub error envelope) was
// misclassified as "the hub-mediated endpoint is missing", triggering a
// misleading legacy-flow fallback that also failed. Only a bare/non-JSON
// 404 (an older hub with no such route) is endpoint-missing.
func TestIsHubEndpointMissing_StructuredVsBare(t *testing.T) {
	cases := []struct {
		err     error
		name    string
		missing bool
		modNF   bool
	}{
		{name: "bare 404 (old hub, no route)", err: &hubStatusError{statusCode: 404, body: "404 page not found\n"}, missing: true, modNF: false},
		{name: "empty 404", err: &hubStatusError{statusCode: 404, body: ""}, missing: true, modNF: false},
		{name: "structured module not_found", err: &hubStatusError{statusCode: 404, body: `{"error":{"code":"not_found","message":"resource not found"}}`}, missing: false, modNF: true},
		{name: "structured other not_found code", err: &hubStatusError{statusCode: 404, body: `{"error":{"code":"version_not_found"}}`}, missing: false, modNF: false},
		{name: "405 method not allowed", err: &hubStatusError{statusCode: http.StatusMethodNotAllowed, body: ""}, missing: true, modNF: false},
		{name: "409 version exists", err: &hubStatusError{statusCode: 409, body: `{"error":{"code":"version_exists"}}`}, missing: false, modNF: false},
		{name: "403 forbidden", err: &hubStatusError{statusCode: 403, body: `{"error":{"code":"forbidden"}}`}, missing: false, modNF: false},
		{name: "non-hub error", err: assertErr("boom"), missing: false, modNF: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.missing, IsHubEndpointMissing(c.err), "IsHubEndpointMissing")
			assert.Equal(t, c.modNF, IsModuleNotFound(c.err), "IsModuleNotFound")
		})
	}
}

type assertErr string

func (e assertErr) Error() string { return string(e) }

func TestIsRetryable_HubUnavailable(t *testing.T) {
	assert.True(t, isRetryable(&UnavailableError{RetryAfter: "1"}))
	assert.True(t, isRetryable(&UnavailableError{Detail: "connection refused"}))
	assert.True(t, isRetryable(fmt.Errorf("get manifest: %w", &UnavailableError{})))
}

func TestRetryDo_OnRetryReportsEachWait(t *testing.T) {
	type call struct{ attempt, max int }
	var calls []call
	cfg := RetryConfig{
		MaxAttempts:    3,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     time.Millisecond,
		BackoffFactor:  1,
		OnRetry: func(attempt, maxAttempts int, wait time.Duration, err error) {
			assert.Equal(t, time.Millisecond, wait)
			assert.ErrorIs(t, err, ErrHubUnavailable)
			calls = append(calls, call{attempt, maxAttempts})
		},
	}

	err := retryDo(context.Background(), cfg, func(int) error { return &UnavailableError{Detail: "down"} })

	assert.ErrorIs(t, err, ErrHubUnavailable)
	assert.Equal(t, []call{{1, 3}, {2, 3}}, calls)

	calls = nil
	err = retryDo(context.Background(), cfg, func(int) error { return ErrModuleNotFound })
	assert.ErrorIs(t, err, ErrModuleNotFound)
	assert.Empty(t, calls)
}
