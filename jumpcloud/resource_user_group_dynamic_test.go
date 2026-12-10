package jumpcloud

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireQueryDSL wraps a fake so every group request is checked for the v2
// query DSL header: a write carrying a v2-shaped rule must have it, and every
// other request -- reads, static groups, a legacy v1 rule -- must go out
// without it, exactly as before dynamic membership was supported.
func requireQueryDSL(t *testing.T, inner *httptest.Server) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Members go through the SDK client, which has no rule in its payloads.
		if !strings.HasSuffix(r.URL.Path, "/members") {
			want := ""
			if r.Method == http.MethodPost || r.Method == http.MethodPatch {
				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var body map[string]interface{}
				require.NoError(t, json.Unmarshal(raw, &body))
				if isV2MemberQuery(body["memberQuery"]) {
					want = "v2"
				}
			}
			assert.Equal(t, want, r.Header.Get("x-query-dsl"), "%s %s: x-query-dsl", r.Method, r.URL.Path)
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
}

func dynamicGroupConfig(match string) map[string]interface{} {
	return map[string]interface{}{
		"name":              "eng",
		"membership_method": "DYNAMIC_AUTOMATED",
		"member_query": []interface{}{map[string]interface{}{
			"match": match,
			"filter": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Engineering"},
				map[string]interface{}{"field": "user.user_location", "operation": "equals", "value": "London"},
			},
		}},
		"member_query_exemptions": []interface{}{"user-1"},
	}
}

func TestResourceUserGroupCreateDynamic(t *testing.T) {
	leaves := []interface{}{
		map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Engineering"},
		map[string]interface{}{"field": "user.user_location", "operation": "equals", "value": "London"},
	}
	cases := map[string][]interface{}{
		"all": leaves,
		"any": {map[string]interface{}{"operation": "or", "filters": leaves}},
	}
	for match, wantFilters := range cases {
		t.Run(match, func(t *testing.T) {
			var got map[string]interface{}
			inner := userGroupTestServer(t, nil, &got)
			defer inner.Close()
			server := requireQueryDSL(t, inner)
			defer server.Close()

			d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, dynamicGroupConfig(match))
			require.NoError(t, resourceUserGroupCreate(d, userGroupTestConfig(server.URL)))

			assert.Equal(t, "DYNAMIC_AUTOMATED", got["membershipMethod"])
			assert.Equal(t, map[string]interface{}{"filters": wantFilters}, got["memberQuery"])
			assert.Equal(t, []interface{}{map[string]interface{}{"id": "user-1", "type": "user"}}, got["memberQueryExemptions"])

			assert.Equal(t, "DYNAMIC_AUTOMATED", d.Get("membership_method"))
			assert.Equal(t, match, d.Get("member_query.0.match"))
			assert.Equal(t, 2, len(d.Get("member_query.0.filter").([]interface{})))
		})
	}
}

// An update that doesn't configure the dynamic fields must send the server's
// rule back untouched, since PATCH clears whatever the request omits.
func TestResourceUserGroupUpdatePreservesConsoleRule(t *testing.T) {
	rule := map[string]interface{}{
		"filters": []interface{}{
			map[string]interface{}{"operation": "or", "filters": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
			}},
		},
	}
	var got map[string]interface{}
	inner := userGroupTestServer(t, map[string]interface{}{
		"id":                    "g1",
		"name":                  "old",
		"membershipMethod":      "DYNAMIC_AUTOMATED",
		"memberQuery":           rule,
		"attributes":            map[string]interface{}{},
		"memberQueryErrorFlags": []interface{}{},
	}, &got)
	defer inner.Close()
	server := requireQueryDSL(t, inner)
	defer server.Close()

	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{"name": "new"})
	d.SetId("g1")
	require.NoError(t, resourceUserGroupUpdate(d, userGroupTestConfig(server.URL)))

	assert.Equal(t, "DYNAMIC_AUTOMATED", got["membershipMethod"])
	assert.Equal(t, rule, got["memberQuery"])
	assert.NotContains(t, got, "memberQueryErrorFlags")
}

func TestFlattenMemberQuery(t *testing.T) {
	leaf := func(opKey string) map[string]interface{} {
		return map[string]interface{}{"field": "user.email", opKey: "contains", "value": "@x.com"}
	}
	want := func(match string) []interface{} {
		return []interface{}{map[string]interface{}{
			"match": match,
			"filter": []interface{}{
				map[string]interface{}{"field": "user.email", "operation": "contains", "value": "@x.com"},
			},
		}}
	}

	cases := map[string]struct {
		in      map[string]interface{}
		want    []interface{}
		wantErr bool
	}{
		"nil":                             {in: nil},
		"v2 and":                          {in: map[string]interface{}{"filters": []interface{}{leaf("operation")}}, want: want("all")},
		"v1 and":                          {in: map[string]interface{}{"queryType": "FilterQuery", "filters": []interface{}{leaf("operator")}}, want: want("all")},
		"OR group as JumpCloud stores it": {in: map[string]interface{}{"filters": []interface{}{map[string]interface{}{"operation": "OR", "filters": []interface{}{leaf("operation")}}}}, want: want("any")},
		"or group":                        {in: map[string]interface{}{"filters": []interface{}{map[string]interface{}{"operation": "or", "filters": []interface{}{leaf("operation")}}}}, want: want("any")},
		"or beside a leaf": {in: map[string]interface{}{"filters": []interface{}{
			leaf("operation"),
			map[string]interface{}{"operation": "or", "filters": []interface{}{leaf("operation")}},
		}}, wantErr: true},
		"nested group": {in: map[string]interface{}{"filters": []interface{}{map[string]interface{}{"operation": "and", "filters": []interface{}{leaf("operation")}}}}, wantErr: true},
		"list value":   {in: map[string]interface{}{"filters": []interface{}{map[string]interface{}{"field": "f", "operation": "in", "value": []interface{}{"a"}}}}, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := flattenMemberQuery(tc.in)
			if tc.wantErr {
				assert.ErrorIs(t, err, errUnsupportedMemberQuery)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestUserGroupCustomizeDiff(t *testing.T) {
	diff := func(cfg map[string]interface{}) error {
		_, err := resourceUserGroup().Diff(nil, terraform.NewResourceConfigRaw(cfg), nil)
		return err
	}

	t.Run("dynamic group with a rule is accepted", func(t *testing.T) {
		assert.NoError(t, diff(dynamicGroupConfig("all")))
	})
	t.Run("members on a dynamic group are rejected", func(t *testing.T) {
		cfg := dynamicGroupConfig("all")
		cfg["members"] = []interface{}{"a@x.com"}
		assert.ErrorContains(t, diff(cfg), "members can't be set on a dynamic group")
	})
	t.Run("a rule without a dynamic method is rejected", func(t *testing.T) {
		cfg := dynamicGroupConfig("all")
		cfg["membership_method"] = "STATIC"
		assert.ErrorContains(t, diff(cfg), "member_query requires membership_method")
	})
	t.Run("a dynamic method without a rule is rejected", func(t *testing.T) {
		cfg := dynamicGroupConfig("all")
		delete(cfg, "member_query")
		assert.ErrorContains(t, diff(cfg), "requires a member_query block")
	})
	// An omitted method and one set from an expression only known at apply look
	// the same at plan time, so the plan can't tell them apart: Create checks.
	t.Run("a rule with no method at all is left to Create", func(t *testing.T) {
		cfg := dynamicGroupConfig("all")
		delete(cfg, "membership_method")
		assert.NoError(t, diff(cfg))
	})
	t.Run("static groups still take members", func(t *testing.T) {
		assert.NoError(t, diff(map[string]interface{}{"name": "s", "members": []interface{}{"a@x.com"}}))
	})
}

// Dynamic lifecycle through real Terraform core: every step's follow-up plan
// must be empty, which catches a rule that reads back differently from how it
// was written (a perpetual diff).
func TestUserGroupDynamicLifecycle(t *testing.T) {
	f, srv := newUserGroupFakeServer(t)
	defer srv.Close()

	ruleBlock := func(match string) string {
		return fmt.Sprintf(`
  member_query {
    match = %q
    filter {
      field     = "user.user_department"
      operation = "equals"
      value     = "Engineering"
    }
    filter {
      field     = "user.user_location"
      operation = "equals"
      value     = "London"
    }
  }`, match)
	}
	rule := func(match string) string {
		return `membership_method = "DYNAMIC_AUTOMATED"` + ruleBlock(match)
	}
	wantRemote := func(fn func(g map[string]interface{}) error) resource.TestCheckFunc {
		return func(*terraform.State) error { return fn(f.only()) }
	}
	wantTopFilters := func(n int, orGroup bool) resource.TestCheckFunc {
		return wantRemote(func(g map[string]interface{}) error {
			q, _ := g["memberQuery"].(map[string]interface{})
			filters, _ := q["filters"].([]interface{})
			if orGroup {
				if len(filters) != 1 || !strings.EqualFold(fmt.Sprint(filters[0].(map[string]interface{})["operation"]), "or") {
					return fmt.Errorf("want a single or group, got %v", filters)
				}
				filters = filters[0].(map[string]interface{})["filters"].([]interface{})
			}
			if len(filters) != n {
				return fmt.Errorf("want %d filters, got %v", n, filters)
			}
			return nil
		})
	}

	resource.UnitTest(t, resource.TestCase{
		Providers: userGroupTestProviders(srv.URL),
		CheckDestroy: func(*terraform.State) error {
			if n := f.count(); n != 0 {
				return fmt.Errorf("%d group(s) left in JumpCloud after destroy", n)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: userGroupConfig("eng", rule("any")),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("jumpcloud_user_group.g", "membership_method", "DYNAMIC_AUTOMATED"),
					resource.TestCheckResourceAttr("jumpcloud_user_group.g", "member_query.0.match", "any"),
					wantTopFilters(2, true),
				),
			},
			{ // any -> all unwraps the or group
				Config: userGroupConfig("eng", rule("all")),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("jumpcloud_user_group.g", "member_query.0.match", "all"),
					wantTopFilters(2, false),
				),
			},
			{ // an out-of-band edit to the rule is planned away
				PreConfig: func() {
					f.edit(func(g map[string]interface{}) {
						g["memberQuery"] = map[string]interface{}{"filters": []interface{}{
							map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
						}}
					})
				},
				Config: userGroupConfig("eng", rule("all")),
				Check:  wantTopFilters(2, false),
			},
			{ // back to a static group: the rule is dropped, not left behind
				PreConfig: func() {
					f.edit(func(g map[string]interface{}) {
						g["memberQuery"] = map[string]interface{}{"filters": []interface{}{
							map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Engineering"},
						}}
					})
				},
				Config: userGroupConfig("eng", `membership_method = "STATIC"`),
				Check: wantRemote(func(g map[string]interface{}) error {
					if g["membershipMethod"] != "STATIC" {
						return fmt.Errorf("membershipMethod = %v", g["membershipMethod"])
					}
					if _, present := g["memberQuery"]; present {
						return fmt.Errorf("memberQuery should be gone, got %v", g["memberQuery"])
					}
					return nil
				}),
			},
			{
				Config:      userGroupConfig("eng", `membership_method = "STATIC"`+ruleBlock("all")),
				ExpectError: regexp.MustCompile(`member_query requires membership_method`),
			},
		},
	})
}

// A rule member_query can't hold -- built in the console's advanced builder, or
// stored in the legacy string form -- must not make Read fail: that would fail
// every plan that includes the group. Read leaves member_query empty instead,
// and keeps the method.
func TestResourceUserGroupReadToleratesUnsupportedRule(t *testing.T) {
	for name, rule := range map[string]map[string]interface{}{
		"advanced builder": {"filters": []interface{}{
			map[string]interface{}{"operation": "AND", "filters": []interface{}{
				map[string]interface{}{"operation": "OR", "filters": []interface{}{
					map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
				}},
			}},
		}},
		"legacy string form": {"queryType": "Filter", "filters": []interface{}{"state:$eq:ACTIVATED"}},
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]interface{}
			inner := userGroupTestServer(t, map[string]interface{}{
				"id":               "g1",
				"name":             "adv",
				"membershipMethod": "DYNAMIC_AUTOMATED",
				"memberQuery":      rule,
				"attributes":       map[string]interface{}{},
			}, &got)
			defer inner.Close()

			d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{"name": "adv"})
			d.SetId("g1")
			require.NoError(t, resourceUserGroupRead(d, userGroupTestConfig(inner.URL)))
			assert.Empty(t, d.Get("member_query"))
			assert.Equal(t, "DYNAMIC_AUTOMATED", d.Get("membership_method"))
			assert.Equal(t, "g1", d.Id())
		})
	}
}

// A member_query without a dynamic method is refused before anything is
// written, including when the method is only known at apply time.
func TestResourceUserGroupCreateRejectsRuleWithoutDynamicMethod(t *testing.T) {
	var got map[string]interface{}
	server := userGroupTestServer(t, nil, &got)
	defer server.Close()

	cfg := dynamicGroupConfig("all")
	delete(cfg, "membership_method")
	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, cfg)
	err := resourceUserGroupCreate(d, userGroupTestConfig(server.URL))
	require.ErrorContains(t, err, "member_query requires membership_method")
	assert.Nil(t, got, "nothing may be written")
	assert.Empty(t, d.Id())
}

func TestUserGroupWriteHeaders(t *testing.T) {
	base := map[string]string{"x-api-key": "k"}
	v2 := func(op string) map[string]interface{} {
		return map[string]interface{}{"filters": []interface{}{
			map[string]interface{}{"operation": op, "filters": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
			}},
		}}
	}

	for name, body := range map[string]map[string]interface{}{
		"static group":       {"name": "s"},
		"null rule":          {"name": "s", "memberQuery": nil},
		"empty rule":         {"name": "s", "memberQuery": map[string]interface{}{"filters": []interface{}{}}},
		"legacy string rule": {"name": "s", "memberQuery": map[string]interface{}{"queryType": "Filter", "filters": []interface{}{"state:$eq:ACTIVATED"}}},
		"v1 object rule":     {"name": "s", "memberQuery": map[string]interface{}{"queryType": "FilterQuery", "filters": []interface{}{map[string]interface{}{"field": "x", "operator": "$eq", "value": "y"}}}},
	} {
		t.Run(name+" goes out as before", func(t *testing.T) {
			h := userGroupWriteHeaders(base, body)
			assert.Equal(t, base, h)
			_, has := h["x-query-dsl"]
			assert.False(t, has)
		})
	}

	t.Run("v2 rule asks for v2, with group operations lower-cased", func(t *testing.T) {
		body := map[string]interface{}{"name": "d", "memberQuery": v2("OR")}
		h := userGroupWriteHeaders(base, body)
		assert.Equal(t, "v2", h["x-query-dsl"])
		assert.Equal(t, "k", h["x-api-key"])
		assert.Equal(t, v2("or"), body["memberQuery"])
		_, touched := base["x-query-dsl"]
		assert.False(t, touched, "the shared default headers must not change")
	})
}

// upperCaseGroupOperations mimics JumpCloud, which stores a rule's group
// operation upper-cased ("or" reads back as "OR") while leaf operations keep
// the case they were written in.
func upperCaseGroupOperations(g map[string]interface{}) {
	q, ok := g["memberQuery"].(map[string]interface{})
	if !ok {
		return
	}
	var walk func(filters []interface{})
	walk = func(filters []interface{}) {
		for _, f := range filters {
			fm, ok := f.(map[string]interface{})
			if !ok {
				continue
			}
			if inner, nested := fm["filters"].([]interface{}); nested {
				if op, ok := fm["operation"].(string); ok {
					fm["operation"] = strings.ToUpper(op)
				}
				walk(inner)
			}
		}
	}
	filters, _ := q["filters"].([]interface{})
	walk(filters)
}

// Groups created in the console long ago hold "field:$op:value" strings; Read
// must name that form rather than blame nesting or list values.
func TestFlattenMemberQueryLegacyStringForm(t *testing.T) {
	_, err := flattenMemberQuery(map[string]interface{}{
		"queryType": "Filter",
		"filters":   []interface{}{"state:$eq:ACTIVATED"},
	})
	assert.ErrorIs(t, err, errLegacyMemberQuery)
	assert.NotErrorIs(t, err, errUnsupportedMemberQuery)
	assert.Contains(t, err.Error(), "legacy")
}

// JumpCloud refuses a PATCH without a name, so an update that only touches the
// dynamic fields -- including a switch to STATIC -- must still send it.
func TestResourceUserGroupUpdateAlwaysSendsName(t *testing.T) {
	var got map[string]interface{}
	inner := userGroupTestServer(t, map[string]interface{}{
		"id":               "g1",
		"name":             "eng",
		"membershipMethod": "DYNAMIC_AUTOMATED",
		"memberQuery": map[string]interface{}{"filters": []interface{}{
			map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Engineering"},
		}},
		"attributes": map[string]interface{}{},
	}, &got)
	defer inner.Close()

	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{
		"name":              "eng",
		"membership_method": "STATIC",
	})
	d.SetId("g1")
	require.NoError(t, resourceUserGroupUpdate(d, userGroupTestConfig(inner.URL)))

	assert.Equal(t, "eng", got["name"], "PATCH must carry the name")
	assert.Equal(t, "STATIC", got["membershipMethod"])
}

// A group whose rule JumpCloud stored with an upper-case "OR" must read back
// as match = "any".
func TestResourceUserGroupReadUpperCaseOr(t *testing.T) {
	var got map[string]interface{}
	inner := userGroupTestServer(t, map[string]interface{}{
		"id":               "g1",
		"name":             "any",
		"membershipMethod": "DYNAMIC_AUTOMATED",
		"memberQuery": map[string]interface{}{"filters": []interface{}{
			map[string]interface{}{"operation": "OR", "filters": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
			}},
		}},
		"attributes": map[string]interface{}{},
	}, &got)
	defer inner.Close()

	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{"name": "any"})
	d.SetId("g1")
	require.NoError(t, resourceUserGroupRead(d, userGroupTestConfig(inner.URL)))
	assert.Equal(t, "any", d.Get("member_query.0.match"))
}

const missingQueryDSLMessage = `{"message":"Bad Request: memberQuery.queryType is required"}`

// v1RuleWithQueryDSLMessage is the fakes' answer to a v1 (queryType) rule sent
// with the v2 header. What JumpCloud does then hasn't been observed; refusing
// it is the cautious model, so the provider must never send that combination.
const v1RuleWithQueryDSLMessage = `{"message":"fake: v1 rule sent with x-query-dsl: v2"}`

// rejectMissingQueryDSL models JumpCloud on a group write: without
// `x-query-dsl: v2` the rule is validated against the v1 schema, which needs a
// queryType. It reports whether it refused the request.
func rejectMissingQueryDSL(w http.ResponseWriter, r *http.Request, body map[string]interface{}) bool {
	q, ok := body["memberQuery"].(map[string]interface{})
	if !ok {
		return false
	}
	_, hasType := q["queryType"]
	withHeader := r.Header.Get("x-query-dsl") == "v2"
	switch {
	case hasType && withHeader:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(v1RuleWithQueryDSLMessage))
		return true
	case !hasType && !withHeader:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(missingQueryDSLMessage))
		return true
	}
	return false
}

// The fakes refuse a rule written without the header, so any write path that
// forgets it fails the lifecycle and unit tests; this pins the fake itself.
func TestFakeRefusesRuleWithoutQueryDSL(t *testing.T) {
	var got map[string]interface{}
	server := userGroupTestServer(t, nil, &got)
	defer server.Close()

	rule := map[string]interface{}{"filters": []interface{}{
		map[string]interface{}{"operation": "or", "filters": []interface{}{
			map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
		}},
	}}
	body := map[string]interface{}{"name": "x", "memberQuery": rule}
	config := userGroupTestConfig(server.URL)

	_, err := jcWriteRaw(http.MethodPost, config.BasePath, config.DefaultHeader, "/usergroups", body)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "memberQuery.queryType is required")

	_, err = jcWriteRaw(http.MethodPost, config.BasePath, userGroupHeaders(config.DefaultHeader), "/usergroups", body)
	require.NoError(t, err)
}

// Every group write that carries a v2 rule -- create, a rule change, a rename
// that sends the stored rule back -- must carry the header; the switch to STATIC
// drops the rule. The fakes enforce the header whenever a rule is in the body.
func TestUserGroupWritesCarryQueryDSL(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		var got map[string]interface{}
		server := userGroupTestServer(t, nil, &got)
		defer server.Close()
		d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, dynamicGroupConfig("any"))
		require.NoError(t, resourceUserGroupCreate(d, userGroupTestConfig(server.URL)))
	})

	existing := func() map[string]interface{} {
		return map[string]interface{}{
			"id":               "g1",
			"name":             "eng",
			"membershipMethod": "DYNAMIC_AUTOMATED",
			"memberQuery": map[string]interface{}{"filters": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
			}},
			"attributes": map[string]interface{}{},
		}
	}
	for name, cfg := range map[string]map[string]interface{}{
		"change the rule":  dynamicGroupConfig("all"),
		"switch to STATIC": {"name": "eng", "membership_method": "STATIC"},
		"rename only":      {"name": "renamed"},
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]interface{}
			server := userGroupTestServer(t, existing(), &got)
			defer server.Close()
			d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, cfg)
			d.SetId("g1")
			require.NoError(t, resourceUserGroupUpdate(d, userGroupTestConfig(server.URL)))
		})
	}
}
