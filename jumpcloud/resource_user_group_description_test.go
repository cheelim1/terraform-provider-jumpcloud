package jumpcloud

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/helper/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResourceUserGroupCreateSendsDescription(t *testing.T) {
	var got map[string]interface{}
	server := userGroupTestServer(t, nil, &got)
	defer server.Close()

	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{
		"name":        "grp",
		"description": "engineers in London",
	})
	require.NoError(t, resourceUserGroupCreate(d, userGroupTestConfig(server.URL)))

	assert.Equal(t, "engineers in London", got["description"])
	assert.Equal(t, "engineers in London", d.Get("description"))
}

func TestResourceUserGroupCreateOmitsUnsetDescription(t *testing.T) {
	var got map[string]interface{}
	server := userGroupTestServer(t, nil, &got)
	defer server.Close()

	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{"name": "grp"})
	require.NoError(t, resourceUserGroupCreate(d, userGroupTestConfig(server.URL)))

	assert.NotContains(t, got, "description")
}

func TestResourceUserGroupUpdateChangesDescription(t *testing.T) {
	var got map[string]interface{}
	server := userGroupTestServer(t, map[string]interface{}{
		"id": "g1", "name": "grp", "description": "old", "attributes": map[string]interface{}{},
	}, &got)
	defer server.Close()

	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{
		"name":        "grp",
		"description": "new",
	})
	d.SetId("g1")
	require.NoError(t, resourceUserGroupUpdate(d, userGroupTestConfig(server.URL)))

	assert.Equal(t, "new", got["description"])
	assert.Equal(t, "new", d.Get("description"))
}

func TestResourceUserGroupReadSetsDescription(t *testing.T) {
	var got map[string]interface{}
	server := userGroupTestServer(t, map[string]interface{}{
		"id": "g1", "name": "grp", "description": "from the console", "attributes": map[string]interface{}{},
	}, &got)
	defer server.Close()

	d := schema.TestResourceDataRaw(t, resourceUserGroup().Schema, map[string]interface{}{"name": "grp"})
	d.SetId("g1")
	require.NoError(t, resourceUserGroupRead(d, userGroupTestConfig(server.URL)))

	assert.Equal(t, "from the console", d.Get("description"))
}
