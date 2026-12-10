resource "jumpcloud_user_group" "test_group" {
  name        = "test_group"
  description = "A test group"
  attributes = {
    posix_groups = "32:testerino"
  }
}

# A dynamic group: JumpCloud keeps the membership in line with the rule.
# match = "any" is the console's "Any" selector; the default, "all", requires
# every filter to match.
resource "jumpcloud_user_group" "london_engineers" {
  name              = "london_engineers"
  membership_method = "DYNAMIC_AUTOMATED"

  member_query {
    match = "all"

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
  }
}

resource "jumpcloud_user" "test_user1" {
  username   = "testuser1"
  firstname  = "test"
  lastname   = "user1"
  email      = "testuser1@testorg.org"
  enable_mfa = true
}

resource "jumpcloud_user" "test_user2" {
  username   = "testuser2"
  firstname  = "test"
  lastname   = "user2"
  email      = "testuser2@testorg.org"
  enable_mfa = false
}


resource "jumpcloud_user_group_membership" "test_membership" {
  userid  = "${jumpcloud_user.test_user1.id}"
  groupid = "${jumpcloud_user_group.test_group.id}"
}
