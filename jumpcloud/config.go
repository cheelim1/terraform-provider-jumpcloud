package jumpcloud

import (
	"net/http"

	jcapiv2 "github.com/TheJumpCloud/jcapi-go/v2"
)

const (
	headerAccept = "application/json"
)

// Config holds the JC configuration. Authenticate with either APIKey or the
// ClientID/ClientSecret pair of a service account.
type Config struct {
	APIKey       string // User specific auth token
	ClientID     string // Service account client ID
	ClientSecret string // Service account client secret
	OrgID        string // Organization ID

	// TokenURL overrides the service account token endpoint; tests point it at
	// a fake server.
	TokenURL string
}

// Client instantiates a jcapiv2.Configuration struct that is passed
// to every Resource operation
func (c *Config) Client() (interface{}, error) {
	config := jcapiv2.NewConfiguration()

	if c.ClientID != "" {
		httpClient, err := c.serviceAccountClient()
		if err != nil {
			return nil, err
		}
		config.HTTPClient = httpClient
	} else {
		// Set the HTTP client up front. jcapiv2.NewAPIClient fills in
		// http.DefaultClient on the configuration it's given when this is nil --
		// and every resource calls it on this one shared configuration, so with
		// Terraform's parallelism those writes race. Same client, set once.
		config.HTTPClient = http.DefaultClient
		config.AddDefaultHeader("x-api-key", c.APIKey)
	}

	if c.OrgID != "" {
		config.AddDefaultHeader("x-org-id", c.OrgID)
	}
	// Instantiate the API client
	return config, nil
}
