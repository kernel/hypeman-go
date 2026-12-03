package oauth

import "context"

// TokenSource returns the bearer token to present to a Hypeman server.
// Implementations must be safe for concurrent use.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type staticTokenSource string

func (s staticTokenSource) Token(context.Context) (string, error) { return string(s), nil }

// StaticTokenSource returns a TokenSource that always returns token.
func StaticTokenSource(token string) TokenSource {
	return staticTokenSource(token)
}

type fallbackTokenSource struct {
	primary, fallback TokenSource
	onFallback        func(ctx context.Context, err error)
}

func (f fallbackTokenSource) Token(ctx context.Context) (string, error) {
	token, err := f.primary.Token(ctx)
	if err == nil {
		return token, nil
	}
	if ctx.Err() != nil {
		return "", err
	}
	if f.onFallback != nil {
		f.onFallback(ctx, err)
	}
	return f.fallback.Token(ctx)
}

// Fallback returns primary's token, or fallback's when primary fails.
// onFallback, if not nil, observes the error each time the fallback is used.
// A caller whose own context is done gets primary's error and no fallback.
func Fallback(primary, fallback TokenSource, onFallback func(ctx context.Context, err error)) TokenSource {
	return fallbackTokenSource{primary: primary, fallback: fallback, onFallback: onFallback}
}
