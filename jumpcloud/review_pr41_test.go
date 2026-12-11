package jumpcloud

// Review probes for service-account authentication (PR #41), run through
// Terraform core: credentials from environment variables, a full resource
// lifecycle authenticated only by Bearer token, parallel requests across token
// expiry, and API-key mode left exactly as it was.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	jcapiv1 "github.com/TheJumpCloud/jcapi-go/v1"
	jcapiv2 "github.com/TheJumpCloud/jcapi-go/v2"
	"github.com/hashicorp/terraform-plugin-sdk/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// authCheck wraps a fake API and records, per request, whether it was
// authenticated the way the test expects.
type authCheck struct {
	mu       sync.Mutex
	requests int
	bad      []string
}

func (a *authCheck) wrap(t *testing.T, wantBearer bool, inner http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.requests++
		authz := r.Header.Get("Authorization")
		key, hasKey := r.Header["X-Api-Key"]
		switch {
		case wantBearer && !strings.HasPrefix(authz, "Bearer token-"):
			a.bad = append(a.bad, fmt.Sprintf("%s %s: Authorization=%q", r.Method, r.URL.Path, authz))
		case wantBearer && hasKey:
			a.bad = append(a.bad, fmt.Sprintf("%s %s: sent x-api-key %v", r.Method, r.URL.Path, key))
		case !wantBearer && authz != "":
			a.bad = append(a.bad, fmt.Sprintf("%s %s: unexpected Authorization=%q", r.Method, r.URL.Path, authz))
		case !wantBearer && r.Header.Get("x-api-key") != "k":
			a.bad = append(a.bad, fmt.Sprintf("%s %s: x-api-key=%q", r.Method, r.URL.Path, r.Header.Get("x-api-key")))
		}
		a.mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
}

func (a *authCheck) verify(t *testing.T) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	assert.Positive(t, a.requests, "the fake API was never called")
	assert.Empty(t, a.bad, "requests not authenticated as expected")
}

// providerWithTokenURL is the real provider with the real configure logic
// (resolved values, validate, Client), except that the token endpoint and the
// API base path point at fakes.
func providerWithTokenURL(tokenURL, apiURL string) map[string]terraform.ResourceProvider {
	p := Provider()
	p.ConfigureFunc = func(d *schema.ResourceData) (interface{}, error) {
		c := Config{
			APIKey:       d.Get("api_key").(string),
			ClientID:     d.Get("client_id").(string),
			ClientSecret: d.Get("client_secret").(string),
			OrgID:        d.Get("org_id").(string),
			TokenURL:     tokenURL,
		}
		if err := c.validate(); err != nil {
			return nil, err
		}
		meta, err := c.Client()
		if err != nil {
			return nil, err
		}
		config := meta.(*jcapiv2.Configuration)
		config.BasePath = apiURL
		return config, nil
	}
	return map[string]terraform.ResourceProvider{"jumpcloud": p}
}

const saGroupConfig = `
provider "jumpcloud" {
  %s
}
resource "jumpcloud_user_group" "g" {
  name = "%s"
}
`

func clearCredentialEnv(t *testing.T) {
	t.Setenv("JUMPCLOUD_API_KEY", "")
	t.Setenv("JUMPCLOUD_CLIENT_ID", "")
	t.Setenv("JUMPCLOUD_CLIENT_SECRET", "")
	t.Setenv("JUMPCLOUD_ORG_ID", "")
}

// A service account configured only through environment variables -- the
// documented way -- must pass Terraform's provider validation (which applies
// the env defaults first) and drive a whole lifecycle with Bearer tokens only.
func TestReviewServiceAccountFromEnvThroughTerraformCore(t *testing.T) {
	clearCredentialEnv(t)
	t.Setenv("JUMPCLOUD_CLIENT_ID", testClientID)
	t.Setenv("JUMPCLOUD_CLIENT_SECRET", testClientSecret)
	tokens := newFakeTokenServer(t, 3600)
	f := newFakeUserGroups()
	var check authCheck
	api := check.wrap(t, true, f)
	defer api.Close()

	resource.UnitTest(t, resource.TestCase{
		Providers: providerWithTokenURL(tokens.URL, api.URL),
		CheckDestroy: func(*terraform.State) error {
			if n := f.count(); n != 0 {
				return fmt.Errorf("%d group(s) left after destroy", n)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: fmt.Sprintf(saGroupConfig, "", "eng")},
			{Config: fmt.Sprintf(saGroupConfig, "", "eng-renamed")},
			{ResourceName: "jumpcloud_user_group.g", ImportState: true,
				Config: fmt.Sprintf(saGroupConfig, "", "eng-renamed")},
		},
	})
	check.verify(t)
}

// Client ID in the configuration, secret from the environment: a common way to
// keep only the secret out of code.
func TestReviewServiceAccountSplitConfigAndEnv(t *testing.T) {
	clearCredentialEnv(t)
	t.Setenv("JUMPCLOUD_CLIENT_SECRET", testClientSecret)
	tokens := newFakeTokenServer(t, 3600)
	f := newFakeUserGroups()
	var check authCheck
	api := check.wrap(t, true, f)
	defer api.Close()

	resource.UnitTest(t, resource.TestCase{
		Providers: providerWithTokenURL(tokens.URL, api.URL),
		Steps: []resource.TestStep{
			{Config: fmt.Sprintf(saGroupConfig, `client_id = "`+testClientID+`"`, "eng")},
		},
	})
	check.verify(t)
}

// Today's usage -- API key from the environment or the config -- must still
// work through Terraform core, sending x-api-key and no Authorization header.
func TestReviewAPIKeyThroughTerraformCore(t *testing.T) {
	for name, providerBody := range map[string]string{
		"from env":    "",
		"from config": `api_key = "k"`,
	} {
		t.Run(name, func(t *testing.T) {
			clearCredentialEnv(t)
			if providerBody == "" {
				t.Setenv("JUMPCLOUD_API_KEY", "k")
			}
			tokens := newFakeTokenServer(t, 3600)
			f := newFakeUserGroups()
			var check authCheck
			api := check.wrap(t, false, f)
			defer api.Close()

			resource.UnitTest(t, resource.TestCase{
				Providers: providerWithTokenURL(tokens.URL, api.URL),
				Steps: []resource.TestStep{
					{Config: fmt.Sprintf(saGroupConfig, providerBody, "eng")},
					{Config: fmt.Sprintf(saGroupConfig, providerBody, "eng-renamed")},
				},
			})
			check.verify(t)
			assert.Zero(t, tokens.tokenRequests(), "API-key mode must never call the token endpoint")
		})
	}
}

// Bad combinations, including ones that come only from environment variables,
// are refused before anything reaches JumpCloud.
func TestReviewInvalidCredentialCombinationsThroughTerraformCore(t *testing.T) {
	cases := map[string]struct {
		env          map[string]string
		providerBody string
		want         string
	}{
		"key and service account, both from env": {
			env:  map[string]string{"JUMPCLOUD_API_KEY": "k", "JUMPCLOUD_CLIENT_ID": "id", "JUMPCLOUD_CLIENT_SECRET": "s"},
			want: `conflicts with|cannot be combined`,
		},
		"key in config, service account in env": {
			env:          map[string]string{"JUMPCLOUD_CLIENT_ID": "id", "JUMPCLOUD_CLIENT_SECRET": "s"},
			providerBody: `api_key = "k"`,
			want:         `conflicts with|cannot be combined`,
		},
		"client id only, from env": {
			env:  map[string]string{"JUMPCLOUD_CLIENT_ID": "id"},
			want: `must be specified|must be set together`,
		},
		// "nothing at all" is covered by TestProviderConfigureRequiresACredential:
		// through core, the harness's final destroy configures the provider again
		// and gets the same (correct) error.
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			clearCredentialEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			tokens := newFakeTokenServer(t, 3600)
			var check authCheck
			api := check.wrap(t, false, newFakeUserGroups())
			defer api.Close()

			resource.UnitTest(t, resource.TestCase{
				Providers: providerWithTokenURL(tokens.URL, api.URL),
				Steps: []resource.TestStep{{
					Config:      fmt.Sprintf(saGroupConfig, tc.providerBody, "eng"),
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
			check.mu.Lock()
			assert.Zero(t, check.requests, "nothing may reach JumpCloud")
			check.mu.Unlock()
			assert.Zero(t, tokens.tokenRequests(), "no token may be requested")
		})
	}
}

// Terraform runs resources in parallel. Many concurrent requests, across token
// expiry, through both SDKs and the raw helpers, must each carry a valid token.
// Run with -race.
func TestReviewServiceAccountParallelAcrossExpiry(t *testing.T) {
	tokens := newFakeTokenServer(t, 1) // every token is already inside oauth2's expiry margin
	api := newRecordingAPIServer(t)
	config := serviceAccountConfig(tokens, api, "org-1")
	configv1 := convertV2toV1Config(config)

	var wg sync.WaitGroup
	errs := make(chan error, 300)
	for i := 0; i < 100; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, err := jcGetRaw(rawClientV2(config), "/usergroups/g1")
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, _, err := jcapiv2.NewAPIClient(config).UserGroupsApi.GroupsUserGet(context.Background(), "g1", "application/json", "application/json", nil)
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, _, err := jcapiv1.NewAPIClient(configv1).SystemusersApi.SystemusersGet(context.Background(), "u1", "application/json", "application/json", nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	seen := api.headers()
	require.Len(t, seen, 300)
	for i, h := range seen {
		require.True(t, strings.HasPrefix(h.Get("Authorization"), "Bearer token-"), "request %d: %q", i, h.Get("Authorization"))
		_, hasKey := h["X-Api-Key"]
		require.False(t, hasKey, "request %d sent x-api-key", i)
		require.Equal(t, "org-1", h.Get("x-org-id"), "request %d", i)
	}
}

// In API-key mode the raw helpers must use resty's own transport, exactly as
// before the refactor, and every route must send the key and no Bearer token.
func TestReviewAPIKeyModeEveryRoute(t *testing.T) {
	api := newRecordingAPIServer(t)
	meta, err := (&Config{APIKey: "k", OrgID: "org-1"}).Client()
	require.NoError(t, err)
	config := meta.(*jcapiv2.Configuration)
	config.BasePath = api.URL + "/v2"
	configv1 := convertV2toV1Config(config)

	assert.Nil(t, rawClientV2(config).Transport, "raw helpers must keep resty's default transport")
	assert.Nil(t, rawClientV1(configv1).Transport, "raw helpers must keep resty's default transport")
	assert.Same(t, http.DefaultClient, config.HTTPClient)
	assert.Same(t, http.DefaultClient, configv1.HTTPClient)

	_, _, err = jcapiv2.NewAPIClient(config).UserGroupsApi.GroupsUserGet(context.Background(), "g1", "application/json", "application/json", nil)
	require.NoError(t, err)
	_, _, err = jcapiv1.NewAPIClient(configv1).SystemusersApi.SystemusersGet(context.Background(), "u1", "application/json", "application/json", nil)
	require.NoError(t, err)
	_, err = jcGetRaw(rawClientV2(config), "/usergroups/g1")
	require.NoError(t, err)
	_, err = jcWriteRaw(http.MethodPut, rawClientV1(configv1), "/systemusers/u1", map[string]interface{}{"x": 1})
	require.NoError(t, err)
	_, err = ApplicationGetRaw(rawClientV1(configv1), "app1")
	require.NoError(t, err)
	_, err = OrganizationGetRaw(rawClientV1(configv1), "org-1")
	require.NoError(t, err)
	_, err = GetApplicationMetadataXml(rawClientV1(configv1), "org-1", "app1")
	require.NoError(t, err)

	seen := api.headers()
	require.Len(t, seen, 7)
	for i, h := range seen {
		assert.Equal(t, "k", h.Get("x-api-key"), "request %d", i)
		assert.Empty(t, h.Get("Authorization"), "request %d", i)
	}
	// x-org-id: on everything except the organization endpoint and the
	// metadata URL, which carry the org in the path -- as before the refactor.
	for i, want := range []string{"org-1", "org-1", "org-1", "org-1", "org-1", "", ""} {
		assert.Equal(t, want, seen[i].Get("x-org-id"), "request %d x-org-id", i)
	}
}
