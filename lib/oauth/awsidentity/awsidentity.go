// Package awsidentity provides identity tokens for [oauth.NewTokenSource] from
// AWS outbound identity federation: the STS GetWebIdentityToken call, which
// returns a JWT that names the calling IAM principal.
//
// The principal needs permission for sts:GetWebIdentityToken, and the account
// must have outbound identity federation enabled.
//
// The STS client must have a region. STS does not serve GetWebIdentityToken
// from its global endpoint, which is where a client with the region
// "aws-global" or a base endpoint of https://sts.amazonaws.com sends it, and a
// client without a region fails before sending anything.
//
//	stsClient := sts.NewFromConfig(awsConfig) // awsConfig.Region is set
//	identityToken, err := awsidentity.NewTokenFunc(awsidentity.Config{
//		Client:   stsClient,
//		Audience: "https://auth.example.com",
//	})
//
// This is the only package of the SDK that imports the AWS SDK.
package awsidentity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/kernel/hypeman-go/lib/oauth"
)

// Signing algorithms STS offers for the identity token.
const (
	ES384 = "ES384"
	RS256 = "RS256"
)

// MaxDuration is the longest identity token lifetime this package asks for,
// and the default.
const MaxDuration = 5 * time.Minute

// Client is the part of [sts.Client] this package uses.
type Client interface {
	GetWebIdentityToken(ctx context.Context, params *sts.GetWebIdentityTokenInput, optFns ...func(*sts.Options)) (*sts.GetWebIdentityTokenOutput, error)
}

// Config configures [NewTokenFunc].
type Config struct {
	// Client is an [sts.Client].
	Client Client
	// Audience is the identity token's aud claim: the audience the
	// authorization server's federation rule expects, usually the
	// authorization server's own URL.
	Audience string
	// Duration is the identity token's lifetime, in whole seconds from one to
	// five minutes. Optional, five minutes by default. An identity token is
	// spent in one exchange, and an authorization server refuses one that
	// lives longer than its issuer configuration allows.
	Duration time.Duration
	// SigningAlgorithm is ES384 or RS256. Optional, ES384 by default. STS
	// requires one to be named.
	SigningAlgorithm string
}

// NewTokenFunc returns a function that asks STS for a new identity token on
// every call.
func NewTokenFunc(cfg Config) (oauth.IdentityTokenFunc, error) {
	if cfg.Client == nil {
		return nil, errors.New("awsidentity: Client is required")
	}
	if cfg.Audience == "" {
		return nil, errors.New("awsidentity: Audience is required")
	}
	duration := cfg.Duration
	if duration == 0 {
		duration = MaxDuration
	}
	if duration < time.Minute || duration > MaxDuration || duration%time.Second != 0 {
		return nil, errors.New("awsidentity: Duration must be whole seconds from one to five minutes")
	}
	seconds := int32(duration / time.Second)
	algorithm := cfg.SigningAlgorithm
	switch algorithm {
	case "":
		algorithm = ES384
	case ES384, RS256:
	default:
		return nil, errors.New("awsidentity: SigningAlgorithm must be ES384 or RS256")
	}
	return func(ctx context.Context) (string, error) {
		out, err := cfg.Client.GetWebIdentityToken(ctx, &sts.GetWebIdentityTokenInput{
			Audience:         []string{cfg.Audience},
			SigningAlgorithm: &algorithm,
			DurationSeconds:  &seconds,
		})
		if err != nil {
			return "", fmt.Errorf("awsidentity: GetWebIdentityToken: %w", err)
		}
		if out == nil || out.WebIdentityToken == nil || *out.WebIdentityToken == "" {
			return "", errors.New("awsidentity: GetWebIdentityToken returned no token")
		}
		return *out.WebIdentityToken, nil
	}, nil
}
