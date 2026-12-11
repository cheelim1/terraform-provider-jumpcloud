package jumpcloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// defaultTokenURL is where a service account's client credentials are
// exchanged for an access token. JumpCloud documents no regional variant.
const defaultTokenURL = "https://admin-oauth.id.jumpcloud.com/oauth2/token"

// serviceAccountClient returns an HTTP client that authenticates as the
// configured service account. The transport, not a header, carries the Bearer
// token: tokens last about an hour with no refresh token, so it fetches a new
// one when the cached one runs out, which an apply can outlast.
//
// It fetches a token up front so wrong credentials fail at configure time with
// a clear error instead of on the first resource.
func (c *Config) serviceAccountClient() (*http.Client, error) {
	tokenURL := c.TokenURL
	if tokenURL == "" {
		tokenURL = defaultTokenURL
	}

	creds := clientcredentials.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		TokenURL:     tokenURL,
		Scopes:       []string{"api"},
		AuthStyle:    oauth2.AuthStyleInHeader,
	}
	source := creds.TokenSource(context.Background())
	if _, err := source.Token(); err != nil {
		return nil, fmt.Errorf("could not get an access token for service account %q: %w", c.ClientID, err)
	}

	return &http.Client{Transport: &oauth2.Transport{Source: source, Base: http.DefaultTransport}}, nil
}

// validate checks that exactly one way of authenticating is configured. It
// runs on the resolved values rather than as schema ExactlyOneOf, which this
// SDK version evaluates against the raw config only and so would reject
// credentials supplied through environment variables.
func (c *Config) validate() error {
	hasKey := c.APIKey != ""
	hasID := c.ClientID != ""
	hasSecret := c.ClientSecret != ""

	switch {
	case hasKey && (hasID || hasSecret):
		return errors.New("api_key (JUMPCLOUD_API_KEY) cannot be combined with client_id/client_secret " +
			"(JUMPCLOUD_CLIENT_ID/JUMPCLOUD_CLIENT_SECRET): configure either an API key or a service account")
	case hasID != hasSecret:
		return errors.New("client_id (JUMPCLOUD_CLIENT_ID) and client_secret (JUMPCLOUD_CLIENT_SECRET) must be set together")
	case !hasKey && !hasID:
		return errors.New("no credentials configured: set api_key (JUMPCLOUD_API_KEY), " +
			"or client_id and client_secret (JUMPCLOUD_CLIENT_ID, JUMPCLOUD_CLIENT_SECRET) for a service account")
	}
	return nil
}
