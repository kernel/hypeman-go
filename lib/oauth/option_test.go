package oauth_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kernel/hypeman-go"
	"github.com/kernel/hypeman-go/lib/oauth"
	"github.com/kernel/hypeman-go/option"
)

type tokenSourceFunc func(ctx context.Context) (string, error)

func (f tokenSourceFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

type attempt struct {
	authorization []string
	retryCount    string
}

// flakyServer answers 503 to the first failures requests, asking for an
// immediate retry, and records every request.
func flakyServer(t *testing.T, failures int) (*httptest.Server, func() []attempt) {
	var mu sync.Mutex
	var attempts []attempt
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, attempt{authorization: r.Header.Values("Authorization"), retryCount: r.Header.Get("X-Stainless-Retry-Count")})
		w.Header().Set("Content-Type", "application/json")
		if len(attempts) <= failures {
			w.Header().Set("Retry-After-Ms", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"code":"unavailable","message":"try again"}`)
			return
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []attempt {
		mu.Lock()
		defer mu.Unlock()
		return attempts
	}
}

// rotating returns token-1, token-2, ... so that each call is told apart.
func rotating() (oauth.TokenSource, *atomic.Int32) {
	var calls atomic.Int32
	return tokenSourceFunc(func(context.Context) (string, error) {
		return fmt.Sprintf("token-%d", calls.Add(1)), nil
	}), &calls
}

func TestWithTokenSourceAuthenticatesEveryAttempt(t *testing.T) {
	want := []attempt{
		{authorization: []string{"Bearer token-1"}, retryCount: "0"},
		{authorization: []string{"Bearer token-2"}, retryCount: "1"},
		{authorization: []string{"Bearer token-3"}, retryCount: "2"},
	}

	t.Run("replaces the API key given before it", func(t *testing.T) {
		srv, attempts := flakyServer(t, 2)
		ts, calls := rotating()
		client := hypeman.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("static-key"), oauth.WithTokenSource(ts))
		res, err := client.Health.Check(context.Background())
		require.NoError(t, err)
		assert.Equal(t, hypeman.HealthCheckResponseStatusOk, res.Status)
		assert.Equal(t, want, attempts())
		assert.EqualValues(t, 3, calls.Load())
	})

	t.Run("replaces the API key given after it", func(t *testing.T) {
		srv, attempts := flakyServer(t, 2)
		ts, _ := rotating()
		client := hypeman.NewClient(option.WithBaseURL(srv.URL), oauth.WithTokenSource(ts), option.WithAPIKey("static-key"))
		_, err := client.Health.Check(context.Background(), option.WithAPIKey("request-key"))
		require.NoError(t, err)
		assert.Equal(t, want, attempts())
	})

	t.Run("replaces the API key from the environment", func(t *testing.T) {
		t.Setenv("HYPEMAN_API_KEY", "environment-key")
		srv, attempts := flakyServer(t, 2)
		ts, _ := rotating()
		client := hypeman.NewClient(option.WithBaseURL(srv.URL), oauth.WithTokenSource(ts))
		_, err := client.Health.Check(context.Background())
		require.NoError(t, err)
		assert.Equal(t, want, attempts())
	})

	t.Run("as a request option, with a body", func(t *testing.T) {
		srv, attempts := flakyServer(t, 2)
		ts, _ := rotating()
		client := hypeman.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("static-key"))
		var out map[string]any
		err := client.Post(context.Background(), "anything", map[string]string{"name": "value"}, &out, oauth.WithTokenSource(ts))
		require.NoError(t, err)
		assert.Equal(t, want, attempts())
	})

	t.Run("on the last attempt when every attempt fails", func(t *testing.T) {
		srv, attempts := flakyServer(t, 10)
		ts, calls := rotating()
		client := hypeman.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("static-key"), oauth.WithTokenSource(ts))
		_, err := client.Health.Check(context.Background())
		var apiErr *hypeman.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, want, attempts())
		assert.EqualValues(t, 3, calls.Load())
	})
}

func TestWithTokenSourcePassesTheRequestContext(t *testing.T) {
	type key struct{}
	srv, _ := flakyServer(t, 0)
	var got any
	ts := tokenSourceFunc(func(ctx context.Context) (string, error) {
		got = ctx.Value(key{})
		return "token", nil
	})
	client := hypeman.NewClient(option.WithBaseURL(srv.URL), oauth.WithTokenSource(ts))
	_, err := client.Health.Check(context.WithValue(context.Background(), key{}, "value"))
	require.NoError(t, err)
	assert.Equal(t, "value", got)
}

func TestWithTokenSourceFailureSendsNothing(t *testing.T) {
	srv, attempts := flakyServer(t, 0)
	cause := errors.New("no token")
	var calls atomic.Int32
	ts := tokenSourceFunc(func(context.Context) (string, error) {
		calls.Add(1)
		return "", cause
	})
	client := hypeman.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("static-key"), oauth.WithTokenSource(ts))

	res, err := client.Health.Check(context.Background())
	require.ErrorIs(t, err, cause)
	assert.Equal(t, "oauth: get token: no token", err.Error())
	assert.Nil(t, res)
	assert.Empty(t, attempts())
	assert.EqualValues(t, 1, calls.Load(), "a failing token source is not retried")
}

func TestWithTokenSourceUsesTheFallbackToken(t *testing.T) {
	srv, attempts := flakyServer(t, 0)
	failing := tokenSourceFunc(func(context.Context) (string, error) { return "", errors.New("no token") })
	var fallbacks atomic.Int32
	ts := oauth.Fallback(failing, oauth.StaticTokenSource("static-key"), func(context.Context, error) { fallbacks.Add(1) })
	client := hypeman.NewClient(option.WithBaseURL(srv.URL), oauth.WithTokenSource(ts))

	_, err := client.Health.Check(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []attempt{{authorization: []string{"Bearer static-key"}, retryCount: "0"}}, attempts())
	assert.EqualValues(t, 1, fallbacks.Load())
}
