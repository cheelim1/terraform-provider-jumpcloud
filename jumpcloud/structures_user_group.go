package jumpcloud

// see https://www.terraform.io/docs/extend/writing-custom-providers.html#implementing-a-more-complex-read

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	jcapiv2 "github.com/TheJumpCloud/jcapi-go/v2"
)

func flattenAttributes(attr *jcapiv2.UserGroupAttributes) map[string]interface{} {
	return map[string]interface{}{
		"posix_groups": flattenPosixGroups(attr.PosixGroups),
		// "enable_samba": fmt.Sprintf("%t", attr.SambaEnabled),
	}
}

func flattenPosixGroups(pg []jcapiv2.UserGroupAttributesPosixGroups) string {
	out := []string{}
	for _, v := range pg {
		out = append(out, fmt.Sprintf("%d:%s", v.Id, v.Name))
	}
	return strings.Join(out, ",")
}

func expandAttributes(attr interface{}) (out *jcapiv2.UserGroupAttributes, ok bool) {
	if attr == nil {
		return
	}
	mapAttr, ok := attr.(map[string]interface{})
	if !ok {
		return
	}

	// var enableSamba bool
	// sambaStr, ok := mapAttr["enable_samba"].(string)
	// if ok {
	// 	enableSamba, _ = strconv.ParseBool(sambaStr)
	// }

	// TODO: empty string? nil?
	posixStr, ok := mapAttr["posix_groups"].(string)
	if !ok {
		return
	}

	groups := strings.Split(posixStr, ",")
	posixGroups := []jcapiv2.UserGroupAttributesPosixGroups{}
	for _, v := range groups {
		g := strings.Split(v, ":")
		if len(g) != 2 {
			return
		}
		id, err := strconv.ParseInt(g[0], 10, 32)
		if err != nil {
			continue
		}
		posixGroups = append(posixGroups,
			jcapiv2.UserGroupAttributesPosixGroups{
				Id: int32(id), Name: g[1],
			})
	}

	if len(posixGroups) == 0 {
		return
	}

	return &jcapiv2.UserGroupAttributes{
		PosixGroups: posixGroups,
		// SambaEnabled: enableSamba,
	}, true
}

// systemGroupAttributes are the keys of a user group's "attributes" object that
// JumpCloud itself defines. Every other key is a custom attribute.
var systemGroupAttributes = map[string]bool{
	"ldapGroups":   true,
	"posixGroups":  true,
	"sudo":         true,
	"radius":       true,
	"sambaEnabled": true,
}

// validateCustomAttributeKeys rejects custom attribute names that can't work:
// the group's built-in attribute keys, which JumpCloud owns (applyCustomAttributes
// never writes them and flattenCustomAttributes never reads them, so accepting
// one would apply "successfully" and then plan the same change forever), and
// empty names.
func validateCustomAttributeKeys(v interface{}, k string) (warnings []string, errs []error) {
	attrs, ok := v.(map[string]interface{})
	if !ok {
		return
	}
	keys := make([]string, 0, len(attrs))
	for name := range attrs {
		keys = append(keys, name)
	}
	sort.Strings(keys)

	builtin := make([]string, 0, len(systemGroupAttributes))
	for name := range systemGroupAttributes {
		builtin = append(builtin, name)
	}
	sort.Strings(builtin)

	for _, name := range keys {
		switch {
		case name == "":
			errs = append(errs, fmt.Errorf("%s: custom attribute names must not be empty", k))
		case systemGroupAttributes[name]:
			errs = append(errs, fmt.Errorf("%s: %q is a built-in group attribute that JumpCloud manages itself, "+
				"so it can't be set as a custom attribute (built-in attributes: %s)",
				k, name, strings.Join(builtin, ", ")))
		}
	}
	return
}

// flattenCustomAttributes returns a group's string-valued custom attributes.
// Non-string ones (the console also allows number, boolean and JSON) can't be
// represented in a map of strings, so they're left out -- and, because
// applyCustomAttributes only touches keys it's told about, left alone.
func flattenCustomAttributes(attrs map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range attrs {
		if systemGroupAttributes[k] {
			continue
		}
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// applyCustomAttributes edits attrs (a group's raw "attributes" object) in
// place: keys in oldCustom but not newCustom are removed, and every key in
// newCustom is set. System attributes are never touched.
func applyCustomAttributes(attrs, oldCustom, newCustom map[string]interface{}) {
	for k := range oldCustom {
		if _, keep := newCustom[k]; !keep && !systemGroupAttributes[k] {
			delete(attrs, k)
		}
	}
	for k, v := range newCustom {
		if !systemGroupAttributes[k] {
			attrs[k] = v
		}
	}
}

const (
	membershipMethodStatic        = "STATIC"
	membershipMethodDynamicAuto   = "DYNAMIC_AUTOMATED"
	membershipMethodDynamicReview = "DYNAMIC_REVIEW_REQUIRED"
	memberQueryMatchAll           = "all"
	memberQueryMatchAny           = "any"
	userGroupQueryDSLHeader       = "x-query-dsl"
	userGroupQueryDSLVersion      = "v2"
	memberQueryExemptionTypeUser  = "user"
	memberQueryGroupOperationOr   = "or"
)

// memberQueryOperators are the leaf operators JumpCloud documents for dynamic
// group rules. "and"/"or" are left out: the `match` argument expresses them.
var memberQueryOperators = []string{
	"equals", "not_equals", "equals_case_sensitive",
	"contains", "not_contains",
	"starts_with", "ends_with", "not_starts_with", "not_ends_with",
	"is_empty", "is_null",
	"greater_than", "less_than", "greater_than_or_equals", "less_than_or_equals",
}

func isDynamicMembershipMethod(m string) bool {
	return m == membershipMethodDynamicAuto || m == membershipMethodDynamicReview
}

// userGroupHeaders returns a copy of the default headers asking JumpCloud for
// the v2 query DSL, whose rules use "operation" and nested and/or groups.
// Writes need it: without it the API validates memberQuery against the v1
// schema and rejects a v2 rule with "memberQuery.queryType is required".
// Reads return the same object either way.
func userGroupHeaders(base map[string]string) map[string]string {
	h := make(map[string]string, len(base)+1)
	for k, v := range base {
		h[k] = v
	}
	h[userGroupQueryDSLHeader] = userGroupQueryDSLVersion
	return h
}

// userGroupWriteHeaders returns the headers for a group write. The v2 query
// DSL header is added only when the body carries a rule in the v2 shape. Any
// other write -- a static group, or a group whose rule is in the legacy v1 form
// -- goes out exactly as before dynamic membership was supported, so the v1 rule
// isn't validated against the v2 schema.
func userGroupWriteHeaders(base map[string]string, body map[string]interface{}) map[string]string {
	if !isV2MemberQuery(body["memberQuery"]) {
		return base
	}
	lowerCaseGroupOperations(body["memberQuery"].(map[string]interface{})["filters"].([]interface{}))
	return userGroupHeaders(base)
}

// isV2MemberQuery reports whether q is a rule in the v2 shape: no v1
// queryType, and at least one filter, every one of them an object.
func isV2MemberQuery(q interface{}) bool {
	m, ok := q.(map[string]interface{})
	if !ok {
		return false
	}
	if _, v1 := m["queryType"]; v1 {
		return false
	}
	filters, _ := m["filters"].([]interface{})
	if len(filters) == 0 {
		return false
	}
	for _, f := range filters {
		if _, ok := f.(map[string]interface{}); !ok {
			return false
		}
	}
	return true
}

// lowerCaseGroupOperations rewrites and/or group operations in lower case.
// JumpCloud stores them upper-cased ("OR"), but only the lower-case form has
// been seen accepted on a write, and a rule read back is re-sent on every
// update.
func lowerCaseGroupOperations(filters []interface{}) {
	for _, f := range filters {
		fm, ok := f.(map[string]interface{})
		if !ok {
			continue
		}
		inner, nested := fm["filters"].([]interface{})
		if !nested {
			continue
		}
		if op, ok := fm["operation"].(string); ok {
			fm["operation"] = strings.ToLower(op)
		}
		lowerCaseGroupOperations(inner)
	}
}

// expandMemberQuery builds the API's memberQuery from the member_query block.
func expandMemberQuery(raw []interface{}) map[string]interface{} {
	if len(raw) == 0 || raw[0] == nil {
		return nil
	}
	block := raw[0].(map[string]interface{})

	leaves := []interface{}{}
	for _, f := range block["filter"].([]interface{}) {
		fm := f.(map[string]interface{})
		leaves = append(leaves, map[string]interface{}{
			"field":     fm["field"].(string),
			"operation": fm["operation"].(string),
			"value":     fm["value"].(string),
		})
	}

	filters := leaves
	if block["match"].(string) == memberQueryMatchAny {
		filters = []interface{}{map[string]interface{}{
			"operation": memberQueryGroupOperationOr,
			"filters":   leaves,
		}}
	}
	return map[string]interface{}{"filters": filters}
}

// flattenMemberQuery is the inverse of expandMemberQuery. It accepts both the
// v2 ("operation") and v1 ("operator") leaf spellings. A rule built in the
// console's advanced builder can be shaped in ways the block can't express;
// that is an error rather than a silent misread; Read logs it and leaves
// member_query empty.
func flattenMemberQuery(query map[string]interface{}) ([]interface{}, error) {
	if query == nil {
		return nil, nil
	}
	filters, _ := query["filters"].([]interface{})
	if len(filters) == 0 {
		return nil, nil
	}

	// Groups created in the console long ago hold "field:$op:value" strings.
	// The v2 header doesn't convert them on read, and their field names have no
	// "user." prefix, so they can't be mapped onto a filter block reliably.
	for _, f := range filters {
		if _, isString := f.(string); isString {
			return nil, errLegacyMemberQuery
		}
	}

	// JumpCloud stores the group operation upper-cased ("OR") whatever case it
	// was written in.
	match := memberQueryMatchAll
	if len(filters) == 1 {
		if group, ok := filters[0].(map[string]interface{}); ok && isOrOperation(group["operation"]) {
			inner, _ := group["filters"].([]interface{})
			filters, match = inner, memberQueryMatchAny
		}
	}

	out := make([]interface{}, 0, len(filters))
	for _, f := range filters {
		fm, ok := f.(map[string]interface{})
		if !ok {
			return nil, errUnsupportedMemberQuery
		}
		if _, nested := fm["filters"]; nested {
			return nil, errUnsupportedMemberQuery
		}
		op, _ := fm["operation"].(string)
		if op == "" {
			op, _ = fm["operator"].(string)
		}
		field, _ := fm["field"].(string)
		value, isString := fm["value"].(string)
		if field == "" || op == "" || !isString {
			return nil, errUnsupportedMemberQuery
		}
		out = append(out, map[string]interface{}{
			"field":     field,
			"operation": op,
			"value":     value,
		})
	}

	return []interface{}{map[string]interface{}{
		"match":  match,
		"filter": out,
	}}, nil
}

func isOrOperation(op interface{}) bool {
	s, _ := op.(string)
	return strings.EqualFold(s, memberQueryGroupOperationOr)
}

var errLegacyMemberQuery = fmt.Errorf("the group's membership rule uses the legacy " +
	"string form (\"field:$op:value\") that member_query can't represent; " +
	"manage this rule in the JumpCloud console, or set member_query to replace it")

var errUnsupportedMemberQuery = fmt.Errorf("the group's membership rule uses a shape " +
	"that member_query can't represent (nested and/or groups, list or non-string values); " +
	"manage this rule in the JumpCloud console, or set member_query to replace it")

func expandExemptions(ids []interface{}) []interface{} {
	out := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		out = append(out, map[string]interface{}{
			"id":   id.(string),
			"type": memberQueryExemptionTypeUser,
		})
	}
	return out
}

func flattenExemptions(raw interface{}) []interface{} {
	items, _ := raw.([]interface{})
	out := []interface{}{}
	for _, item := range items {
		m, ok := item.(map[string]interface{})
		if !ok || m["type"] != memberQueryExemptionTypeUser {
			continue
		}
		if id, ok := m["id"].(string); ok {
			out = append(out, id)
		}
	}
	return out
}
