// Package oauth authenticates a Hypeman client with tokens from a
// [TokenSource] instead of a fixed API key.
//
// A Hypeman server accepts short-lived access tokens issued by an OAuth
// authorization server (hypeman-auth). A workload gets one by presenting an
// OIDC identity token it already has, from its cloud provider or CI system, to
// the authorization server's token endpoint. [NewTokenSource] does that
// exchange, caches the access token and replaces it before it expires.
// [WithTokenSource] makes a client ask the TokenSource for the token of every
// request it sends.
//
// A static token:
//
//	client := hypeman.NewClient(
//		option.WithBaseURL("https://hypeman.example.com"),
//		oauth.WithTokenSource(oauth.StaticTokenSource(apiKey)),
//	)
//
// An exchanged token. The identity token function is called for every
// exchange, because an identity token may be accepted only once; package
// awsidentity has one for AWS.
//
//	tokens, err := oauth.NewTokenSource(oauth.ExchangeConfig{
//		Issuer:           "https://auth.example.com",
//		FederationRuleID: "my-service",
//		Resource:         "https://hypeman.example.com",
//		IdentityToken:    identityToken,
//	})
//	if err != nil {
//		return err
//	}
//	client := hypeman.NewClient(
//		option.WithBaseURL("https://hypeman.example.com"),
//		oauth.WithTokenSource(tokens),
//	)
//
// One TokenSource can serve any number of clients whose servers accept the
// same audience.
//
// An exchanged token with a static token to fall back on, for the time the
// authorization server cannot be reached:
//
//	tokens = oauth.Fallback(tokens, oauth.StaticTokenSource(apiKey), func(ctx context.Context, err error) {
//		fallbacks.Add(1)
//	})
//
// # Errors
//
// A failed exchange is an [*IdentityError] when no identity token could be
// obtained and an [*ExchangeError] otherwise. An IdentityError holds the
// identity token function's own error. An ExchangeError and a
// [RefreshResult] never contain a token or anything else the authorization
// server sent, other than the HTTP status and, when the answer named one of
// the Code constants, that code.
package oauth
