package jumpcloud

// Existing configurations must be unaffected by dynamic membership support.
// Groups managed by Terraform before this feature -- static ones, and ones an
// admin made dynamic in the console -- must refresh without error, plan no
// change, and keep their rule through an unrelated update.

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/terraform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// consoleRules are rules an admin can leave on a group in the console, in the
// shapes JumpCloud returns them.
func consoleRules() map[string]map[string]interface{} {
	return map[string]map[string]interface{}{
		// The console's All/Any builder, as stored: the group operation upper-cased.
		"v2 any": {"filters": []interface{}{
			map[string]interface{}{"operation": "OR", "filters": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Support"},
			}},
		}},
		"v2 all": {"filters": []interface{}{
			map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
		}},
		// The advanced builder: nesting member_query can't express.
		"advanced": {"filters": []interface{}{
			map[string]interface{}{"operation": "AND", "filters": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Sales"},
				map[string]interface{}{"operation": "OR", "filters": []interface{}{
					map[string]interface{}{"field": "user.user_location", "operation": "equals", "value": "London"},
					map[string]interface{}{"field": "user.user_location", "operation": "equals", "value": "Paris"},
				}},
			}},
		}},
		// Older console-built groups, as seen live.
		"legacy": {"queryType": "Filter", "filters": []interface{}{"state:$eq:ACTIVATED"}},
	}
}

// The state a provider without dynamic membership left behind: none of the new
// attributes. Refreshing it and planning the same config must be a no-op, and
// must not write anything.
func TestUserGroupUpgradeFromPreviousState(t *testing.T) {
	groups := map[string]map[string]interface{}{
		"static, no rule field": {"id": "g1", "name": "eng", "attributes": map[string]interface{}{}},
		"static, null rule": {"id": "g1", "name": "eng", "attributes": map[string]interface{}{},
			"membershipMethod": "STATIC", "memberQuery": nil, "memberQueryExemptions": []interface{}{}},
	}
	for name, rule := range consoleRules() {
		groups["console dynamic, "+name] = map[string]interface{}{
			"id": "g1", "name": "eng", "attributes": map[string]interface{}{},
			"membershipMethod": "DYNAMIC_AUTOMATED", "memberQuery": rule,
			"memberQueryExemptions": []interface{}{}, "memberSuggestionsNotify": false,
		}
	}

	for name, group := range groups {
		t.Run(name, func(t *testing.T) {
			var got map[string]interface{}
			inner := userGroupTestServer(t, group, &got)
			defer inner.Close()
			server := requireQueryDSL(t, inner)
			defer server.Close()
			meta := userGroupTestConfig(server.URL)

			previous := &terraform.InstanceState{ID: "g1", Attributes: map[string]string{
				"id": "g1", "name": "eng", "members.#": "0", "custom_attributes.%": "0",
			}}
			refreshed, err := resourceUserGroup().Refresh(previous, meta)
			require.NoError(t, err, "refresh must not fail")
			require.NotNil(t, refreshed, "the group must stay in state")

			diff, err := resourceUserGroup().Diff(refreshed, terraform.NewResourceConfigRaw(map[string]interface{}{"name": "eng"}), meta)
			require.NoError(t, err, "plan must not fail")
			if diff != nil && !diff.Empty() {
				t.Fatalf("plan must be empty, got %#v", diff.Attributes)
			}
			assert.Nil(t, got, "refresh and plan must not write")
		})
	}
}

// A group made dynamic in the console, managed by a config that doesn't set
// member_query: plans stay empty, an unrelated update (a rename) sends the rule
// back as stored, and setting member_query takes the rule over. Runs through
// real Terraform core against the stateful fake, which refuses a v2 rule
// without the x-query-dsl header and a v1 rule with it.
func TestUserGroupConsoleDynamicGroupLifecycle(t *testing.T) {
	for name, rule := range consoleRules() {
		t.Run(name, func(t *testing.T) {
			f, srv := newUserGroupFakeServer(t)
			defer srv.Close()

			wantRemote := func(method string, rule map[string]interface{}) resource.TestCheckFunc {
				return func(*terraform.State) error {
					g := f.only()
					if g["membershipMethod"] != method {
						return fmt.Errorf("membershipMethod = %v, want %s", g["membershipMethod"], method)
					}
					if fmt.Sprint(g["memberQuery"]) != fmt.Sprint(rule) {
						return fmt.Errorf("memberQuery = %v, want %v", g["memberQuery"], rule)
					}
					return nil
				}
			}
			managed := map[string]interface{}{"filters": []interface{}{
				map[string]interface{}{"field": "user.user_department", "operation": "equals", "value": "Engineering"},
			}}

			resource.UnitTest(t, resource.TestCase{
				Providers: userGroupTestProviders(srv.URL),
				CheckDestroy: func(*terraform.State) error {
					if n := f.count(); n != 0 {
						return fmt.Errorf("%d group(s) left in JumpCloud after destroy", n)
					}
					return nil
				},
				Steps: []resource.TestStep{
					{Config: userGroupConfig("eng", "")},
					{ // an admin makes the group dynamic in the console
						PreConfig: func() {
							f.edit(func(g map[string]interface{}) {
								g["membershipMethod"] = "DYNAMIC_AUTOMATED"
								g["memberQuery"] = deepCopyJSON(map[string]interface{}{"q": rule})["q"]
							})
						},
						Config:   userGroupConfig("eng", ""),
						PlanOnly: true,
					},
					{ // an unrelated update keeps the rule and the method
						Config: userGroupConfig("eng-renamed", ""),
						Check:  wantRemote("DYNAMIC_AUTOMATED", rule),
					},
					{ // stating the method alone still leaves the rule alone
						Config: userGroupConfig("eng-renamed", `membership_method = "DYNAMIC_AUTOMATED"`),
						Check:  wantRemote("DYNAMIC_AUTOMATED", rule),
					},
					{ // setting member_query takes the rule over
						Config: userGroupConfig("eng-renamed", `membership_method = "DYNAMIC_AUTOMATED"
  member_query {
    filter {
      field     = "user.user_department"
      operation = "equals"
      value     = "Engineering"
    }
  }`),
						Check: resource.ComposeTestCheckFunc(
							wantRemote("DYNAMIC_AUTOMATED", managed),
							resource.TestCheckResourceAttr("jumpcloud_user_group.g", "member_query.0.filter.0.value", "Engineering"),
						),
					},
					{ // removing the block leaves the managed rule in place
						Config: userGroupConfig("eng-renamed", `membership_method = "DYNAMIC_AUTOMATED"`),
						Check:  wantRemote("DYNAMIC_AUTOMATED", managed),
					},
					{ // STATIC is what drops the rule
						Config: userGroupConfig("eng-renamed", `membership_method = "STATIC"`),
						Check: func(*terraform.State) error {
							g := f.only()
							if g["membershipMethod"] != "STATIC" {
								return fmt.Errorf("membershipMethod = %v", g["membershipMethod"])
							}
							if _, present := g["memberQuery"]; present {
								return fmt.Errorf("memberQuery should be gone, got %v", g["memberQuery"])
							}
							return nil
						},
					},
				},
			})
		})
	}
}

// A console-dynamic group whose rule member_query can't hold can switch to
// STATIC: the rule was never in state, and the switch must still drop it.
func TestUserGroupConsoleDynamicGroupToStatic(t *testing.T) {
	f, srv := newUserGroupFakeServer(t)
	defer srv.Close()
	resource.UnitTest(t, resource.TestCase{
		Providers: userGroupTestProviders(srv.URL),
		Steps: []resource.TestStep{
			{Config: userGroupConfig("eng", "")},
			{
				PreConfig: func() {
					f.edit(func(g map[string]interface{}) {
						g["membershipMethod"] = "DYNAMIC_AUTOMATED"
						g["memberQuery"] = deepCopyJSON(map[string]interface{}{"q": consoleRules()["legacy"]})["q"]
					})
				},
				Config: userGroupConfig("eng", `membership_method = "STATIC"`),
				Check: func(*terraform.State) error {
					g := f.only()
					if g["membershipMethod"] != "STATIC" {
						return fmt.Errorf("membershipMethod = %v", g["membershipMethod"])
					}
					if _, present := g["memberQuery"]; present {
						return fmt.Errorf("memberQuery should be gone, got %v", g["memberQuery"])
					}
					return nil
				},
			},
		},
	})
}

// Turning a static group dynamic without a rule is refused at plan time: a
// dynamic group with no rule has nothing to decide its members.
func TestUserGroupBecomingDynamicNeedsRule(t *testing.T) {
	_, srv := newUserGroupFakeServer(t)
	defer srv.Close()
	resource.UnitTest(t, resource.TestCase{
		Providers: userGroupTestProviders(srv.URL),
		Steps: []resource.TestStep{
			{Config: userGroupConfig("eng", "")},
			{
				Config:      userGroupConfig("eng", `membership_method = "DYNAMIC_AUTOMATED"`),
				ExpectError: regexp.MustCompile(`requires a member_query block`),
			},
		},
	})
}
