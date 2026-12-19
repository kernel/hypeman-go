package oauth

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	grantTypeJWTBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	tokenPath          = "/oauth/token"

	defaultRefreshTimeout = 10 * time.Second
	maxResponseBytes      = 1 << 20

	// By default a token is replaced defaultRefreshEarly before its usable
	// lifetime ends, or a quarter of its usable lifetime before when that is
	// shorter.
	defaultRefreshEarly = 60 * time.Second
	// A token is no longer handed out expiryMargin before it expires, or a
	// tenth of its lifetime before when that is shorter, so that a request
	// does not arrive with a token that expired on the way.
	expiryMargin = 5 * time.Second

	// A token said to live one second may have none of it left; see run.
	minExpiresIn = 2

	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// OAuth error codes the authorization server answers a token request with.
const (
	CodeInvalidRequest         = "invalid_request"
	CodeUnsupportedGrantType   = "unsupported_grant_type"
	CodeInvalidGrant           = "invalid_grant"
	CodeInvalidTarget          = "invalid_target"
	CodeTemporarilyUnavailable = "temporarily_unavailable"
)

var knownCodes = []string{CodeInvalidRequest, CodeUnsupportedGrantType, CodeInvalidGrant, CodeInvalidTarget, CodeTemporarilyUnavailable}

// IdentityTokenFunc returns a new OIDC identity token for the authorization
// server. It is called once for every exchange attempt, because an identity
// token may be accepted only once. Its context has the values of the Token
// call that started the exchange, and the exchange's own deadline.
//
// Its error is kept in an [*IdentityError] as it is, so it must not hold a
// token or text from an identity provider's response.
type IdentityTokenFunc func(ctx context.Context) (string, error)

// ExchangeConfig configures [NewTokenSource].
type ExchangeConfig struct {
	// Issuer is the authorization server's URL, without a path. It must be
	// https, or http on a loopback address.
	Issuer string
	// FederationRuleID names the authorization server's federation rule for
	// this workload.
	FederationRuleID string
	// Resource is the audience the access token is for: a name the Hypeman
	// server accepts. It may be empty when the rule allows one audience.
	Resource string
	// IdentityToken provides the identity token for each exchange.
	IdentityToken IdentityTokenFunc
	// HTTPClient makes the token request. Optional. Redirects are never
	// followed and its cookie jar is not used.
	HTTPClient *http.Client
	// RefreshTimeout bounds one refresh: getting the identity token and
	// exchanging it. Optional, 10 seconds by default.
	RefreshTimeout time.Duration
	// RefreshEarly is how long before a token's usable lifetime ends
	// (expires_in minus one second, counted from before the exchange starts)
	// the token source begins refreshing on demand. Optional and must not be
	// negative.
	//
	// Zero uses the default schedule: 60 seconds before the usable lifetime
	// ends, or a quarter of the usable lifetime when that is shorter.
	//
	// A positive duration requests that lead time without the default
	// quarter-lifetime lead cap, provided the resulting refresh age
	// (usable - RefreshEarly) is at least a quarter of usable and strictly
	// before the no-handout deadline (usable - min(5s, usable/10)). When a
	// token's lifetime does not satisfy both bounds (for example after a
	// shorter expires_in or when RefreshEarly is at or below the no-handout
	// margin), it falls back to the default schedule.
	//
	// Refreshes are triggered on demand by Token calls rather than a
	// background loop. When Token is called at or after the refresh point
	// while the token is still before its no-handout deadline, it returns the
	// cached token immediately and starts at most one asynchronous refresh
	// (subject to retry backoff). When RefreshEarly is positive and a slow
	// successful exchange finishes at or after its scheduled refresh point
	// while still before the no-handout deadline, the next refresh is placed
	// midway through the remaining usable window rather than in the past; for
	// a 1-nanosecond remaining window, integer division rounds the midpoint
	// offset to zero so the next refresh is due immediately.
	//
	// Adding fields to ExchangeConfig is source-compatible with keyed struct
	// literals, not unkeyed struct literals.
	RefreshEarly time.Duration
	// OnRefresh, if not nil, is called after every refresh attempt, from the
	// goroutine that made it. A successful refresh reports OutcomeOK with a
	// nil Err and ExpiresIn set to the token's server-reported lifetime.
	// Callers waiting for that refresh wait for OnRefresh too, so it should
	// return quickly.
	OnRefresh func(RefreshResult)
}

// Outcome classifies a refresh attempt.
type Outcome string

const (
	// OutcomeOK is a refresh that produced a token.
	OutcomeOK Outcome = "ok"
	// OutcomeIdentityError is a refresh that got no identity token.
	OutcomeIdentityError Outcome = "identity_error"
	// OutcomeExchangeError is a refresh whose exchange produced no access token.
	OutcomeExchangeError Outcome = "exchange_error"
)

// RefreshResult describes one refresh attempt. It never holds a token.
type RefreshResult struct {
	Outcome Outcome
	// Err is nil for OutcomeOK, an [*IdentityError] for OutcomeIdentityError
	// and an [*ExchangeError] for OutcomeExchangeError.
	Err error
	// Duration is how long the attempt took.
	Duration time.Duration
	// ExpiresIn is the new token's lifetime as the authorization server
	// stated it, for OutcomeOK.
	ExpiresIn time.Duration
}

// IdentityError reports that the [IdentityTokenFunc] produced no identity
// token. Err is that function's own error.
type IdentityError struct {
	Err error
}

func (e *IdentityError) Error() string { return "oauth: get identity token: " + e.Err.Error() }
func (e *IdentityError) Unwrap() error { return e.Err }

// ExchangeError reports a token request that produced no access token. Its
// text is made of the fields below and fixed words, and never includes
// anything the server sent.
type ExchangeError struct {
	// StatusCode is the HTTP status of the answer, or 0 when there was none.
	StatusCode int
	// Code is the OAuth error code of the answer when it is one of the Code
	// constants, and empty otherwise.
	Code string
	// Err says why the request got no answer, why the answer could not be
	// read or why its token could not be used: [context.DeadlineExceeded],
	// [context.Canceled] or an error with a fixed text. The HTTP client's own
	// error is not kept, because its text can quote the server.
	Err error
}

func (e *ExchangeError) Error() string {
	switch {
	case e.Err != nil && e.StatusCode != 0:
		return fmt.Sprintf("oauth: token exchange failed: HTTP %d: %v", e.StatusCode, e.Err)
	case e.Err != nil:
		return "oauth: token exchange failed: " + e.Err.Error()
	case e.Code != "":
		return fmt.Sprintf("oauth: token exchange refused: %s (HTTP %d)", e.Code, e.StatusCode)
	case e.StatusCode == http.StatusOK:
		return "oauth: token exchange failed: malformed token response"
	default:
		return fmt.Sprintf("oauth: token exchange failed: HTTP %d", e.StatusCode)
	}
}

func (e *ExchangeError) Unwrap() error { return e.Err }

var (
	errLookup      = errors.New("host lookup failed")
	errCertificate = errors.New("server certificate not accepted")
	errConnect     = errors.New("connection failed")
	errNoResponse  = errors.New("no usable HTTP response")
	errTooLate     = errors.New("access token expired before it arrived")
)

// transportFailure returns the fixed error that stands for an HTTP client error.
func transportFailure(err error) error {
	var (
		timeout     net.Error
		lookup      *net.DNSError
		certificate *tls.CertificateVerificationError
		operation   *net.OpError
	)
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.As(err, &lookup):
		return errLookup
	case errors.As(err, &certificate):
		return errCertificate
	case errors.As(err, &operation) && operation.Op == "dial":
		return errConnect
	default:
		return errNoResponse
	}
}

// NewTokenSource returns a TokenSource that exchanges an identity token for an
// access token at the authorization server's token endpoint and caches the
// access token until shortly before it expires.
//
// The returned TokenSource is safe for concurrent use and makes one exchange at
// a time. Refreshes happen on demand when Token is called rather than in a
// background loop. By default a token is replaced about a minute before it
// expires (or at the lead time configured by [ExchangeConfig.RefreshEarly]);
// until it reaches its no-handout deadline, callers get the cached token
// without waiting, whether the replacement is in progress or has failed. After
// a failed exchange the next one waits for a backoff of 1 to 30 seconds, and
// callers without a usable token get the last error at once. An exchange
// belongs to no single caller: it is bounded by [ExchangeConfig.RefreshTimeout]
// and continues when a waiting caller's context ends, while that caller returns
// with its context's error.
func NewTokenSource(cfg ExchangeConfig) (TokenSource, error) {
	endpoint, err := tokenEndpoint(cfg.Issuer)
	if err != nil {
		return nil, err
	}
	if cfg.FederationRuleID == "" {
		return nil, errors.New("oauth: FederationRuleID is required")
	}
	if cfg.IdentityToken == nil {
		return nil, errors.New("oauth: IdentityToken is required")
	}
	if cfg.RefreshTimeout < 0 {
		return nil, errors.New("oauth: RefreshTimeout must not be negative")
	}
	if cfg.RefreshEarly < 0 {
		return nil, errors.New("oauth: RefreshEarly must not be negative")
	}
	client := http.Client{}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	timeout := cfg.RefreshTimeout
	if timeout == 0 {
		timeout = defaultRefreshTimeout
	}
	return &exchangeTokenSource{
		endpoint:      endpoint,
		rule:          cfg.FederationRuleID,
		resource:      cfg.Resource,
		identityToken: cfg.IdentityToken,
		client:        &client,
		timeout:       timeout,
		refreshEarly:  cfg.RefreshEarly,
		onRefresh:     cfg.OnRefresh,
		now:           time.Now,
	}, nil
}

func tokenEndpoint(issuer string) (string, error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return "", errors.New("oauth: Issuer is not a URL")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", errors.New("oauth: Issuer must be a URL with a host and no path, query or credentials")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return "", errors.New("oauth: Issuer must be https, or http on a loopback address")
	}
	return u.Scheme + "://" + u.Host + tokenPath, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type exchangeTokenSource struct {
	endpoint      string
	rule          string
	resource      string
	identityToken IdentityTokenFunc
	client        *http.Client
	timeout       time.Duration
	refreshEarly  time.Duration
	onRefresh     func(RefreshResult)
	now           func() time.Time

	mu        sync.Mutex
	token     string
	refreshAt time.Time
	expiresAt time.Time
	refresh   *refresh
	lastErr   error
	backoff   time.Duration
	retryAt   time.Time
}

// refresh is one exchange in progress. done is closed once its result is in
// the token source.
type refresh struct {
	done chan struct{}
}

func (s *exchangeTokenSource) Token(ctx context.Context) (string, error) {
	for {
		s.mu.Lock()
		now := s.now()
		usable := s.token != "" && now.Before(s.expiresAt)
		r := s.refresh
		if r == nil && !(usable && now.Before(s.refreshAt)) && !now.Before(s.retryAt) {
			r = &refresh{done: make(chan struct{})}
			s.refresh = r
			// The refresh serves every caller, so it keeps the first caller's
			// context values but not its cancellation or deadline.
			go s.run(context.WithoutCancel(ctx), r)
		}
		token, lastErr := s.token, s.lastErr
		s.mu.Unlock()

		if usable {
			return token, nil
		}
		if r == nil {
			return "", lastErr
		}
		// What the refresh left is judged again, by the clock as it is then.
		select {
		case <-r.done:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func (s *exchangeTokenSource) run(ctx context.Context, r *refresh) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	start := s.now()
	token, lifetime, err := s.exchange(ctx)
	end := s.now()

	// The lifetime is counted from before the request, so the token is never
	// held past the moment the authorization server set. expires_in is whole
	// seconds up to an expiry that is itself cut to a whole second, so as
	// much as a second of it may be gone already.
	usable := lifetime - time.Second
	noHandoutAge := usable - min(expiryMargin, usable/10)
	expiresAt := start.Add(noHandoutAge)
	if err == nil && !end.Before(expiresAt) {
		token, lifetime, err = "", 0, &ExchangeError{StatusCode: http.StatusOK, Err: errTooLate}
	}

	s.mu.Lock()
	if err != nil {
		s.backoff = min(max(2*s.backoff, minBackoff), maxBackoff)
		s.retryAt = end.Add(s.backoff)
		s.lastErr = err
	} else {
		s.token = token
		s.refreshAt = s.refreshTime(start, end, expiresAt, usable, noHandoutAge)
		s.expiresAt = expiresAt
		s.backoff, s.retryAt, s.lastErr = 0, time.Time{}, nil
	}
	s.refresh = nil
	s.mu.Unlock()

	if s.onRefresh != nil {
		result := RefreshResult{Outcome: OutcomeOK, Err: err, Duration: end.Sub(start), ExpiresIn: lifetime}
		var identityErr *IdentityError
		switch {
		case errors.As(err, &identityErr):
			result.Outcome = OutcomeIdentityError
		case err != nil:
			result.Outcome = OutcomeExchangeError
		}
		s.onRefresh(result)
	}
	close(r.done)
}

func (s *exchangeTokenSource) refreshTime(start, end, expiresAt time.Time, usable, noHandoutAge time.Duration) time.Time {
	refreshAge := usable - min(defaultRefreshEarly, usable/4)
	if s.refreshEarly == 0 {
		return start.Add(refreshAge)
	}
	if candidateAge := usable - s.refreshEarly; candidateAge >= usable/4 && candidateAge < noHandoutAge {
		refreshAge = candidateAge
	}
	refreshAt := start.Add(refreshAge)
	if !end.Before(refreshAt) {
		refreshAt = end.Add(expiresAt.Sub(end) / 2)
	}
	return refreshAt
}

func (s *exchangeTokenSource) exchange(ctx context.Context) (string, time.Duration, error) {
	assertion, err := s.identityToken(ctx)
	if err == nil && assertion == "" {
		err = errors.New("empty identity token")
	}
	if err != nil {
		return "", 0, &IdentityError{Err: err}
	}

	form := url.Values{
		"grant_type":         {grantTypeJWTBearer},
		"assertion":          {assertion},
		"federation_rule_id": {s.rule},
	}
	if s.resource != "" {
		form.Set("resource", s.resource)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, &ExchangeError{Err: errNoResponse}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// The transport logs what a server sends on an idle connection, so the
	// connection is not kept.
	req.Close = true
	res, err := s.client.Do(req)
	if err != nil {
		return "", 0, &ExchangeError{Err: transportFailure(err)}
	}
	defer res.Body.Close()
	// The body of a protocol switch is the connection itself, which no
	// deadline closes.
	if res.StatusCode == http.StatusSwitchingProtocols {
		return "", 0, &ExchangeError{StatusCode: res.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return "", 0, &ExchangeError{StatusCode: res.StatusCode, Err: transportFailure(err)}
	}
	tooLarge := len(body) > maxResponseBytes

	if res.StatusCode != http.StatusOK {
		exchangeErr := &ExchangeError{StatusCode: res.StatusCode}
		var answer struct {
			Error string `json:"error"`
		}
		if !tooLarge && json.Unmarshal(body, &answer) == nil {
			for _, code := range knownCodes {
				if answer.Error == code {
					exchangeErr.Code = code
				}
			}
		}
		return "", 0, exchangeErr
	}

	var answer struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	malformed := tooLarge || json.Unmarshal(body, &answer) != nil ||
		!strings.EqualFold(answer.TokenType, "Bearer") || !isBearerToken(answer.AccessToken) ||
		answer.ExpiresIn < minExpiresIn || answer.ExpiresIn > int64(24*time.Hour/time.Second)
	if malformed {
		return "", 0, &ExchangeError{StatusCode: http.StatusOK}
	}
	return answer.AccessToken, time.Duration(answer.ExpiresIn) * time.Second, nil
}

// isBearerToken reports whether token can be sent in an Authorization header.
func isBearerToken(token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= ' ' || token[i] >= 0x7f {
			return false
		}
	}
	return true
}
