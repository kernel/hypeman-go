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
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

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
			return "", callError(err)
		}
		if out == nil || out.WebIdentityToken == nil || *out.WebIdentityToken == "" {
			return "", errors.New("awsidentity: GetWebIdentityToken returned no token")
		}
		return *out.WebIdentityToken, nil
	}, nil
}

// Error reports a GetWebIdentityToken call that returned no token. Its text is
// made of the fields below and fixed words. The AWS SDK's own error is not
// kept, because it can hold what STS sent.
type Error struct {
	// Code is the AWS error code of the answer, such as AccessDenied, when
	// it is one this package knows. Any other code is left out.
	Code string
	// StatusCode is the HTTP status of the answer, or 0 when there was none:
	// no credentials, no region, or no connection.
	StatusCode int
	// Err is [context.DeadlineExceeded] or [context.Canceled] when that is
	// why the call ended, and nil otherwise.
	Err error
}

func (e *Error) Error() string {
	switch {
	case e.Err != nil:
		return "awsidentity: GetWebIdentityToken: " + e.Err.Error()
	case e.Code != "":
		return fmt.Sprintf("awsidentity: GetWebIdentityToken refused: %s (HTTP %d)", e.Code, e.StatusCode)
	case e.StatusCode != 0:
		return fmt.Sprintf("awsidentity: GetWebIdentityToken failed: HTTP %d", e.StatusCode)
	default:
		return "awsidentity: GetWebIdentityToken failed without an answer"
	}
}

func (e *Error) Unwrap() error { return e.Err }

// The error codes kept in Error.Code: those of GetWebIdentityToken and the
// ones AWS answers any signed request with.
var knownCodes = []string{
	"JWTPayloadSizeExceededException",
	"OutboundWebIdentityFederationDisabledException",
	"SessionDurationEscalationException",
	"AccessDenied",
	"AccessDeniedException",
	"ExpiredToken",
	"ExpiredTokenException",
	"IncompleteSignature",
	"InternalFailure",
	"InvalidClientTokenId",
	"InvalidParameterValue",
	"MissingAuthenticationToken",
	"OptInRequired",
	"RegionDisabledException",
	"RequestExpired",
	"ServiceUnavailable",
	"SignatureDoesNotMatch",
	"Throttling",
	"ThrottlingException",
	"UnrecognizedClientException",
	"ValidationError",
}

func callError(err error) *Error {
	out := &Error{}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		out.Err = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		out.Err = context.Canceled
	}
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		out.StatusCode = response.HTTPStatusCode()
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		if i := slices.Index(knownCodes, api.ErrorCode()); i >= 0 {
			out.Code = knownCodes[i]
		}
	}
	return out
}
