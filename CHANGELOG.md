# Changelog

## v0.13.0

- cost_center: `member_groups` (`group_id`, `label`, `priority`; gateway >= 1.26.1), the groups (Entra object ids or OIDC group names) whose members become members of the cost center. Omitted means Terraform does not manage it: nothing is sent and nothing is read back; removing it later does not clear the groups on the gateway. `member_groups = []` clears them. When set, Terraform owns every field (an omitted `label` clears a stored one, `priority` defaults to 100). The gateway lowercases a GUID; the spelling in the configuration is kept. Blank, over-long, duplicate or more than 50 groups and a priority outside 1..1000 fail `terraform plan`. A gateway older than 1.26.1 is reported with a clear error instead of an inconsistent-result error (a create leaves a tainted resource, which the next apply replaces). Adding `member_groups` to an existing resource replaces the gateway's groups, so `terraform import` first. Writing groups needs a role with Costs write; the Org, unknown-spend and agent cost centers take none.

## v0.12.0

- cost_center: `model_access` (`allowed_models`, `allowed_providers`; gateway >= 1.17.2), the per-cost-center model allowlist. Omitted means Terraform does not manage it: nothing is sent and nothing is read back. An allowlist that lists nothing fails `terraform plan`. Removing the block does not clear the list on the gateway; clear it in the dashboard.
- model: `search_per_query_microdollars`, the model's own price per provider-run web search, per one search. The admin API has long had the field; gateway 1.17.2 starts using it (with list-price fallbacks) to bill provider-run web search and grounding. Omitted means not managed.

## v0.11.0

- model: `context_window` and `max_output_tokens` (gateway >= 1.1.0); omitted keeps the stored value. An attribute unset in the configuration is not sent on create, update or adopt, and never sent as null, so a window set in the dashboard is not cleared. Removing the attribute keeps the current value; clear it in the dashboard. A gateway older than 1.1.0 is reported with a clear error instead of an inconsistent-result error.
