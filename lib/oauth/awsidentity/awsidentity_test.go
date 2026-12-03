package awsidentity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sts"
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

func TestTokenFuncErrors(t *testing.T) {
	cause := errors.New("access denied")
	identityToken, err := NewTokenFunc(Config{Client: &fakeSTS{err: cause}, Audience: "https://auth.example.com"})
	require.NoError(t, err)
	_, err = identityToken(context.Background())
	assert.ErrorIs(t, err, cause)

	identityToken, err = NewTokenFunc(Config{Client: &fakeSTS{}, Audience: "https://auth.example.com"})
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
