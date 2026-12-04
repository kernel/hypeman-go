package oauth_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

type closeRecorder struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeRecorder) Close() error {
	c.closed.Store(true)
	return nil
}

func TestWithTokenSourceFailureClosesTheRequestBody(t *testing.T) {
	srv, attempts := flakyServer(t, 0)
	failing := tokenSourceFunc(func(context.Context) (string, error) { return "", errors.New("no token") })
	client := hypeman.NewClient(option.WithBaseURL(srv.URL), oauth.WithTokenSource(failing))
	body := &closeRecorder{Reader: strings.NewReader("archive")}

	err := client.Post(context.Background(), "volumes/from-archive", body, nil)
	require.Error(t, err)
	assert.Empty(t, attempts())
	assert.True(t, body.closed.Load())
}

// The client keeps the response of a failed call, and a response names the
// request that was sent.
func TestWithTokenSourceKeepsTheTokenOutOfKeptResponses(t *testing.T) {
	const secret = "access-SECRET-eyJhbGciOiJFUzI1NiJ9.e30.c2lnbmF0dXJl"
	var sent atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/health" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"code":"forbidden","message":"no"}`)
			return
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	}))
	defer srv.Close()
	client := hypeman.NewClient(option.WithBaseURL(srv.URL), option.WithMaxRetries(0), oauth.WithTokenSource(oauth.StaticTokenSource(secret)))

	var kept *http.Response
	_, err := client.Health.Check(context.Background(), option.WithResponseInto(&kept))
	require.NoError(t, err)
	assert.Equal(t, "Bearer "+secret, sent.Load())
	require.NotNil(t, kept)
	assert.Empty(t, kept.Request.Header.Get("Authorization"))

	_, err = client.Instances.Get(context.Background(), "inst")
	var apiErr *hypeman.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, "Bearer "+secret, sent.Load())
	assert.Empty(t, apiErr.Response.Request.Header.Get("Authorization"))
	for _, rendering := range []string{err.Error(), string(apiErr.DumpRequest(true)), string(apiErr.DumpResponse(true)), fmt.Sprintf("%+v", apiErr.Response.Request.Header)} {
		assert.NotContains(t, rendering, "SECRET")
	}
}

// A redirected request links the response that redirected it, and that
// response names the request sent before, with its token.
func TestWithTokenSourceKeepsNoRedirectHistory(t *testing.T) {
	const secret = "access-SECRET-eyJhbGciOiJFUzI1NiJ9.e30.c2lnbmF0dXJl"
	var hops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops.Add(1)
		if r.URL.Path != "/moved" {
			http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"code":"forbidden","message":"no"}`)
	}))
	defer srv.Close()
	client := hypeman.NewClient(option.WithBaseURL(srv.URL), option.WithMaxRetries(0), oauth.WithTokenSource(oauth.StaticTokenSource(secret)))

	_, err := client.Instances.Get(context.Background(), "inst")
	var apiErr *hypeman.Error
	require.ErrorAs(t, err, &apiErr)
	assert.EqualValues(t, 2, hops.Load())
	assert.Equal(t, "/moved", apiErr.Response.Request.URL.Path)
	assert.Empty(t, apiErr.Response.Request.Header.Get("Authorization"))
	assert.Nil(t, apiErr.Response.Request.Response)
}
