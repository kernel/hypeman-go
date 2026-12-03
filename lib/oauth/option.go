package oauth

import (
	"fmt"
	"net/http"

	"github.com/kernel/hypeman-go/option"
)

// WithTokenSource authenticates every request with a token from ts. The token
// is asked for on every attempt, including the client's own retries, and
// replaces any Authorization header set earlier, such as the one from
// [option.WithAPIKey] or the HYPEMAN_API_KEY environment variable.
//
// When ts fails, the request fails with an error that wraps the token source's
// error. Nothing is sent and the attempt is not retried.
func WithTokenSource(ts TokenSource) option.RequestOption {
	return option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		token, err := ts.Token(req.Context())
		if err != nil {
			// The client retries an attempt that produced no response. This
			// placeholder carries the header it reads as "do not retry".
			notSent := &http.Response{Header: http.Header{"X-Should-Retry": {"false"}}, Body: http.NoBody, Request: req}
			return notSent, fmt.Errorf("oauth: get token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return next(req)
	})
}
