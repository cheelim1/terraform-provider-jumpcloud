terraform {
  required_providers {
    jumpcloud = {
      source = "cheelim1/jumpcloud"
    }
  }
}

# Authenticate with an admin API key...
provider "jumpcloud" {
  api_key = "xxxxx"
}

# ...or with a service account (OAuth 2.0 client credentials). Use one or the
# other, not both.
# provider "jumpcloud" {
#   client_id     = "sa_xxxxx"
#   client_secret = "xxxxx"
# }
