package oauth_test

import (
	"context"
	"log"
	"os"

	"github.com/kernel/hypeman-go"
	"github.com/kernel/hypeman-go/lib/oauth"
	"github.com/kernel/hypeman-go/option"
)

func ExampleStaticTokenSource() {
	client := hypeman.NewClient(
		option.WithBaseURL("https://hypeman.example.com"),
		oauth.WithTokenSource(oauth.StaticTokenSource(os.Getenv("HYPEMAN_API_KEY"))),
	)
	_, _ = client.Health.Check(context.Background())
}

func ExampleNewTokenSource() {
	// The workload's identity token, read anew for every exchange.
	identityToken := func(ctx context.Context) (string, error) {
		token, err := os.ReadFile("/var/run/secrets/tokens/hypeman")
		return string(token), err
	}
	tokens, err := oauth.NewTokenSource(oauth.ExchangeConfig{
		Issuer:           "https://auth.example.com",
		FederationRuleID: "my-service",
		Resource:         "https://hypeman.example.com",
		IdentityToken:    identityToken,
		OnRefresh: func(r oauth.RefreshResult) {
			log.Printf("hypeman token refresh: %s in %s", r.Outcome, r.Duration)
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	client := hypeman.NewClient(
		option.WithBaseURL("https://hypeman.example.com"),
		oauth.WithTokenSource(tokens),
	)
	_, _ = client.Health.Check(context.Background())
}

func ExampleFallback() {
	identityToken := func(ctx context.Context) (string, error) {
		token, err := os.ReadFile("/var/run/secrets/tokens/hypeman")
		return string(token), err
	}
	exchanged, err := oauth.NewTokenSource(oauth.ExchangeConfig{
		Issuer:           "https://auth.example.com",
		FederationRuleID: "my-service",
		IdentityToken:    identityToken,
	})
	if err != nil {
		log.Fatal(err)
	}
	// While no access token can be had, requests carry the API key.
	tokens := oauth.Fallback(exchanged, oauth.StaticTokenSource(os.Getenv("HYPEMAN_API_KEY")), func(ctx context.Context, err error) {
		log.Printf("hypeman: using the API key: %v", err)
	})
	client := hypeman.NewClient(
		option.WithBaseURL("https://hypeman.example.com"),
		oauth.WithTokenSource(tokens),
	)
	_, _ = client.Health.Check(context.Background())
}
