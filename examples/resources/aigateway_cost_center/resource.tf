resource "aigateway_cost_center" "companygpt" {
  name     = "companygpt"
  currency = "EUR"
  # no monthly_cap → attribution-only (unlimited)
}

resource "aigateway_cost_center" "customer_a" {
  name        = "customer-a"
  currency    = "EUR"
  mode        = "per_user"
  monthly_cap = "500.00"
  weekly_cap  = "200.00"
  daily_cap   = "50.00"

  auto_add_new_users = false
  fallback_chain     = [aigateway_cost_center.companygpt.id]

  # Gateway >= 1.17.2: only these models/providers for people booked here.
  model_access = {
    allowed_models    = ["gpt-5.4"]
    allowed_providers = ["azure-openai-eu"]
  }

  # Gateway >= 1.26.1: members of these groups become members of this cost
  # center. Lower priority wins when a person is in several groups.
  member_groups = [
    {
      group_id = "3f2a9c1e-0b7d-4e5a-9c11-8a6d2f4b7e90" # Entra group object id
      label    = "Customer A team"
      priority = 10
    },
    {
      group_id = "/customer-a-admins" # OIDC group name, case kept
    },
  ]

  sub_limits = [
    {
      scope_type = "provider"
      scope_id   = "provider_anthropic"
      cap_amount = "50.00"
      weekly_cap = "20.00"
    },
    {
      scope_type = "model"
      scope_id   = "gpt-5.4"
      cap_amount = "0" # blocked
    },
  ]
}
