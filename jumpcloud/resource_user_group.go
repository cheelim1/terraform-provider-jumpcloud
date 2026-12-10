package jumpcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	jcapiv2 "github.com/TheJumpCloud/jcapi-go/v2"
	"github.com/hashicorp/terraform-plugin-sdk/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/helper/validation"
	"log"
	"net/http"
	"slices"
)

func resourceUserGroup() *schema.Resource {
	return &schema.Resource{
		Create:        resourceUserGroupCreate,
		Read:          resourceUserGroupRead,
		Update:        resourceUserGroupUpdate,
		Delete:        resourceUserGroupDelete,
		CustomizeDiff: userGroupCustomizeDiff,
		Schema: map[string]*schema.Schema{
			"name": {
				Type:     schema.TypeString,
				Required: true,
			},
			"description": {
				Type:     schema.TypeString,
				Optional: true,
				Computed: true,
				Description: "A description of the group. Omit it to leave the group's " +
					"existing description unchanged. It can't be cleared by setting it to an " +
					"empty string.",
			},
			"attributes": {
				Type:     schema.TypeMap,
				Optional: true,
				Computed: true,
				ForceNew: true,
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"posix_groups": {
							Type: schema.TypeString,
							// PosixGroups cannot be edited after group creation.
							ForceNew: true,
							Optional: true,
						},
						// enable_samba has a more complicated lifecycle,
						// Commenting out for now as it is ignored in CRU by the JCAPI
						// From Jumpcloud UI:
						// Samba Authentication must be configured in the
						// JumpCloud LDAP Directory and LDAP sync must be enabled
						// on this group before Samba Authentication can be enabled.
						// "enable_samba": {
						// 	Type:     schema.TypeBool,
						// 	Optional: true,
						// },
					},
				},
			},
			"custom_attributes": {
				Type:     schema.TypeMap,
				Optional: true,
				Computed: true,
				Elem:     &schema.Schema{Type: schema.TypeString},
				Description: "String-valued custom attributes on the group, which members inherit " +
					"(e.g. for SSO attribute mappings). When set, this is authoritative over the " +
					"group's string-valued custom attributes; non-string ones set in the console " +
					"are left untouched. Omit it to leave the group's custom attributes unchanged, " +
					"or set it to an empty map (`{}`) to remove all of the string-valued ones. " +
					"JumpCloud's built-in attribute names (ldapGroups, posixGroups, radius, " +
					"sambaEnabled, sudo) can't be used as custom attribute names.",
				ValidateFunc: validateCustomAttributeKeys,
			},
			"membership_method": {
				Type:     schema.TypeString,
				Optional: true,
				Computed: true,
				ValidateFunc: validation.StringInSlice([]string{
					membershipMethodStatic, membershipMethodDynamicAuto, membershipMethodDynamicReview,
				}, false),
				Description: "How membership is decided: `STATIC` (managed by hand, the " +
					"default), `DYNAMIC_AUTOMATED` (JumpCloud applies `member_query` " +
					"automatically) or `DYNAMIC_REVIEW_REQUIRED` (JumpCloud turns changes " +
					"into suggestions an administrator must approve).",
			},
			"member_query": {
				Type:     schema.TypeList,
				Optional: true,
				// Computed so that omitting the block leaves the group's rule alone:
				// a group made dynamic in the console keeps its rule when the config
				// doesn't manage it. Switching to STATIC is what drops a rule.
				Computed: true,
				MaxItems: 1,
				Description: "The rule that decides a dynamic group's members. Requires a " +
					"dynamic `membership_method`. Omit it to leave the group's rule " +
					"unmanaged; set `membership_method = \"STATIC\"` to drop the rule.",
				Elem: &schema.Resource{
					Schema: map[string]*schema.Schema{
						"match": {
							Type:         schema.TypeString,
							Optional:     true,
							Default:      memberQueryMatchAll,
							ValidateFunc: validation.StringInSlice([]string{memberQueryMatchAll, memberQueryMatchAny}, false),
							Description: "`all` (the console's \"All\"): a user must satisfy every " +
								"`filter`. `any`: satisfying one is enough.",
						},
						"filter": {
							Type:     schema.TypeList,
							Required: true,
							MinItems: 1,
							Elem: &schema.Resource{
								Schema: map[string]*schema.Schema{
									"field": {
										Type:     schema.TypeString,
										Required: true,
										Description: "The user attribute, e.g. `user.user_department`, " +
											"`user.user_job_title` or `user.email`.",
									},
									"operation": {
										Type:         schema.TypeString,
										Required:     true,
										ValidateFunc: validation.StringInSlice(memberQueryOperators, false),
										Description:  "The comparison, e.g. `equals`, `not_equals`, `contains`, `starts_with`.",
									},
									"value": {
										Type:        schema.TypeString,
										Required:    true,
										Description: "The value to compare against. Case-sensitive.",
									},
								},
							},
						},
					},
				},
			},
			"member_query_exemptions": {
				Type:     schema.TypeSet,
				Optional: true,
				Computed: true,
				Elem:     &schema.Schema{Type: schema.TypeString},
				Description: "IDs of users to keep in (or out of) a dynamic group " +
					"regardless of `member_query`.",
			},
			"member_suggestions_notify": {
				Type:     schema.TypeBool,
				Optional: true,
				Computed: true,
				Description: "Whether JumpCloud emails administrators about membership " +
					"suggestions (`DYNAMIC_REVIEW_REQUIRED` groups).",
			},
			"members": {
				Type:             schema.TypeList,
				Optional:         true,
				Computed:         true,
				DiffSuppressFunc: EqualIgnoringOrder,
				Description: "This is a set of user emails associated with this group. " +
					"Can't be set on a dynamic group: its `member_query` decides.",
				Elem: &schema.Schema{
					Type: schema.TypeString,
				},
			},
		},
		Importer: &schema.ResourceImporter{
			State: schema.ImportStatePassthrough,
		},
	}
}

func resourceUserGroupCreate(d *schema.ResourceData, m interface{}) error {
	config := m.(*jcapiv2.Configuration)
	client := jcapiv2.NewAPIClient(config)

	// Raw request rather than the SDK: jcapi-go's UserGroupAttributes model has
	// no room for custom attributes, which live as plain keys on "attributes".
	attrs := map[string]interface{}{}
	// For Attributes.PosixGroups, only the first member of the slice
	// is considered by the JCAPI
	if attr, ok := expandAttributes(d.Get("attributes")); ok {
		attrs["posixGroups"] = attr.PosixGroups
	}
	applyCustomAttributes(attrs, nil, d.Get("custom_attributes").(map[string]interface{}))

	body := map[string]interface{}{
		"name":       d.Get("name").(string),
		"attributes": attrs,
	}
	if v, ok := d.GetOk("description"); ok {
		body["description"] = v.(string)
	}
	method := d.Get("membership_method").(string)
	query := expandMemberQuery(d.Get("member_query").([]interface{}))
	// Checked here as well as in CustomizeDiff, which can't check a method that
	// isn't known until apply.
	if err := checkMembershipConfig(method, query != nil, true); err != nil {
		return err
	}
	if method != "" {
		body["membershipMethod"] = method
	}
	if query != nil {
		body["memberQuery"] = query
	}
	if exemptions := d.Get("member_query_exemptions").(*schema.Set).List(); len(exemptions) > 0 {
		body["memberQueryExemptions"] = expandExemptions(exemptions)
	}
	if v, ok := d.GetOkExists("member_suggestions_notify"); ok {
		body["memberSuggestionsNotify"] = v.(bool)
	}
	group, err := jcWriteRaw(http.MethodPost, config.BasePath, userGroupWriteHeaders(config.DefaultHeader, body), "/usergroups", body)
	if err != nil {
		return fmt.Errorf("error creating user group %s: %s", body["name"], err)
	}

	id, _ := group["id"].(string)
	if id == "" {
		return fmt.Errorf("user group %s was created but no id was returned: %+v", body["name"], group)
	}
	d.SetId(id)

	// JumpCloud owns a dynamic group's membership; CustomizeDiff has already
	// rejected configured members, so there is nothing to add.
	if isDynamicMembershipMethod(method) {
		return resourceUserGroupRead(d, m)
	}

	memberIds, err := userEmailsToIDs(config, d.Get("members").([]interface{}))
	if err != nil {
		return err
	}

	for _, memberId := range memberIds {
		err := manageGroupMember(client, d, memberId, "add")
		if err != nil {
			return err
		}
	}
	return resourceUserGroupRead(d, m)
}

// resourceUserGroupRead uses a helper function that consumes the
// JC's HTTP API directly; the groups' attributes need to be kept in state
// as they are required for resourceUserGroupUpdate and the current
// implementation of the JC SDK doesn't support their retrieval
func resourceUserGroupRead(d *schema.ResourceData, m interface{}) error {
	config := m.(*jcapiv2.Configuration)

	group, ok, err := userGroupReadHelper(config, d.Id())
	if err != nil {
		return err
	}

	if !ok {
		// not found
		d.SetId("")
		return nil
	}

	// A successful GET of /usergroups/{id} is that group; don't let a response
	// that omits the id drop it from state.
	if group.ID != "" {
		d.SetId(group.ID)
	}
	if err := d.Set("name", group.Name); err != nil {
		return err
	}
	if err := d.Set("description", stringField(group.Raw, "description")); err != nil {
		return err
	}
	if err := d.Set("attributes", flattenAttributes(&group.Attributes)); err != nil {
		return err
	}
	if err := d.Set("custom_attributes", flattenCustomAttributes(group.RawAttributes)); err != nil {
		return err
	}

	if err := d.Set("membership_method", stringField(group.Raw, "membershipMethod")); err != nil {
		return err
	}
	memberQuery, err := flattenMemberQuery(mapField(group.Raw, "memberQuery"))
	if err != nil {
		// Not an error: a group whose rule member_query can't hold (built in the
		// console's advanced builder, or stored in the legacy string form) must
		// still be readable, or every plan that includes it would fail. Leaving
		// member_query empty means the rule is left alone unless the config sets
		// member_query, in which case the config's rule replaces it.
		log.Printf("[WARN] user group %s: %s; leaving member_query empty", d.Id(), err)
		memberQuery = nil
	}
	if err := d.Set("member_query", memberQuery); err != nil {
		return err
	}
	if err := d.Set("member_query_exemptions", flattenExemptions(group.Raw["memberQueryExemptions"])); err != nil {
		return err
	}
	notify, _ := group.Raw["memberSuggestionsNotify"].(bool)
	if err := d.Set("member_suggestions_notify", notify); err != nil {
		return err
	}

	client := jcapiv2.NewAPIClient(config)
	memberIDs, err := getUserGroupMemberIDs(client, d.Id())
	if err != nil {
		return err
	}
	memberEmails, err := userIDsToEmails(config, memberIDs)
	if err != nil {
		return err
	}
	if err := d.Set("members", memberEmails); err != nil {
		return err
	}

	return nil
}

// userGroupReadHelper fetches a group through the shared raw helpers, which
// send every configured default header, bound the request with a timeout, and
// return an error for any non-2xx response. Only a 404 means the group is gone
// (ok == false); every other failure -- auth, outage, malformed body -- is an
// error, so a failed refresh can't be mistaken for an empty or deleted group.
func userGroupReadHelper(config *jcapiv2.Configuration, id string) (ug *UserGroup,
	ok bool, err error) {

	// No x-query-dsl header: reads return the same object with or without it.
	raw, err := jcGetRaw(config.BasePath, config.DefaultHeader, "/usergroups/"+id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}

	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, false, err
	}
	ug = &UserGroup{}
	if err := json.Unmarshal(encoded, ug); err != nil {
		return nil, false, fmt.Errorf("error decoding user group %s: %w", id, err)
	}
	// The typed decode drops custom attributes, which jcapi-go's model doesn't
	// know about; keep the untyped attributes object too.
	ug.RawAttributes, _ = raw["attributes"].(map[string]interface{})
	ug.Raw = raw
	return ug, true, nil
}

func resourceUserGroupUpdate(d *schema.ResourceData, m interface{}) error {
	config := m.(*jcapiv2.Configuration)
	client := jcapiv2.NewAPIClient(config)

	// JumpCloud's PATCH /usergroups/{id} behaves like a PUT: confirmed live, it
	// clears any top-level field (e.g. email) or attributes key (e.g. a
	// custom attribute) the request omits. So start from the group's full
	// current state and change only the fields this resource manages.
	body, err := jcGetRaw(config.BasePath, config.DefaultHeader, "/usergroups/"+d.Id())
	if err != nil {
		return fmt.Errorf("error reading user group %s before update: %s", d.Id(), err)
	}
	for _, k := range []string{"id", "type", "organizationObjectId", "memberQueryErrorFlags", "suggestionCounts"} {
		delete(body, k)
	}

	body["name"] = d.Get("name").(string)
	if d.HasChange("description") {
		body["description"] = d.Get("description").(string)
	}

	attrs, ok := body["attributes"].(map[string]interface{})
	if !ok {
		attrs = map[string]interface{}{}
		body["attributes"] = attrs
	}
	// posix_groups is ForceNew, so it never changes here; whatever the server
	// has is carried over by the read-modify-write.
	oldCustom, newCustom := d.GetChange("custom_attributes")
	applyCustomAttributes(attrs, oldCustom.(map[string]interface{}), newCustom.(map[string]interface{}))

	// Only touch the dynamic fields the config changes, so a rule set in the
	// console survives an update that doesn't manage it. member_query is
	// Computed, so an omitted block is not a change.
	method := d.Get("membership_method").(string)
	dynamic := isDynamicMembershipMethod(method)
	query := expandMemberQuery(d.Get("member_query").([]interface{}))
	leavingDynamic := method == membershipMethodStatic && d.HasChange("membership_method")
	if leavingDynamic {
		// member_query is Computed, so the rule last read can still be here
		// although the config doesn't set it (a config setting a different rule
		// on a STATIC group was refused at plan time). The switch drops the rule.
		query = nil
	}
	oldMethod, _ := d.GetChange("membership_method")
	if err := checkMembershipConfig(method, query != nil, !isDynamicMembershipMethod(oldMethod.(string))); err != nil {
		return err
	}
	if d.HasChange("membership_method") && method != "" {
		body["membershipMethod"] = method
	}
	switch {
	case leavingDynamic:
		// Leaving dynamic membership: drop the rule rather than leave it behind.
		delete(body, "memberQuery")
	case d.HasChange("member_query") && query != nil:
		body["memberQuery"] = query
	}
	if d.HasChange("member_query_exemptions") {
		body["memberQueryExemptions"] = expandExemptions(d.Get("member_query_exemptions").(*schema.Set).List())
	}
	if d.HasChange("member_suggestions_notify") {
		body["memberSuggestionsNotify"] = d.Get("member_suggestions_notify").(bool)
	}

	if _, err := jcWriteRaw(http.MethodPatch, config.BasePath, userGroupWriteHeaders(config.DefaultHeader, body), "/usergroups/"+d.Id(), body); err != nil {
		return fmt.Errorf("error updating user group %s: %s", d.Id(), err)
	}

	if dynamic {
		return resourceUserGroupRead(d, m)
	}

	oldMemberIDs, err := getUserGroupMemberIDs(client, d.Id())
	if err != nil {
		return err
	}

	newMemberIDs, err := userEmailsToIDs(config, d.Get("members").([]interface{}))
	if err != nil {
		return err
	}

	//add any new users
	for _, newMemberID := range newMemberIDs {
		if !slices.Contains(oldMemberIDs, newMemberID) {
			err := manageGroupMember(client, d, newMemberID, "add")
			if err != nil {
				return err
			}
		}
	}

	//remove any old users
	for _, oldMemberID := range oldMemberIDs {
		if !slices.Contains(newMemberIDs, oldMemberID) {
			err := manageGroupMember(client, d, oldMemberID, "remove")
			if err != nil {
				return err
			}
		}
	}

	return resourceUserGroupRead(d, m)
}

func resourceUserGroupDelete(d *schema.ResourceData, m interface{}) error {
	config := m.(*jcapiv2.Configuration)
	client := jcapiv2.NewAPIClient(config)

	res, err := client.UserGroupsApi.GroupsUserDelete(context.TODO(),
		d.Id(), "", headerAccept, nil)
	// A group that's already gone (e.g. deleted in the console) is the desired
	// end state, so don't fail destroy -- or block it forever -- over a 404.
	if err != nil && !isNotFound(res, err) {
		// TODO: sort out error essentials
		return fmt.Errorf("error deleting user group:%s; response = %+v", err, res)
	}
	d.SetId("")
	return nil
}

// userGroupCustomizeDiff rejects configurations JumpCloud can't honour: a rule
// without a dynamic method does nothing, a dynamic method without a rule has
// nothing to apply, and members on a dynamic group would be undone by the rule
// on its next evaluation.
func userGroupCustomizeDiff(d *schema.ResourceDiff, _ interface{}) error {
	// A method that isn't known yet (omitted on create, or an expression only
	// known at apply) is checked by Create and Update instead.
	if !d.NewValueKnown("membership_method") {
		return nil
	}
	method := d.Get("membership_method").(string)
	dynamic := isDynamicMembershipMethod(method)
	hasQuery := len(d.Get("member_query").([]interface{})) > 0

	// member_query is Computed, so a block the config doesn't set still holds the
	// rule last read. When the group leaves dynamic membership and the config
	// doesn't change the rule, plan the rule's removal, which Update carries out.
	if method == membershipMethodStatic && hasQuery && d.HasChange("membership_method") && !d.HasChange("member_query") {
		if err := d.SetNew("member_query", []interface{}{}); err != nil {
			return err
		}
		hasQuery = false
	}

	oldMethod, _ := d.GetChange("membership_method")
	if err := checkMembershipConfig(method, hasQuery, !isDynamicMembershipMethod(oldMethod.(string))); err != nil {
		return err
	}
	if dynamic && d.HasChange("members") {
		return fmt.Errorf("members can't be set on a dynamic group (membership_method = %s): "+
			"its member_query decides who belongs; use member_query_exemptions to pin individual users", method)
	}
	return nil
}

// checkMembershipConfig rejects a rule without a dynamic method, and a group
// becoming dynamic without a rule. A group that is already dynamic, including
// one whose rule member_query can't hold, is left alone: its rule may be
// managed in the console.
func checkMembershipConfig(method string, hasQuery, becomingDynamic bool) error {
	dynamic := isDynamicMembershipMethod(method)
	if hasQuery && !dynamic {
		return fmt.Errorf("member_query requires membership_method to be %s or %s",
			membershipMethodDynamicAuto, membershipMethodDynamicReview)
	}
	if dynamic && !hasQuery && becomingDynamic {
		return fmt.Errorf("membership_method = %s requires a member_query block: "+
			"a dynamic group with no rule has nothing to decide its members", method)
	}
	return nil
}

func stringField(m map[string]interface{}, key string) string {
	s, _ := m[key].(string)
	return s
}

func mapField(m map[string]interface{}, key string) map[string]interface{} {
	v, _ := m[key].(map[string]interface{})
	return v
}
