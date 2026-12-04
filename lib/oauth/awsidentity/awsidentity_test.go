package awsidentity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ Client = (*sts.Client)(nil)

type fakeSTS struct {
	inputs []*sts.GetWebIdentityTokenInput
	tokens []string
	err    error
}

func (f *fakeSTS) GetWebIdentityToken(_ context.Context, in *sts.GetWebIdentityTokenInput, _ ...func(*sts.Options)) (*sts.GetWebIdentityTokenOutput, error) {
	f.inputs = append(f.inputs, in)
	if f.err != nil {
		return nil, f.err
	}
	if len(f.tokens) == 0 {
		return &sts.GetWebIdentityTokenOutput{}, nil
	}
	token := f.tokens[0]
	f.tokens = f.tokens[1:]
	return &sts.GetWebIdentityTokenOutput{WebIdentityToken: &token}, nil
}

func TestTokenFuncAsksForANewTokenOnEveryCall(t *testing.T) {
	client := &fakeSTS{tokens: []string{"identity-1", "identity-2"}}
	identityToken, err := NewTokenFunc(Config{Client: client, Audience: "https://auth.example.com"})
	require.NoError(t, err)

	for _, want := range []string{"identity-1", "identity-2"} {
		token, err := identityToken(context.Background())
		require.NoError(t, err)
		assert.Equal(t, want, token)
	}

	require.Len(t, client.inputs, 2)
	for _, in := range client.inputs {
		assert.Equal(t, []string{"https://auth.example.com"}, in.Audience)
		require.NotNil(t, in.SigningAlgorithm)
		assert.Equal(t, "ES384", *in.SigningAlgorithm)
		require.NotNil(t, in.DurationSeconds)
		assert.EqualValues(t, 300, *in.DurationSeconds)
		assert.Empty(t, in.Tags)
	}
}

func TestTokenFuncPassesTheDurationAndAlgorithm(t *testing.T) {
	client := &fakeSTS{tokens: []string{"identity"}}
	identityToken, err := NewTokenFunc(Config{Client: client, Audience: "https://auth.example.com", Duration: 90 * time.Second, SigningAlgorithm: RS256})
	require.NoError(t, err)
	_, err = identityToken(context.Background())
	require.NoError(t, err)

	require.Len(t, client.inputs, 1)
	assert.Equal(t, "RS256", *client.inputs[0].SigningAlgorithm)
	assert.EqualValues(t, 90, *client.inputs[0].DurationSeconds)
}

func TestTokenFuncErrorsKeepNothingSTSSent(t *testing.T) {
	const secret = "eyJzZWNyZXQ.identity-token-text.c2lnbmF0dXJl"
	answered := func(status int, code string) error {
		return &smithy.OperationError{ServiceID: "STS", OperationName: "GetWebIdentityToken", Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: "echo " + secret},
		}}
	}
	for name, test := range map[string]struct {
		cause error
		want  Error
		text  string
	}{
		"refused": {
			cause: answered(403, "AccessDenied"),
			want:  Error{Code: "AccessDenied", StatusCode: 403},
			text:  "awsidentity: GetWebIdentityToken refused: AccessDenied (HTTP 403)",
		},
		"refused by the operation": {
			cause: answered(400, "SessionDurationEscalationException"),
			want:  Error{Code: "SessionDurationEscalationException", StatusCode: 400},
			text:  "awsidentity: GetWebIdentityToken refused: SessionDurationEscalationException (HTTP 400)",
		},
		"code that is not a code": {
			cause: answered(400, secret),
			want:  Error{StatusCode: 400},
			text:  "awsidentity: GetWebIdentityToken failed: HTTP 400",
		},
		"unknown code that looks like one": {
			cause: answered(400, "IdentityTokenTextException"),
			want:  Error{StatusCode: 400},
			text:  "awsidentity: GetWebIdentityToken failed: HTTP 400",
		},
		"answer that could not be read": {
			cause: &smithy.OperationError{Err: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 200}},
				Err:      &smithy.DeserializationError{Err: errors.New("unexpected " + secret), Snapshot: []byte(secret)},
			}},
			want: Error{StatusCode: 200},
			text: "awsidentity: GetWebIdentityToken failed: HTTP 200",
		},
		"no answer": {
			cause: &smithy.OperationError{Err: errors.New("get identity: " + secret)},
			text:  "awsidentity: GetWebIdentityToken failed without an answer",
		},
		"deadline": {
			cause: &smithy.OperationError{Err: fmt.Errorf("%s: %w", secret, context.DeadlineExceeded)},
			want:  Error{Err: context.DeadlineExceeded},
			text:  "awsidentity: GetWebIdentityToken: context deadline exceeded",
		},
		"cancelled": {
			cause: &smithy.OperationError{Err: &smithy.CanceledError{Err: context.Canceled}},
			want:  Error{Err: context.Canceled},
			text:  "awsidentity: GetWebIdentityToken: context canceled",
		},
	} {
		t.Run(name, func(t *testing.T) {
			identityToken, err := NewTokenFunc(Config{Client: &fakeSTS{err: test.cause}, Audience: "https://auth.example.com"})
			require.NoError(t, err)
			_, err = identityToken(context.Background())

			var callErr *Error
			require.ErrorAs(t, err, &callErr)
			assert.Equal(t, test.want, *callErr)
			assert.Equal(t, test.text, err.Error())
			assert.NotErrorIs(t, err, test.cause)
			for _, rendering := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err), fmt.Sprintf("%+v", errors.Unwrap(err))} {
				assert.NotContains(t, rendering, "identity-token-text")
				assert.NotContains(t, rendering, "IdentityTokenText")
			}
		})
	}
}

func TestTokenFuncWithoutATokenInTheAnswer(t *testing.T) {
	identityToken, err := NewTokenFunc(Config{Client: &fakeSTS{}, Audience: "https://auth.example.com"})
	require.NoError(t, err)
	_, err = identityToken(context.Background())
	assert.Error(t, err)
}

func TestNewTokenFuncValidatesItsConfiguration(t *testing.T) {
	valid := Config{Client: &fakeSTS{}, Audience: "https://auth.example.com"}
	for name, change := range map[string]func(*Config){
		"no client":            func(c *Config) { c.Client = nil },
		"no audience":          func(c *Config) { c.Audience = "" },
		"duration too short":   func(c *Config) { c.Duration = 59 * time.Second },
		"duration too long":    func(c *Config) { c.Duration = 301 * time.Second },
		"fractional duration":  func(c *Config) { c.Duration = 90*time.Second + time.Millisecond },
		"negative duration":    func(c *Config) { c.Duration = -time.Minute },
		"unknown algorithm":    func(c *Config) { c.SigningAlgorithm = "HS256" },
		"lower case algorithm": func(c *Config) { c.SigningAlgorithm = "es384" },
	} {
		cfg := valid
		change(&cfg)
		_, err := NewTokenFunc(cfg)
		assert.Error(t, err, name)
	}
	for _, d := range []time.Duration{0, time.Minute, 5 * time.Minute} {
		cfg := valid
		cfg.Duration = d
		_, err := NewTokenFunc(cfg)
		assert.NoError(t, err, d)
	}
}
