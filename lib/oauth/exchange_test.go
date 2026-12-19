package oauth

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// harness is a token source under test, with a clock the test moves and the
// result of every refresh.
type harness struct {
	TokenSource
	clock   *fakeClock
	results chan RefreshResult
}

func newHarness(t *testing.T, cfg ExchangeConfig) *harness {
	t.Helper()
	h := &harness{clock: &fakeClock{now: time.Unix(1_700_000_000, 0)}, results: make(chan RefreshResult, 100)}
	if cfg.FederationRuleID == "" {
		cfg.FederationRuleID = "ci"
	}
	if cfg.IdentityToken == nil {
		cfg.IdentityToken = func(context.Context) (string, error) { return "identity", nil }
	}
	cfg.OnRefresh = func(r RefreshResult) { h.results <- r }
	ts, err := NewTokenSource(cfg)
	require.NoError(t, err)
	ts.(*exchangeTokenSource).now = h.clock.Now
	h.TokenSource = ts
	return h
}

func (h *harness) awaitRefresh(t *testing.T) RefreshResult {
	t.Helper()
	select {
	case r := <-h.results:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no refresh happened")
		return RefreshResult{}
	}
}

func (h *harness) assertNoRefresh(t *testing.T) {
	t.Helper()
	select {
	case r := <-h.results:
		t.Fatalf("unexpected refresh: %+v", r)
	case <-time.After(25 * time.Millisecond):
	}
}

func writeToken(w http.ResponseWriter, token string, expiresIn int) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":%d,"scope":"instance:read"}`, token, expiresIn)
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":%q,"error_description":"details"}`, code)
}

// numbered serves token-1, token-2, ... and counts the requests.
func numbered(count *atomic.Int32, expiresIn int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeToken(w, fmt.Sprintf("token-%d", count.Add(1)), expiresIn)
	}
}

func TestExchangeRequestOnTheWire(t *testing.T) {
	for name, resource := range map[string]string{"with resource": "https://hypeman.example.com", "without resource": ""} {
		t.Run(name, func(t *testing.T) {
			var got *http.Request
			var body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				got, body = r, string(raw)
				writeToken(w, "access", 300)
			}))
			defer srv.Close()

			h := newHarness(t, ExchangeConfig{Issuer: srv.URL, FederationRuleID: "ci-nightly", Resource: resource})
			token, err := h.Token(context.Background())
			require.NoError(t, err)
			assert.Equal(t, "access", token)

			assert.Equal(t, http.MethodPost, got.Method)
			assert.Equal(t, "/oauth/token", got.URL.Path)
			assert.Empty(t, got.URL.RawQuery)
			assert.Equal(t, "application/x-www-form-urlencoded", got.Header.Get("Content-Type"))
			assert.True(t, got.Close, "the connection is not kept")
			assert.NotContains(t, got.Header, "Authorization")
			assert.NotContains(t, got.Header, "Cookie")

			form, err := url.ParseQuery(body)
			require.NoError(t, err)
			want := url.Values{
				"grant_type":         {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
				"assertion":          {"identity"},
				"federation_rule_id": {"ci-nightly"},
			}
			if resource != "" {
				want.Set("resource", resource)
			}
			assert.Equal(t, want, form)

			result := h.awaitRefresh(t)
			assert.Equal(t, OutcomeOK, result.Outcome)
			assert.NoError(t, result.Err)
			assert.Equal(t, 300*time.Second, result.ExpiresIn)
		})
	}
}

func TestTokenIsCachedAndRefreshedEarly(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(numbered(&requests, 300))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	h.awaitRefresh(t)

	h.clock.Advance(238 * time.Second)
	for range 10 {
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
	}
	h.assertNoRefresh(t)
	assert.EqualValues(t, 1, requests.Load())

	// Inside the last minute the cached token is still served, and replaced behind the caller.
	h.clock.Advance(2 * time.Second)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	h.awaitRefresh(t)

	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-2", token)
	assert.EqualValues(t, 2, requests.Load())
}

func TestShortLivedTokenIsRefreshedAfterMostOfItsLifetime(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(numbered(&requests, 40))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	_, err := h.Token(ctx)
	require.NoError(t, err)
	h.awaitRefresh(t)

	h.clock.Advance(29 * time.Second)
	_, err = h.Token(ctx)
	require.NoError(t, err)
	h.assertNoRefresh(t)

	h.clock.Advance(2 * time.Second)
	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	h.awaitRefresh(t)
	assert.EqualValues(t, 2, requests.Load())
}

func TestExpiredTokenIsNotServed(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(numbered(&requests, 300))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	_, err := h.Token(ctx)
	require.NoError(t, err)
	h.awaitRefresh(t)

	// Five seconds before expiry a request could arrive too late, so the caller waits for a new token.
	h.clock.Advance(296 * time.Second)
	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-2", token)
}

func TestConcurrentCallersShareOneExchange(t *testing.T) {
	var requests, identities atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		<-release
		writeToken(w, "access", 300)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL, IdentityToken: func(context.Context) (string, error) {
		identities.Add(1)
		return "identity", nil
	}})

	const callers = 50
	var wg sync.WaitGroup
	tokens := make([]string, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tokens[i], errs[i] = h.Token(context.Background())
		}()
	}
	require.Eventually(t, func() bool { return requests.Load() == 1 }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	for i := range callers {
		require.NoError(t, errs[i])
		assert.Equal(t, "access", tokens[i])
	}
	assert.EqualValues(t, 1, requests.Load())
	assert.EqualValues(t, 1, identities.Load())
}

func TestFailedExchangeBacksOff(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writeError(w, http.StatusServiceUnavailable, CodeTemporarilyUnavailable)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	_, err := h.Token(ctx)
	require.Error(t, err)
	h.awaitRefresh(t)

	// The wait doubles from one second to thirty. Until it is over, callers get the last error and nothing is sent.
	for attempt, wait := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		h.clock.Advance(wait*time.Second - time.Millisecond)
		for range 20 {
			_, again := h.Token(ctx)
			assert.Same(t, err, again)
		}
		h.assertNoRefresh(t)
		assert.EqualValues(t, attempt+1, requests.Load())

		h.clock.Advance(time.Millisecond)
		_, err = h.Token(ctx)
		require.Error(t, err)
		h.awaitRefresh(t)
		assert.EqualValues(t, attempt+2, requests.Load())
	}
}

func TestBackoffEndsWithASuccessfulExchange(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n := requests.Add(1); n <= 2 || n == 4 {
			writeError(w, http.StatusServiceUnavailable, CodeTemporarilyUnavailable)
			return
		}
		writeToken(w, "access", 300)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	_, err := h.Token(ctx)
	require.Error(t, err)
	h.clock.Advance(time.Second)
	_, err = h.Token(ctx)
	require.Error(t, err)
	h.clock.Advance(2 * time.Second)
	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "access", token)

	// The next failure starts again from one second.
	h.clock.Advance(300 * time.Second)
	_, err = h.Token(ctx)
	require.Error(t, err)
	h.clock.Advance(time.Second)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "access", token)
	assert.EqualValues(t, 5, requests.Load())
}

func TestValidTokenIsServedThroughAFailedRefresh(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			writeToken(w, "access", 300)
			return
		}
		writeError(w, http.StatusServiceUnavailable, CodeTemporarilyUnavailable)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	_, err := h.Token(ctx)
	require.NoError(t, err)
	h.awaitRefresh(t)

	h.clock.Advance(250 * time.Second)
	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "access", token)
	assert.Equal(t, OutcomeExchangeError, h.awaitRefresh(t).Outcome)

	// Still valid: served from the cache, and no new attempt during the backoff.
	for range 20 {
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "access", token)
	}
	h.assertNoRefresh(t)
	assert.EqualValues(t, 2, requests.Load())

	// After the backoff the next caller starts another attempt and is still not held up by it.
	h.clock.Advance(time.Second)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "access", token)
	h.awaitRefresh(t)
	assert.EqualValues(t, 3, requests.Load())

	// Once the token has expired, the error is what is left.
	h.clock.Advance(60 * time.Second)
	_, err = h.Token(ctx)
	var exchangeErr *ExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	assert.Equal(t, CodeTemporarilyUnavailable, exchangeErr.Code)
}

func TestCachedTokenIsServedWhileARefreshIsInProgress(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		if n > 1 {
			<-release
		}
		writeToken(w, fmt.Sprintf("token-%d", n), 300)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	_, err := h.Token(ctx)
	require.NoError(t, err)
	h.awaitRefresh(t)

	h.clock.Advance(250 * time.Second)
	for range 20 {
		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
	}
	require.Eventually(t, func() bool { return requests.Load() == 2 }, 5*time.Second, time.Millisecond)
	h.assertNoRefresh(t)

	close(release)
	h.awaitRefresh(t)
	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-2", token)
	assert.EqualValues(t, 2, requests.Load())
}

func TestCallerCancellationDoesNotCancelTheRefresh(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		<-release
		writeToken(w, "access", 300)
	}))
	defer srv.Close()
	type key struct{}
	var identityCtx context.Context
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL, IdentityToken: func(ctx context.Context) (string, error) {
		identityCtx = ctx
		return "identity", nil
	}})

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "value"))
	failed := make(chan error)
	go func() {
		_, err := h.Token(ctx)
		failed <- err
	}()
	require.Eventually(t, func() bool { return requests.Load() == 1 }, 5*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-failed, context.Canceled)

	// A second caller joins the same exchange, which the first caller's cancellation left running.
	joined := make(chan string)
	go func() {
		token, _ := h.Token(context.Background())
		joined <- token
	}()
	close(release)
	assert.Equal(t, "access", <-joined)
	assert.Equal(t, OutcomeOK, h.awaitRefresh(t).Outcome)
	assert.EqualValues(t, 1, requests.Load())
	assert.Equal(t, "value", identityCtx.Value(key{}))

	token, err := h.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "access", token)
}

func TestCallerWithExpiredDeadlineDoesNotWait(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		writeToken(w, "access", 300)
	}))
	defer srv.Close()
	defer close(release)
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := h.Token(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRefreshIsBoundedByItsOwnTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshTimeout: 50 * time.Millisecond})

	_, err := h.Token(context.Background())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var exchangeErr *ExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	assert.Zero(t, exchangeErr.StatusCode)
	assert.Equal(t, OutcomeExchangeError, h.awaitRefresh(t).Outcome)
}

func TestEveryAttemptUsesANewIdentityToken(t *testing.T) {
	var mu sync.Mutex
	var assertions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		assertions = append(assertions, r.PostFormValue("assertion"))
		if len(assertions) == 2 {
			writeError(w, http.StatusServiceUnavailable, CodeTemporarilyUnavailable)
			return
		}
		writeToken(w, "access", 300)
	}))
	defer srv.Close()
	var issued atomic.Int32
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL, IdentityToken: func(context.Context) (string, error) {
		return fmt.Sprintf("identity-%d", issued.Add(1)), nil
	}})
	ctx := context.Background()

	_, err := h.Token(ctx)
	require.NoError(t, err)
	h.clock.Advance(400 * time.Second)
	_, err = h.Token(ctx)
	require.Error(t, err)
	h.clock.Advance(time.Second)
	_, err = h.Token(ctx)
	require.NoError(t, err)

	assert.Equal(t, []string{"identity-1", "identity-2", "identity-3"}, assertions)
}

func TestIdentityTokenFailure(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(numbered(&requests, 300))
	defer srv.Close()
	cause := errors.New("no credentials")
	for name, identity := range map[string]IdentityTokenFunc{
		"error":       func(context.Context) (string, error) { return "", cause },
		"empty token": func(context.Context) (string, error) { return "", nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, ExchangeConfig{Issuer: srv.URL, IdentityToken: identity})
			_, err := h.Token(context.Background())
			var identityErr *IdentityError
			require.ErrorAs(t, err, &identityErr)
			if name == "error" {
				assert.ErrorIs(t, err, cause)
			}
			result := h.awaitRefresh(t)
			assert.Equal(t, OutcomeIdentityError, result.Outcome)
			assert.Same(t, err, result.Err)
		})
	}
	assert.Zero(t, requests.Load())
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		writeToken(w, "access", 300)
	}))
	defer target.Close()

	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/oauth/token", status)
			}))
			defer srv.Close()
			// A client that would follow redirects is made not to.
			h := newHarness(t, ExchangeConfig{Issuer: srv.URL, HTTPClient: &http.Client{}})

			_, err := h.Token(context.Background())
			var exchangeErr *ExchangeError
			require.ErrorAs(t, err, &exchangeErr)
			assert.Equal(t, status, exchangeErr.StatusCode)
			assert.NotContains(t, err.Error(), target.URL)
		})
	}
	assert.Zero(t, followed.Load())
}

func TestExchangeErrors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantCode   string
		wantString string
	}{
		{"invalid_request", 400, `{"error":"invalid_request","error_description":"x"}`, CodeInvalidRequest, "oauth: token exchange refused: invalid_request (HTTP 400)"},
		{"unsupported_grant_type", 400, `{"error":"unsupported_grant_type","error_description":"x"}`, CodeUnsupportedGrantType, "oauth: token exchange refused: unsupported_grant_type (HTTP 400)"},
		{"invalid_grant", 400, `{"error":"invalid_grant","error_description":"x"}`, CodeInvalidGrant, "oauth: token exchange refused: invalid_grant (HTTP 400)"},
		{"invalid_target", 400, `{"error":"invalid_target","error_description":"x"}`, CodeInvalidTarget, "oauth: token exchange refused: invalid_target (HTTP 400)"},
		{"temporarily_unavailable", 503, `{"error":"temporarily_unavailable","error_description":"x"}`, CodeTemporarilyUnavailable, "oauth: token exchange refused: temporarily_unavailable (HTTP 503)"},
		{"unknown code", 400, `{"error":"surprise","error_description":"x"}`, "", "oauth: token exchange failed: HTTP 400"},
		{"code of another type", 400, `{"error":{"code":"invalid_grant"}}`, "", "oauth: token exchange failed: HTTP 400"},
		{"not JSON", 502, `<html>bad gateway</html>`, "", "oauth: token exchange failed: HTTP 502"},
		{"empty body", 500, ``, "", "oauth: token exchange failed: HTTP 500"},
		{"error in a 200", 200, `{"error":"invalid_grant"}`, "", "oauth: token exchange failed: malformed token response"},
		{"token is not JSON", 200, `access`, "", "oauth: token exchange failed: malformed token response"},
		{"no access token", 200, `{"token_type":"Bearer","expires_in":300}`, "", "oauth: token exchange failed: malformed token response"},
		{"another token type", 200, `{"access_token":"a","token_type":"DPoP","expires_in":300}`, "", "oauth: token exchange failed: malformed token response"},
		{"no lifetime", 200, `{"access_token":"a","token_type":"Bearer"}`, "", "oauth: token exchange failed: malformed token response"},
		{"negative lifetime", 200, `{"access_token":"a","token_type":"Bearer","expires_in":-5}`, "", "oauth: token exchange failed: malformed token response"},
		{"token with a line break", 200, `{"access_token":"a\r\nX-Injected: 1","token_type":"Bearer","expires_in":300}`, "", "oauth: token exchange failed: malformed token response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			h := newHarness(t, ExchangeConfig{Issuer: srv.URL})

			token, err := h.Token(context.Background())
			assert.Empty(t, token)
			var exchangeErr *ExchangeError
			require.ErrorAs(t, err, &exchangeErr)
			assert.Equal(t, tt.status, exchangeErr.StatusCode)
			assert.Equal(t, tt.wantCode, exchangeErr.Code)
			assert.Equal(t, tt.wantString, err.Error())

			result := h.awaitRefresh(t)
			assert.Equal(t, OutcomeExchangeError, result.Outcome)
			assert.Same(t, err, result.Err)
		})
	}
}

func TestTransportFailures(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	defer untrusted.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer slow.Close()
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, `{"access_token":`)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer cut.Close()

	noSuchHost := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "auth.example.com", IsNotFound: true}}
	}}}

	for name, tt := range map[string]struct {
		issuer string
		client *http.Client
		status int
		want   string
	}{
		"nothing listening":     {closed.URL, nil, 0, "oauth: token exchange failed: connection failed"},
		"unknown host":          {"https://auth.example.com", noSuchHost, 0, "oauth: token exchange failed: host lookup failed"},
		"untrusted certificate": {untrusted.URL, nil, 0, "oauth: token exchange failed: server certificate not accepted"},
		"no answer in time":     {slow.URL, nil, 0, "oauth: token exchange failed: context deadline exceeded"},
		"answer cut short":      {cut.URL, nil, 200, "oauth: token exchange failed: HTTP 200: no usable HTTP response"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, ExchangeConfig{Issuer: tt.issuer, HTTPClient: tt.client, RefreshTimeout: 500 * time.Millisecond})
			_, err := h.Token(context.Background())
			var exchangeErr *ExchangeError
			require.ErrorAs(t, err, &exchangeErr)
			assert.Equal(t, tt.status, exchangeErr.StatusCode)
			assert.Empty(t, exchangeErr.Code)
			assert.Equal(t, tt.want, err.Error())
		})
	}
}

// rawServer answers every connection with response, written as it is.
func rawServer(t *testing.T, response func(request string) string) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				req, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				body, _ := io.ReadAll(req.Body)
				_, _ = io.WriteString(conn, response(string(body)))
			}()
		}
	}()
	return "http://" + listener.Addr().String()
}

// expires_in counts whole seconds to an expiry cut to a whole second, so a
// token said to live one second may be expired on arrival.
func TestTokenSaidToLiveOneSecondIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeToken(w, "access", 1) }))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})

	_, err := h.Token(context.Background())
	var exchangeErr *ExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	assert.Equal(t, http.StatusOK, exchangeErr.StatusCode)
}

func TestTokenIsNotServedInTheSecondItsLifetimeMayLack(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(numbered(&requests, 2))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	h.awaitRefresh(t)

	h.clock.Advance(950 * time.Millisecond)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-2", token)
}

func TestTokenThatArrivesExpiredIsAFailedRefresh(t *testing.T) {
	var h *harness
	var slow atomic.Bool
	slow.Store(true)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if slow.Load() {
			h.clock.Advance(1500 * time.Millisecond)
		}
		writeToken(w, fmt.Sprintf("token-%d", requests.Add(1)), 2)
	}))
	defer srv.Close()
	h = newHarness(t, ExchangeConfig{Issuer: srv.URL})
	ctx := context.Background()

	token, err := h.Token(ctx)
	assert.Empty(t, token)
	var exchangeErr *ExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	assert.Equal(t, "oauth: token exchange failed: HTTP 200: access token expired before it arrived", err.Error())
	result := h.awaitRefresh(t)
	assert.Equal(t, OutcomeExchangeError, result.Outcome)
	assert.Zero(t, result.ExpiresIn)

	// It backs off like any failed refresh.
	slow.Store(false)
	_, err = h.Token(ctx)
	require.ErrorAs(t, err, &exchangeErr)
	assert.EqualValues(t, 1, requests.Load())
	h.clock.Advance(time.Second)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-2", token)
}

// A caller that waited for a refresh gets what is usable when the wait ends,
// not what the refresh produced.
func TestWaiterIsNotGivenATokenThatExpiredWhileItWaited(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(numbered(&requests, 2))
	defer srv.Close()
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	var delayed atomic.Bool
	ts, err := NewTokenSource(ExchangeConfig{
		Issuer:           srv.URL,
		FederationRuleID: "ci",
		IdentityToken:    func(context.Context) (string, error) { return "identity", nil },
		OnRefresh: func(RefreshResult) {
			if delayed.CompareAndSwap(false, true) {
				clock.Advance(10 * time.Second)
			}
		},
	})
	require.NoError(t, err)
	ts.(*exchangeTokenSource).now = clock.Now

	token, err := ts.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "token-2", token)
}

// The body of a 101 answer is the connection, which the server here never
// closes and no deadline of the request covers.
func TestProtocolSwitchIsRefusedWithoutReadingTheConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold); listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: other\r\n\r\n")
				<-hold
			}()
		}
	}()
	h := newHarness(t, ExchangeConfig{Issuer: "http://" + listener.Addr().String(), RefreshTimeout: time.Hour})

	done := make(chan error, 1)
	go func() {
		_, err := h.Token(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		var exchangeErr *ExchangeError
		require.ErrorAs(t, err, &exchangeErr)
		assert.Equal(t, http.StatusSwitchingProtocols, exchangeErr.StatusCode)
	case <-time.After(10 * time.Second):
		t.Fatal("the exchange is still reading the switched connection")
	}
}

func TestResponseSizeIsBounded(t *testing.T) {
	padding := strings.Repeat(" ", maxResponseBytes)
	for name, tt := range map[string]struct {
		status int
		body   string
	}{
		"token": {200, padding + `{"access_token":"a","token_type":"Bearer","expires_in":300}`},
		"error": {400, padding + `{"error":"invalid_grant"}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			h := newHarness(t, ExchangeConfig{Issuer: srv.URL})

			_, err := h.Token(context.Background())
			var exchangeErr *ExchangeError
			require.ErrorAs(t, err, &exchangeErr)
			assert.Equal(t, tt.status, exchangeErr.StatusCode)
			assert.Empty(t, exchangeErr.Code)
		})
	}
}

func TestEndlessResponseIsNotReadToTheEnd(t *testing.T) {
	var written atomic.Int64
	stopped := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer close(stopped)
		chunk := []byte(strings.Repeat(" ", 64<<10))
		for {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL})

	_, err := h.Token(context.Background())
	var exchangeErr *ExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	assert.Equal(t, http.StatusOK, exchangeErr.StatusCode)
	<-stopped
	assert.Less(t, written.Load(), int64(16*maxResponseBytes))
}

// Every failure after the identity token was obtained, and every refresh
// result, is checked for the identity token, the access token and the body.
func TestNoSecretInErrorsOrRefreshResults(t *testing.T) {
	const (
		identitySecret = "identity-SECRET-eyJhbGciOiJSUzI1NiJ9.e30.c2lnbmF0dXJl"
		accessSecret   = "access-SECRET-eyJhbGciOiJFUzI1NiJ9.e30.c2lnbmF0dXJl"
		bodySecret     = "body-SECRET-description"
	)
	handlers := map[string]http.HandlerFunc{
		"known error echoing the assertion": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"%s %s"}`, bodySecret, r.PostFormValue("assertion"))
		},
		"unknown error code echoing the assertion": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			fmt.Fprintf(w, `{"error":"%s %s","error_description":"%s"}`, bodySecret, r.PostFormValue("assertion"), bodySecret)
		},
		"plain text echoing the assertion": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			fmt.Fprintf(w, "%s %s", bodySecret, r.PostFormValue("assertion"))
		},
		"redirect carrying the assertion": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere?assertion="+r.PostFormValue("assertion"), http.StatusFound)
		},
		"token of the wrong type": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"access_token":%q,"token_type":"mac","expires_in":300,"scope":%q}`, accessSecret, bodySecret)
		},
		"token without a lifetime": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","scope":%q}`, accessSecret, bodySecret)
		},
		"token with a control character": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"access_token":"%s\n","token_type":"Bearer","expires_in":300}`, accessSecret)
		},
		"truncated token response": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3`, accessSecret)
		},
		"connection closed mid-response": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprintf(w, `{"access_token":%q`, accessSecret)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
		"no answer in time": func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		},
		"success": func(w http.ResponseWriter, _ *http.Request) {
			writeToken(w, accessSecret, 300)
		},
	}
	issuers := map[string]string{
		// The HTTP client quotes what it could not parse in its own errors.
		"status line echoing the assertion": rawServer(t, func(request string) string {
			return "HTTP/1.1 SECRET " + request + "\r\n\r\n"
		}),
		"header line echoing the assertion": rawServer(t, func(request string) string {
			return "HTTP/1.1 200 OK\r\nSECRET " + request + "\r\n\r\n"
		}),
	}
	for name, handler := range handlers {
		srv := httptest.NewServer(handler)
		defer srv.Close()
		issuers[name] = srv.URL
	}
	for name, issuer := range issuers {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, ExchangeConfig{
				Issuer:         issuer,
				RefreshTimeout: 200 * time.Millisecond,
				IdentityToken:  func(context.Context) (string, error) { return identitySecret, nil },
			})

			_, err := h.Token(context.Background())
			if name == "success" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			result := h.awaitRefresh(t)
			// A second caller gets the remembered error during the backoff.
			_, again := h.Token(context.Background())

			texts := []string{fmt.Sprintf("%+v", result), fmt.Sprintf("%#v", result)}
			for _, e := range []error{err, again, result.Err} {
				for ; e != nil; e = errors.Unwrap(e) {
					texts = append(texts, e.Error(), fmt.Sprintf("%+v", e), fmt.Sprintf("%#v", e))
				}
			}
			for _, text := range texts {
				assert.NotContains(t, text, "SECRET")
			}
		})
	}
}

func TestNewTokenSourceValidatesItsConfiguration(t *testing.T) {
	identity := func(context.Context) (string, error) { return "identity", nil }
	valid := ExchangeConfig{Issuer: "https://auth.example.com", FederationRuleID: "ci", IdentityToken: identity}
	_, err := NewTokenSource(valid)
	require.NoError(t, err)

	for _, issuer := range []string{"https://auth.example.com/", "https://auth.example.com:8443", "http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		cfg := valid
		cfg.Issuer = issuer
		_, err := NewTokenSource(cfg)
		assert.NoError(t, err, issuer)
	}
	for _, issuer := range []string{
		"", "auth.example.com", "http://auth.example.com", "http://localhost.example.com", "ftp://localhost",
		"https://", "https://auth.example.com/tenant", "https://auth.example.com?x=1", "https://auth.example.com?",
		"https://auth.example.com#f", "https://user:pass@auth.example.com", "https://auth.example.com/oauth/token", "://",
	} {
		cfg := valid
		cfg.Issuer = issuer
		_, err := NewTokenSource(cfg)
		assert.Error(t, err, issuer)
	}

	cfg := valid
	cfg.FederationRuleID = ""
	_, err = NewTokenSource(cfg)
	assert.Error(t, err)

	cfg = valid
	cfg.IdentityToken = nil
	_, err = NewTokenSource(cfg)
	assert.Error(t, err)

	cfg = valid
	cfg.RefreshTimeout = -time.Second
	_, err = NewTokenSource(cfg)
	assert.Error(t, err)

	for _, d := range []time.Duration{-time.Second, -time.Nanosecond} {
		cfg = valid
		cfg.RefreshEarly = d
		_, err = NewTokenSource(cfg)
		assert.Error(t, err, d)
	}
	for _, d := range []time.Duration{0, 660 * time.Second} {
		cfg = valid
		cfg.RefreshEarly = d
		_, err = NewTokenSource(cfg)
		assert.NoError(t, err, d)
	}
}

func TestTrailingSlashIssuerUsesTheSameEndpoint(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		writeToken(w, "access", 300)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL + "/"})
	_, err := h.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "/oauth/token", path)
}

func TestCookieJarIsNotUsed(t *testing.T) {
	var cookies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookies = append(cookies, r.Header.Get("Cookie"))
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "1"})
		writeToken(w, "access", 2)
	}))
	defer srv.Close()
	jar := &recordingJar{}
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL, HTTPClient: &http.Client{Jar: jar}})

	_, err := h.Token(context.Background())
	require.NoError(t, err)
	h.clock.Advance(2 * time.Second)
	_, err = h.Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"", ""}, cookies)
	assert.Zero(t, jar.calls.Load())
}

type recordingJar struct{ calls atomic.Int32 }

func (j *recordingJar) SetCookies(*url.URL, []*http.Cookie) { j.calls.Add(1) }
func (j *recordingJar) Cookies(*url.URL) []*http.Cookie {
	j.calls.Add(1)
	return []*http.Cookie{{Name: "session", Value: "1"}}
}

func TestRefreshEarlySchedulesOnDemand(t *testing.T) {
	t.Run("900s token with 660s lead refreshes at 239s", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(numbered(&requests, 900))
		defer srv.Close()
		h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 660 * time.Second})
		ctx := context.Background()

		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		result := h.awaitRefresh(t)
		assert.Equal(t, OutcomeOK, result.Outcome)
		assert.NoError(t, result.Err)
		assert.Equal(t, 900*time.Second, result.ExpiresIn)

		// Just before 239s: still cached, no refresh.
		h.clock.Advance(239*time.Second - time.Millisecond)
		for range 5 {
			token, err = h.Token(ctx)
			require.NoError(t, err)
			assert.Equal(t, "token-1", token)
		}
		h.assertNoRefresh(t)
		assert.EqualValues(t, 1, requests.Load())

		// At exact 239s: still no background refresh until Token is called.
		h.clock.Advance(time.Millisecond)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 1, requests.Load())

		// Token call at 239s returns the cached token and triggers one async refresh.
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		result = h.awaitRefresh(t)
		assert.Equal(t, OutcomeOK, result.Outcome)
		assert.NoError(t, result.Err)
		assert.Equal(t, 900*time.Second, result.ExpiresIn)

		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-2", token)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("positive lead is not capped at a quarter of usable lifetime", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(numbered(&requests, 300))
		defer srv.Close()
		// usable = 299s, usable/4 = 74.75s, candidate = 299s - 200s = 99s (>= 74.75s).
		h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 200 * time.Second})
		ctx := context.Background()

		_, err := h.Token(ctx)
		require.NoError(t, err)
		h.awaitRefresh(t)

		h.clock.Advance(99*time.Second - time.Millisecond)
		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)

		h.clock.Advance(time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)

		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-2", token)
		assert.EqualValues(t, 2, requests.Load())
	})
}

func TestRefreshEarlyConcurrentCallersStartOneAsyncRefresh(t *testing.T) {
	var requests, identities atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		if n == 2 {
			<-release
		}
		writeToken(w, fmt.Sprintf("token-%d", n), 900)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{
		Issuer:       srv.URL,
		RefreshEarly: 660 * time.Second,
		IdentityToken: func(context.Context) (string, error) {
			identities.Add(1)
			return "identity", nil
		},
	})
	ctx := context.Background()

	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	h.awaitRefresh(t)

	h.clock.Advance(239 * time.Second)
	const callers = 50
	var wg sync.WaitGroup
	tokens := make([]string, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tokens[i], errs[i] = h.Token(ctx)
		}()
	}
	wg.Wait()

	for i := range callers {
		require.NoError(t, errs[i])
		assert.Equal(t, "token-1", tokens[i])
	}
	require.Eventually(t, func() bool { return requests.Load() == 2 }, 5*time.Second, time.Millisecond)
	h.assertNoRefresh(t)
	assert.EqualValues(t, 2, requests.Load())
	assert.EqualValues(t, 2, identities.Load())

	close(release)
	assert.Equal(t, OutcomeOK, h.awaitRefresh(t).Outcome)

	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-2", token)
	assert.EqualValues(t, 2, requests.Load())
}

func TestRefreshEarlyFallsBackToDefaultSchedule(t *testing.T) {
	t.Run("300s downgrade falls back to 239s", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			expiresIn := 300
			if n == 1 {
				expiresIn = 900
			}
			writeToken(w, fmt.Sprintf("token-%d", n), expiresIn)
		}))
		defer srv.Close()
		h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 660 * time.Second})
		ctx := context.Background()

		// First token lives 900s and refreshes at 239s.
		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		assert.Equal(t, 900*time.Second, h.awaitRefresh(t).ExpiresIn)

		h.clock.Advance(239 * time.Second)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		assert.Equal(t, 300*time.Second, h.awaitRefresh(t).ExpiresIn)

		// Second token lives 300s; candidate 299s - 660s < 74.75s, so it falls
		// back to the default schedule (299s - 60s = 239s).
		h.clock.Advance(239*time.Second - time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-2", token)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 2, requests.Load())

		h.clock.Advance(time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-2", token)
		h.awaitRefresh(t)

		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-3", token)
		assert.EqualValues(t, 3, requests.Load())
	})

	cases := []struct {
		name         string
		expiresIn    int
		refreshEarly time.Duration
		wantAge      time.Duration
	}{
		{
			name:         "candidate equals usable/4 uses requested lead",
			expiresIn:    881, // usable=880s, usable/4=220s, candidate=220s
			refreshEarly: 660 * time.Second,
			wantAge:      220 * time.Second,
		},
		{
			name:         "candidate below usable/4 falls back to default",
			expiresIn:    880, // usable=879s, usable/4=219.75s, candidate=219s -> default=819s
			refreshEarly: 660 * time.Second,
			wantAge:      819 * time.Second,
		},
		{
			name:         "candidate before no-handout deadline uses requested lead",
			expiresIn:    900, // usable=899s, noHandout=894s, candidate=893s
			refreshEarly: 6 * time.Second,
			wantAge:      893 * time.Second,
		},
		{
			name:         "candidate at no-handout deadline falls back to default",
			expiresIn:    900, // usable=899s, noHandout=894s, candidate=894s -> default=839s
			refreshEarly: 5 * time.Second,
			wantAge:      839 * time.Second,
		},
		{
			name:         "candidate past no-handout deadline falls back to default",
			expiresIn:    900, // usable=899s, noHandout=894s, candidate=898s -> default=839s
			refreshEarly: time.Second,
			wantAge:      839 * time.Second,
		},
		{
			name:         "short token falls back to quarter-lifetime default",
			expiresIn:    40, // usable=39s, default=39s-9.75s=29.25s
			refreshEarly: 660 * time.Second,
			wantAge:      29250 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(numbered(&requests, tc.expiresIn))
			defer srv.Close()
			h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: tc.refreshEarly})
			ctx := context.Background()

			token, err := h.Token(ctx)
			require.NoError(t, err)
			assert.Equal(t, "token-1", token)
			h.awaitRefresh(t)

			h.clock.Advance(tc.wantAge - time.Millisecond)
			token, err = h.Token(ctx)
			require.NoError(t, err)
			assert.Equal(t, "token-1", token)
			h.assertNoRefresh(t)
			assert.EqualValues(t, 1, requests.Load())

			h.clock.Advance(time.Millisecond)
			token, err = h.Token(ctx)
			require.NoError(t, err)
			assert.Equal(t, "token-1", token)
			h.awaitRefresh(t)
			assert.EqualValues(t, 2, requests.Load())
		})
	}
}

func TestRefreshEarlySlowResponseAndNoBackgroundLoop(t *testing.T) {
	t.Run("slow response arriving after scheduled point refreshes midway through remaining window", func(t *testing.T) {
		var h *harness
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			if n == 1 {
				// Scheduled refreshAt is 239s, expiresAt is 894s. Arriving at 250s
				// leaves 644s usable; midpoint puts refreshAt at 250s + 322s = 572s.
				h.clock.Advance(250 * time.Second)
			}
			writeToken(w, fmt.Sprintf("token-%d", n), 900)
		}))
		defer srv.Close()
		h = newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 660 * time.Second, RefreshTimeout: 5 * time.Minute})
		ctx := context.Background()

		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)

		// Calling Token immediately after arrival does not trigger a refresh loop.
		for range 10 {
			token, err = h.Token(ctx)
			require.NoError(t, err)
			assert.Equal(t, "token-1", token)
		}
		h.assertNoRefresh(t)
		assert.EqualValues(t, 1, requests.Load())

		// Advance to just before 572s (322s - 1ms after arrival at 250s).
		h.clock.Advance(322*time.Second - time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 1, requests.Load())

		// At exact 572s: returns cached token and triggers one async refresh.
		h.clock.Advance(time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("slow response arriving at exact scheduled point shifts into remaining window", func(t *testing.T) {
		var h *harness
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			if n == 1 {
				// Arriving at exact 239s leaves 655s usable; midpoint is +327.5s.
				h.clock.Advance(239 * time.Second)
			}
			writeToken(w, fmt.Sprintf("token-%d", n), 900)
		}))
		defer srv.Close()
		h = newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 660 * time.Second, RefreshTimeout: 5 * time.Minute})
		ctx := context.Background()

		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)

		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)

		h.clock.Advance(327500*time.Millisecond - time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)

		h.clock.Advance(time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("very short lifetime slow response refreshes midway through remaining window", func(t *testing.T) {
		var h *harness
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			if n == 1 {
				// expires_in=2 => usable=1s, expiresAt=900ms, candidate=500ms.
				// Arriving at 600ms leaves 300ms; midpoint puts refreshAt at 750ms.
				h.clock.Advance(600 * time.Millisecond)
			}
			writeToken(w, fmt.Sprintf("token-%d", n), 2)
		}))
		defer srv.Close()
		h = newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 500 * time.Millisecond})
		ctx := context.Background()

		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)

		// At 600ms and 749ms: no immediate refresh loop.
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)

		h.clock.Advance(149 * time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)

		// At 750ms: refreshes once.
		h.clock.Advance(time.Millisecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("2ns remaining still schedules strictly inside remaining window", func(t *testing.T) {
		var h *harness
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			if n == 1 {
				// expires_in=2 => expiresAt=900ms; arriving 2ns early leaves 2ns,
				// so midpoint offset is 1ns (refreshAt = end + 1ns < expiresAt).
				h.clock.Advance(900*time.Millisecond - 2*time.Nanosecond)
			}
			writeToken(w, fmt.Sprintf("token-%d", n), 2)
		}))
		defer srv.Close()
		h = newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 500 * time.Millisecond})
		ctx := context.Background()

		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		assert.Equal(t, OutcomeOK, h.awaitRefresh(t).Outcome)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 1, requests.Load())

		h.clock.Advance(time.Nanosecond)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		assert.Equal(t, OutcomeOK, h.awaitRefresh(t).Outcome)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("1ns remaining rounds midpoint offset to zero", func(t *testing.T) {
		var h *harness
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			if n == 1 {
				// expires_in=2 => expiresAt=900ms; arriving 1ns early leaves 1ns,
				// so remaining/2 rounds to 0 and refreshAt == end.
				h.clock.Advance(900*time.Millisecond - time.Nanosecond)
			}
			writeToken(w, fmt.Sprintf("token-%d", n), 2)
		}))
		defer srv.Close()
		h = newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 500 * time.Millisecond})
		ctx := context.Background()

		// On wake-up at end, token-1 is returned while refreshAt == end starts
		// the replacement exchange immediately.
		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		assert.Equal(t, OutcomeOK, h.awaitRefresh(t).Outcome)
		assert.Equal(t, OutcomeOK, h.awaitRefresh(t).Outcome)
		assert.EqualValues(t, 2, requests.Load())

		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-2", token)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("late response at no-handout deadline is still rejected", func(t *testing.T) {
		var h *harness
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			h.clock.Advance(900 * time.Millisecond)
			writeToken(w, "token-1", 2)
		}))
		defer srv.Close()
		h = newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 500 * time.Millisecond})

		_, err := h.Token(context.Background())
		var exchangeErr *ExchangeError
		require.ErrorAs(t, err, &exchangeErr)
		assert.Equal(t, "oauth: token exchange failed: HTTP 200: access token expired before it arrived", err.Error())
		assert.Equal(t, OutcomeExchangeError, h.awaitRefresh(t).Outcome)
		assert.EqualValues(t, 1, requests.Load())
	})

	t.Run("no background refresh loop while idle", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(numbered(&requests, 900))
		defer srv.Close()
		h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 660 * time.Second})

		_, err := h.Token(context.Background())
		require.NoError(t, err)
		h.awaitRefresh(t)

		h.clock.Advance(2 * time.Hour)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 1, requests.Load())
	})
}

func TestRefreshEarlyZeroPreservesDefaultSchedule(t *testing.T) {
	t.Run("900s token does not refresh at 239s and refreshes at 839s", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(numbered(&requests, 900))
		defer srv.Close()
		h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 0})
		ctx := context.Background()

		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)

		h.clock.Advance(239 * time.Second)
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)

		h.clock.Advance(600*time.Second - time.Millisecond) // 839s - 1ms
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 1, requests.Load())

		h.clock.Advance(time.Millisecond) // exact 839s
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)

		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-2", token)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("short lifetime quarter clipping unchanged", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(numbered(&requests, 40))
		defer srv.Close()
		h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 0})
		ctx := context.Background()

		_, err := h.Token(ctx)
		require.NoError(t, err)
		h.awaitRefresh(t)

		// usable = 39s, min(60s, 39s/4) = 9.75s => refreshAt = 29.25s.
		h.clock.Advance(29250*time.Millisecond - time.Millisecond)
		_, err = h.Token(ctx)
		require.NoError(t, err)
		h.assertNoRefresh(t)

		h.clock.Advance(time.Millisecond)
		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)
		assert.EqualValues(t, 2, requests.Load())
	})

	t.Run("zero leaves slow response schedule unchanged", func(t *testing.T) {
		var h *harness
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := requests.Add(1)
			if n == 1 {
				// expires_in=2 => default refreshAt=750ms, expiresAt=900ms.
				h.clock.Advance(800 * time.Millisecond)
			}
			writeToken(w, fmt.Sprintf("token-%d", n), 2)
		}))
		defer srv.Close()
		h = newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 0})
		ctx := context.Background()

		// With zero RefreshEarly, refreshAt stays at start+750ms, so waking at
		// 800ms returns token-1 and starts the replacement exchange immediately.
		token, err := h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		h.awaitRefresh(t)
		h.awaitRefresh(t)
		assert.EqualValues(t, 2, requests.Load())

		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-2", token)
		h.assertNoRefresh(t)
		assert.EqualValues(t, 2, requests.Load())
	})
}

func TestRefreshEarlyFailedRefreshBackoffAndNoHandoutBoundary(t *testing.T) {
	var requests atomic.Int32
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := requests.Add(1)
		if fail.Load() {
			writeError(w, http.StatusServiceUnavailable, CodeTemporarilyUnavailable)
			return
		}
		writeToken(w, fmt.Sprintf("token-%d", n), 900)
	}))
	defer srv.Close()
	h := newHarness(t, ExchangeConfig{Issuer: srv.URL, RefreshEarly: 660 * time.Second})
	ctx := context.Background()

	// Initial token issued at t=0 (usable=899s, refreshAt=239s, expiresAt=894s).
	token, err := h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	h.awaitRefresh(t)

	fail.Store(true)

	// At t=239s: cached token is served while refresh fails and starts 1s backoff.
	h.clock.Advance(239 * time.Second)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	assert.Equal(t, OutcomeExchangeError, h.awaitRefresh(t).Outcome)
	assert.EqualValues(t, 2, requests.Load())

	// Backoff doubles 1s -> 2s -> 4s -> 8s -> 16s -> 30s -> 30s while token-1 stays usable.
	elapsed := 239 * time.Second
	wantRequests := int32(2)
	for _, wait := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		step := wait * time.Second
		h.clock.Advance(step - time.Millisecond)
		elapsed += step - time.Millisecond
		for range 5 {
			token, err = h.Token(ctx)
			require.NoError(t, err)
			assert.Equal(t, "token-1", token)
		}
		h.assertNoRefresh(t)
		assert.EqualValues(t, wantRequests, requests.Load())

		h.clock.Advance(time.Millisecond)
		elapsed += time.Millisecond
		token, err = h.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "token-1", token)
		assert.Equal(t, OutcomeExchangeError, h.awaitRefresh(t).Outcome)
		wantRequests++
		assert.EqualValues(t, wantRequests, requests.Load())
	}

	// Trigger one more failed refresh at t=893s so we are inside its 30s backoff
	// across the exact 894s no-handout boundary.
	h.clock.Advance(893*time.Second - elapsed)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	assert.Equal(t, OutcomeExchangeError, h.awaitRefresh(t).Outcome)
	wantRequests++
	assert.EqualValues(t, wantRequests, requests.Load())

	// Just before 894s (t = 893.999s): token-1 is still handed out.
	h.clock.Advance(time.Second - time.Millisecond)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, "token-1", token)
	h.assertNoRefresh(t)
	assert.EqualValues(t, wantRequests, requests.Load())

	// Exact 894s no-handout boundary: token-1 is refused; during backoff caller
	// receives the last ExchangeError without triggering a request.
	h.clock.Advance(time.Millisecond)
	token, err = h.Token(ctx)
	assert.Empty(t, token)
	var exchangeErr *ExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	assert.Equal(t, CodeTemporarilyUnavailable, exchangeErr.Code)
	h.assertNoRefresh(t)
	assert.EqualValues(t, wantRequests, requests.Load())

	// Once backoff expires and the server recovers, caller gets a fresh token.
	fail.Store(false)
	h.clock.Advance(29 * time.Second) // t = 923s (30s after the 893s failure)
	token, err = h.Token(ctx)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("token-%d", wantRequests+1), token)
	assert.Equal(t, OutcomeOK, h.awaitRefresh(t).Outcome)
	assert.EqualValues(t, wantRequests+1, requests.Load())
}
