package jumpcloud

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	jcapiv1 "github.com/TheJumpCloud/jcapi-go/v1"
	jcapiv2 "github.com/TheJumpCloud/jcapi-go/v2"
	"github.com/hashicorp/terraform-plugin-sdk/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testClientID     = "sa_test123"
	testClientSecret = "s3cret-value"
)

// fakeTokenServer stands in for JumpCloud's OAuth token endpoint and records
// what it was asked for. Each token it issues is numbered so a test can tell a
// refreshed token from a cached one.
type fakeTokenServer struct {
	*httptest.Server

	mu        sync.Mutex
	requests  int
	method    string
	authz     string
	form      url.Values
	expiresIn int
	reject    bool
}

func newFakeTokenServer(t *testing.T, expiresIn int) *fakeTokenServer {
	t.Helper()
	f := &fakeTokenServer{expiresIn: expiresIn}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests++
		f.method = r.Method
		f.authz = r.Header.Get("Authorization")
		_ = r.ParseForm()
		f.form = r.PostForm

		w.Header().Set("Content-Type", "application/json")
		if f.reject {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"token-%d","token_type":"bearer","expires_in":%d,"scope":"api"}`,
			f.requests, f.expiresIn)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeTokenServer) tokenRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// recordingAPIServer answers every request with an empty JSON object and keeps
// the headers it received.
type recordingAPIServer struct {
	*httptest.Server

	mu   sync.Mutex
	seen []http.Header
}

func newRecordingAPIServer(t *testing.T) *recordingAPIServer {
	t.Helper()
	s := &recordingAPIServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, r.Header.Clone())
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *recordingAPIServer) headers() []http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]http.Header(nil), s.seen...)
}

func serviceAccountConfig(tokens *fakeTokenServer, api *recordingAPIServer, orgID string) *jcapiv2.Configuration {
	c := Config{ClientID: testClientID, ClientSecret: testClientSecret, OrgID: orgID, TokenURL: tokens.URL}
	meta, err := c.Client()
	if err != nil {
		panic(err)
	}
	config := meta.(*jcapiv2.Configuration)
	config.BasePath = api.URL + "/v2"
	return config
}

func TestServiceAccountTokenRequest(t *testing.T) {
	tokens := newFakeTokenServer(t, 3600)
	api := newRecordingAPIServer(t)

	serviceAccountConfig(tokens, api, "")

	tokens.mu.Lock()
	defer tokens.mu.Unlock()
	assert.Equal(t, http.MethodPost, tokens.method)
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte(testClientID+":"+testClientSecret))
	assert.Equal(t, wantBasic, tokens.authz, "credentials go in the Basic header, not the body")
	assert.Equal(t, "client_credentials", tokens.form.Get("grant_type"))
	assert.Equal(t, "api", tokens.form.Get("scope"))
	assert.Empty(t, tokens.form.Get("client_secret"), "the secret must not also be sent in the body")
}

// Every route to JumpCloud has to carry the Bearer token -- both SDKs and the
// raw helpers -- and none may send an API key.
func TestServiceAccountAuthenticatesEveryRoute(t *testing.T) {
	tokens := newFakeTokenServer(t, 3600)
	api := newRecordingAPIServer(t)
	config := serviceAccountConfig(tokens, api, "org-1")

	_, _, err := jcapiv2.NewAPIClient(config).UserGroupsApi.GroupsUserGet(context.Background(), "g1", "application/json", "application/json", nil)
	require.NoError(t, err)

	configv1 := convertV2toV1Config(config)
	_, _, err = jcapiv1.NewAPIClient(configv1).SystemusersApi.SystemusersGet(context.Background(), "u1", "application/json", "application/json", nil)
	require.NoError(t, err)

	_, err = jcGetRaw(rawClientV2(config), "/usergroups/g1")
	require.NoError(t, err)
	_, err = ApplicationGetRaw(rawClientV1(configv1), "app1")
	require.NoError(t, err)
	_, err = jcWriteRaw(http.MethodPut, rawClientV1(configv1), "/systemusers/u1", map[string]interface{}{"x": 1})
	require.NoError(t, err)

	seen := api.headers()
	require.Len(t, seen, 5)
	for i, h := range seen {
		assert.Equal(t, "Bearer token-1", h.Get("Authorization"), "request %d", i)
		_, hasKey := h["X-Api-Key"]
		assert.False(t, hasKey, "request %d must not send x-api-key", i)
		assert.Equal(t, "org-1", h.Get("x-org-id"), "request %d", i)
	}
	assert.Equal(t, 1, tokens.tokenRequests(), "one token should serve all of them")
}

func TestServiceAccountMetadataXMLUsesBearerToken(t *testing.T) {
	tokens := newFakeTokenServer(t, 3600)
	api := newRecordingAPIServer(t)
	configv1 := convertV2toV1Config(serviceAccountConfig(tokens, api, "org-1"))
	configv1.BasePath = api.URL

	_, err := GetApplicationMetadataXml(rawClientV1(configv1), "org-1", "app1")
	require.NoError(t, err)

	seen := api.headers()
	require.Len(t, seen, 1)
	assert.Equal(t, "Bearer token-1", seen[0].Get("Authorization"))
	_, hasKey := seen[0]["X-Api-Key"]
	assert.False(t, hasKey)
}

// Tokens last about an hour and have no refresh token, so a long apply has to
// fetch a new one rather than keep sending an expired token.
func TestServiceAccountFetchesNewTokenWhenExpired(t *testing.T) {
	tokens := newFakeTokenServer(t, 1) // inside oauth2's expiry margin: never reusable
	api := newRecordingAPIServer(t)
	config := serviceAccountConfig(tokens, api, "")

	_, err := jcGetRaw(rawClientV2(config), "/usergroups/g1")
	require.NoError(t, err)
	_, err = jcGetRaw(rawClientV2(config), "/usergroups/g1")
	require.NoError(t, err)

	seen := api.headers()
	require.Len(t, seen, 2)
	assert.NotEqual(t, seen[0].Get("Authorization"), seen[1].Get("Authorization"))
	assert.Equal(t, 3, tokens.tokenRequests(), "configure-time fetch plus one per expired call")
}

func TestServiceAccountBadCredentialsFailAtConfigure(t *testing.T) {
	tokens := newFakeTokenServer(t, 3600)
	tokens.reject = true

	c := Config{ClientID: testClientID, ClientSecret: testClientSecret, TokenURL: tokens.URL}
	_, err := c.Client()

	require.Error(t, err)
	assert.Contains(t, err.Error(), testClientID)
	assert.NotContains(t, err.Error(), testClientSecret, "the secret must never appear in an error")
}

// A token endpoint that accepts the connection but never answers must not hang
// configure, which runs while Terraform holds its state lock.
func TestServiceAccountTokenRequestTimesOutOnStalledServer(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	orig := tokenRequestTimeout
	tokenRequestTimeout = 100 * time.Millisecond
	defer func() { tokenRequestTimeout = orig }()

	start := time.Now()
	_, err := (&Config{ClientID: testClientID, ClientSecret: testClientSecret, TokenURL: server.URL}).Client()

	require.Error(t, err, "a stalled token request must fail rather than hang")
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestAPIKeyModeIsUnchanged(t *testing.T) {
	api := newRecordingAPIServer(t)
	meta, err := (&Config{APIKey: "test-key", OrgID: "org-1"}).Client()
	require.NoError(t, err)
	config := meta.(*jcapiv2.Configuration)
	config.BasePath = api.URL + "/v2"

	_, err = jcGetRaw(rawClientV2(config), "/usergroups/g1")
	require.NoError(t, err)
	_, _, err = jcapiv1.NewAPIClient(convertV2toV1Config(config)).SystemusersApi.SystemusersGet(context.Background(), "u1", "application/json", "application/json", nil)
	require.NoError(t, err)

	seen := api.headers()
	require.Len(t, seen, 2)
	for _, h := range seen {
		assert.Equal(t, "test-key", h.Get("x-api-key"))
		assert.Equal(t, "org-1", h.Get("x-org-id"))
		assert.Empty(t, h.Get("Authorization"))
	}
}

func TestConfigValidate(t *testing.T) {
	cases := []struct {
		name    string
		config  Config
		wantErr string
	}{
		{"api key", Config{APIKey: "k"}, ""},
		{"service account", Config{ClientID: "id", ClientSecret: "s"}, ""},
		{"nothing", Config{}, "no credentials configured"},
		{"both", Config{APIKey: "k", ClientID: "id", ClientSecret: "s"}, "cannot be combined"},
		{"key and half a pair", Config{APIKey: "k", ClientID: "id"}, "cannot be combined"},
		{"id only", Config{ClientID: "id"}, "must be set together"},
		{"secret only", Config{ClientSecret: "s"}, "must be set together"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.config.validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// terraform validate runs the schema checks without configuring the provider,
// so a bad combination written in the configuration is caught there.
func TestProviderSchemaRejectsInvalidCredentialCombinations(t *testing.T) {
	cases := []struct {
		name    string
		raw     map[string]interface{}
		wantErr bool
	}{
		{"api key", map[string]interface{}{"api_key": "k"}, false},
		{"service account", map[string]interface{}{"client_id": "id", "client_secret": "s"}, false},
		{"both", map[string]interface{}{"api_key": "k", "client_id": "id", "client_secret": "s"}, true},
		{"api key and client id", map[string]interface{}{"api_key": "k", "client_id": "id"}, true},
		{"client id only", map[string]interface{}{"client_id": "id"}, true},
		{"client secret only", map[string]interface{}{"client_secret": "s"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := Provider().Validate(terraform.NewResourceConfigRaw(tc.raw))
			if tc.wantErr {
				assert.NotEmpty(t, errs)
			} else {
				assert.Empty(t, errs)
			}
		})
	}
}

func TestProviderConfigureRejectsAmbiguousCredentials(t *testing.T) {
	d := schema.TestResourceDataRaw(t, Provider().Schema, map[string]interface{}{
		"api_key":       "k",
		"client_id":     "id",
		"client_secret": "s",
	})
	_, err := providerConfigure(d)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be combined")
}

func TestProviderConfigureRequiresACredential(t *testing.T) {
	t.Setenv("JUMPCLOUD_API_KEY", "")
	t.Setenv("JUMPCLOUD_CLIENT_ID", "")
	t.Setenv("JUMPCLOUD_CLIENT_SECRET", "")
	d := schema.TestResourceDataRaw(t, Provider().Schema, map[string]interface{}{})
	_, err := providerConfigure(d)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no credentials configured")
}
