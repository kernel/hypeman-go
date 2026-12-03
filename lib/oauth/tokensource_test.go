package oauth

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tokenSourceFunc func(ctx context.Context) (string, error)

func (f tokenSourceFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

func TestStaticTokenSource(t *testing.T) {
	token, err := StaticTokenSource("static").Token(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "static", token)
}

func TestFallback(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "value")
	primaryErr := errors.New("primary failed")
	failing := tokenSourceFunc(func(context.Context) (string, error) { return "", primaryErr })

	t.Run("primary succeeds", func(t *testing.T) {
		ts := Fallback(StaticTokenSource("primary"), StaticTokenSource("fallback"), func(context.Context, error) {
			t.Error("fallback observed without a failure")
		})
		token, err := ts.Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "primary", token)
	})

	t.Run("primary fails", func(t *testing.T) {
		var observed []error
		ts := Fallback(failing, StaticTokenSource("fallback"), func(ctx context.Context, err error) {
			assert.Equal(t, "value", ctx.Value(key{}))
			observed = append(observed, err)
		})
		for range 2 {
			token, err := ts.Token(ctx)
			require.NoError(t, err)
			assert.Equal(t, "fallback", token)
		}
		assert.Equal(t, []error{primaryErr, primaryErr}, observed)
	})

	t.Run("no observer", func(t *testing.T) {
		token, err := Fallback(failing, StaticTokenSource("fallback"), nil).Token(ctx)
		require.NoError(t, err)
		assert.Equal(t, "fallback", token)
	})

	t.Run("both fail", func(t *testing.T) {
		fallbackErr := errors.New("fallback failed")
		ts := Fallback(failing, tokenSourceFunc(func(context.Context) (string, error) { return "", fallbackErr }), nil)
		_, err := ts.Token(ctx)
		assert.ErrorIs(t, err, fallbackErr)
	})

	t.Run("the caller's context is done", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		ts := Fallback(
			tokenSourceFunc(func(ctx context.Context) (string, error) { return "", ctx.Err() }),
			tokenSourceFunc(func(context.Context) (string, error) {
				t.Error("fallback used for a caller that gave up")
				return "", nil
			}),
			func(context.Context, error) { t.Error("fallback observed for a caller that gave up") },
		)
		_, err := ts.Token(cancelled)
		assert.ErrorIs(t, err, context.Canceled)
	})
}
