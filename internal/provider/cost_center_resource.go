package provider

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                   = (*costCenterResource)(nil)
	_ resource.ResourceWithConfigure      = (*costCenterResource)(nil)
	_ resource.ResourceWithImportState    = (*costCenterResource)(nil)
	_ resource.ResourceWithValidateConfig = (*costCenterResource)(nil)
)

type costCenterResource struct {
	client *httpClient
}

func newCostCenterResource() resource.Resource {
	return &costCenterResource{}
}

type costCenterResourceModel struct {
	ID              types.String       `tfsdk:"id"`
	Name            types.String       `tfsdk:"name"`
	Currency        types.String       `tfsdk:"currency"`
	Description     types.String       `tfsdk:"description"`
	IsOrg           types.Bool         `tfsdk:"is_org"`
	Mode            types.String       `tfsdk:"mode"`
	MonthlyCap      types.String       `tfsdk:"monthly_cap"`
	WeeklyCap       types.String       `tfsdk:"weekly_cap"`
	DailyCap        types.String       `tfsdk:"daily_cap"`
	AutoAddNewUsers types.Bool         `tfsdk:"auto_add_new_users"`
	AgentID         types.String       `tfsdk:"agent_id"`
	FallbackChain   types.List         `tfsdk:"fallback_chain"`
	SubLimits       []subLimitModel    `tfsdk:"sub_limits"`
	ModelAccess     *modelAccessModel  `tfsdk:"model_access"`
	MemberGroups    []memberGroupModel `tfsdk:"member_groups"`
}

// modelAccessModel is the per-cost-center model allowlist (gateway >= 1.17.2).
type modelAccessModel struct {
	AllowedModels    types.List `tfsdk:"allowed_models"`
	AllowedProviders types.List `tfsdk:"allowed_providers"`
}

// modelAccessBody is the wire shape. Both lists are always sent (an empty array
// for a list the config leaves out) so the gateway never sees a half object.
type modelAccessBody struct {
	AllowedModels    []string `json:"allowedModels"`
	AllowedProviders []string `json:"allowedProviders"`
}

// modelAccessBodyOf maps the config object to the request body; nil (not
// managed) yields nil so the key is omitted.
func modelAccessBodyOf(ctx context.Context, m *modelAccessModel) *modelAccessBody {
	if m == nil {
		return nil
	}
	b := &modelAccessBody{AllowedModels: listOrNil(ctx, m.AllowedModels), AllowedProviders: listOrNil(ctx, m.AllowedProviders)}
	if b.AllowedModels == nil {
		b.AllowedModels = []string{}
	}
	if b.AllowedProviders == nil {
		b.AllowedProviders = []string{}
	}
	return b
}

// validateModelAccess mirrors the gateway's 400 for an allowlist that lists
// nothing, and refuses blank or untrimmed entries: the gateway stores trimmed
// lists without blanks, so such an entry would come back different from the
// plan. An unknown list defers the check to apply time.
func validateModelAccess(ctx context.Context, m *modelAccessModel) string {
	if m == nil || m.AllowedModels.IsUnknown() || m.AllowedProviders.IsUnknown() {
		return ""
	}
	n := 0
	for _, l := range []types.List{m.AllowedModels, m.AllowedProviders} {
		for _, e := range listOrNil(ctx, l) {
			if e == "" || e != strings.TrimSpace(e) {
				return "model_access entries must be non-blank and must not start or end with whitespace"
			}
			n++
		}
	}
	if n == 0 {
		return "model_access must list at least one model or provider; remove model_access to allow every model"
	}
	return ""
}

// modelAccessFromAPI reflects the server lists onto the prior object. A list
// the server holds empty stays null when the config left it null, so a
// one-sided allowlist round-trips without an inconsistent result.
func modelAccessFromAPI(prior *modelAccessModel, a *modelAccessBody) *modelAccessModel {
	toList := func(prior types.List, server []string) types.List {
		if len(server) == 0 {
			if prior.IsNull() || prior.IsUnknown() {
				return types.ListNull(types.StringType)
			}
			return types.ListValueMust(types.StringType, []attr.Value{})
		}
		elems := make([]attr.Value, len(server))
		for i, v := range server {
			elems[i] = types.StringValue(v)
		}
		return types.ListValueMust(types.StringType, elems)
	}
	return &modelAccessModel{
		AllowedModels:    toList(prior.AllowedModels, a.AllowedModels),
		AllowedProviders: toList(prior.AllowedProviders, a.AllowedProviders),
	}
}

func (r *costCenterResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var ma *modelAccessModel
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("model_access"), &ma)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if msg := validateModelAccess(ctx, ma); msg != "" {
		resp.Diagnostics.AddAttributeError(path.Root("model_access"), "Invalid model_access", msg)
	}
	var mg types.List
	mgDiags := req.Config.GetAttribute(ctx, path.Root("member_groups"), &mg)
	resp.Diagnostics.Append(mgDiags...)
	if mgDiags.HasError() {
		return
	}
	for _, msg := range validateMemberGroups(ctx, mg) {
		resp.Diagnostics.AddAttributeError(path.Root("member_groups"), "Invalid member_groups", msg)
	}
}

type subLimitModel struct {
	ScopeType types.String `tfsdk:"scope_type"`
	ScopeID   types.String `tfsdk:"scope_id"`
	AliasName types.String `tfsdk:"alias_name"`
	CapAmount types.String `tfsdk:"cap_amount"`
	DailyCap  types.String `tfsdk:"daily_cap"`
	WeeklyCap types.String `tfsdk:"weekly_cap"`
}

// scopeKey is the stable identity for matching desired vs current sub-limits.
// Alias scopes key on alias_name; the others key on scope_id.
func (s *subLimitModel) scopeKey() string {
	st := optString(s.ScopeType)
	if st == "alias" {
		return "alias:" + optString(s.AliasName)
	}
	return st + ":" + optString(s.ScopeID)
}

func (r *costCenterResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cost_center"
}

func (r *costCenterResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A cost center (budget) on the gateway. Used to attribute API key usage and, optionally, cap monthly spend.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "Server-assigned cost center (budget) uuid.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "Cost center (budget) name, unique per tenant.",
			},
			"currency": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "ISO 4217 currency code. Defaults to USD.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"description": schema.StringAttribute{
				Optional:    true,
				Description: "Free-form description.",
			},
			"is_org": schema.BoolAttribute{
				Optional:    true,
				Description: "Mark as the org-level cost center.",
			},
			"mode": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "Budget mode: pool (one shared counter) | per_user (a counter per member). Defaults to pool.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"monthly_cap": schema.StringAttribute{
				Optional:    true,
				Description: "Monthly cap as a decimal string (e.g. \"500.00\"); omit for unlimited (attribution-only). On update, leaving this unset in config sends null, which CLEARS any cap set outside Terraform (Terraform owns the cap).",
			},
			"weekly_cap": schema.StringAttribute{
				Optional:    true,
				Description: "Weekly cap as a decimal string. \"0\" blocks, a positive number caps, omit/null = unlimited (clearable). Must satisfy daily <= weekly <= monthly when set. On update, leaving this unset in config sends null, which CLEARS any cap set outside Terraform (Terraform owns the cap).",
			},
			"daily_cap": schema.StringAttribute{
				Optional:    true,
				Description: "Daily cap as a decimal string. \"0\" blocks, a positive number caps, omit/null = unlimited (clearable). On update, leaving this unset in config sends null, which CLEARS any cap set outside Terraform (Terraform owns the cap).",
			},
			"auto_add_new_users": schema.BoolAttribute{
				Optional:    true,
				Description: "When true, users provisioned after this budget is created are auto-added as members.",
			},
			"agent_id": schema.StringAttribute{
				Optional:    true,
				Description: "Optional agent id this budget is scoped to.",
			},
			"fallback_chain": schema.ListAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "Ordered list of cost center (budget) ids to fall back to when this center is exhausted.",
			},
			"model_access": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "Models and providers the people booked on this cost center may use (gateway >= 1.17.2). A model is granted when its id or its provider id is listed. List at least one model or provider; `terraform plan` fails on an empty allowlist. Omitted = Terraform does not manage it: nothing is sent and nothing is read back, so a list set in the dashboard stays. Removing the block does NOT clear a list on the gateway; clear it in the dashboard.",
				Attributes: map[string]schema.Attribute{
					"allowed_models": schema.ListAttribute{
						Optional:    true,
						ElementType: types.StringType,
						Description: "Model ids the cost center may use.",
					},
					"allowed_providers": schema.ListAttribute{
						Optional:    true,
						ElementType: types.StringType,
						Description: "Provider ids the cost center may use; every model of a listed provider is granted.",
					},
				},
			},
			"member_groups": schema.ListNestedAttribute{
				Optional:    true,
				Description: "Groups whose members become members of this cost center (gateway >= 1.26.1; writing needs a role with Costs write). A group is an Entra group object id or an OIDC group name. At most 50 entries, no group twice. Omitted = Terraform does not manage the groups: nothing is sent and nothing is read back, so groups set in the dashboard stay; removing the attribute later does NOT clear them on the gateway. `member_groups = []` is managed and empty: it clears every group. When set, Terraform is authoritative for every field of every entry. The gateway stores a group id trimmed, and a GUID lowercased; the spelling in your configuration is kept in state. The Org cost center, the unknown-spend cost center and agent cost centers take no groups (the gateway answers 400). Adding member_groups to an existing resource that was not imported replaces the groups the gateway holds, and the first plan shows only additions: run `terraform import` first or check the dashboard.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"group_id": schema.StringAttribute{
							Required:    true,
							Description: "Entra group object id (GUID) or OIDC group name/path (e.g. `/cenodia-owners`, case kept). At most 256 characters, no leading or trailing whitespace.",
						},
						"label": schema.StringAttribute{
							Optional:    true,
							Description: "Display label, at most 200 characters, no leading or trailing whitespace (the gateway trims labels). Omitted = no label (a label set in the dashboard is cleared).",
						},
						"priority": schema.Int64Attribute{
							Optional:    true,
							Computed:    true,
							Default:     int64default.StaticInt64(memberGroupDefaultPrio),
							Description: "1 to 1000, default 100. When a person is in several of the groups, the lowest number wins.",
						},
					},
				},
			},
			"sub_limits": schema.ListNestedAttribute{
				Optional:    true,
				Description: "Fine-grained caps within this budget, scoped to a provider/model/alias/router. Server sub-limits are reflected into state on Read, so out-of-band changes surface as drift in `terraform plan` and are self-healed (reverted to the Terraform-desired config) on the next apply.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"scope_type": schema.StringAttribute{
							Required:    true,
							Description: "Scope dimension: provider | model | alias | router.",
						},
						"scope_id": schema.StringAttribute{
							Optional:    true,
							Description: "The provider id / model id / router id for provider|model|router scopes. Leave null for alias scope.",
						},
						"alias_name": schema.StringAttribute{
							Optional:    true,
							Description: "The alias name for alias scope. Leave null for the other scopes.",
						},
						"cap_amount": schema.StringAttribute{
							Required:    true,
							Description: "Monthly cap for this sub-limit as a decimal string. \"0\" blocks; must be <= the budget monthly_cap when that is set.",
						},
						"daily_cap": schema.StringAttribute{
							Optional:    true,
							Description: "Optional daily cap for this sub-limit (decimal string). \"0\" blocks; null = unlimited.",
						},
						"weekly_cap": schema.StringAttribute{
							Optional:    true,
							Description: "Optional weekly cap for this sub-limit (decimal string). \"0\" blocks; null = unlimited.",
						},
					},
				},
			},
		},
	}
}

func (r *costCenterResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	r.client = req.ProviderData.(*httpClient)
}

type costCenterCreateBody struct {
	Name            string           `json:"name"`
	Currency        string           `json:"currency"`
	Description     *string          `json:"description,omitempty"`
	IsOrg           *bool            `json:"isOrg,omitempty"`
	Mode            *string          `json:"mode,omitempty"`
	MonthlyCap      *string          `json:"monthlyCap,omitempty"`
	WeeklyCap       *string          `json:"weeklyCap,omitempty"`
	DailyCap        *string          `json:"dailyCap,omitempty"`
	AgentID         *string          `json:"agentId,omitempty"`
	AutoAddNewUsers *bool            `json:"autoAddNewUsers,omitempty"`
	FallbackChain   []string         `json:"fallbackChain,omitempty"`
	ModelAccess     *modelAccessBody `json:"modelAccess,omitempty"`
	// nil = absent (not managed); a pointer to an empty slice serialises as [].
	MemberGroups *[]memberGroupBody `json:"memberGroups,omitempty"`
}

// costCenterUpdateBody: caps are NON-omitempty pointers so a nil pointer
// serialises as explicit JSON null → the gateway double-option path CLEARS the
// cap (back to unlimited). A non-nil pointer sets it. Name/description keep
// omitempty (they are not clearable here). fallbackChain/autoAddNewUsers are
// sent when present.
type costCenterUpdateBody struct {
	Name            *string  `json:"name,omitempty"`
	Description     *string  `json:"description,omitempty"`
	MonthlyCap      *string  `json:"monthlyCap"`
	WeeklyCap       *string  `json:"weeklyCap"`
	DailyCap        *string  `json:"dailyCap"`
	AutoAddNewUsers *bool    `json:"autoAddNewUsers,omitempty"`
	FallbackChain   []string `json:"fallbackChain,omitempty"`
	// Absent = unchanged on the gateway. This body never sends null: removing
	// model_access from the config does not clear it (not managed).
	ModelAccess *modelAccessBody `json:"modelAccess,omitempty"`
	// Absent = unchanged; [] clears. Never null.
	MemberGroups *[]memberGroupBody `json:"memberGroups,omitempty"`
}

type costCenterAPI struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Currency        string           `json:"currency"`
	Description     string           `json:"description"`
	Mode            string           `json:"mode"`
	MonthlyCap      *capString       `json:"monthlyCap"`
	WeeklyCap       *capString       `json:"weeklyCap"`
	DailyCap        *capString       `json:"dailyCap"`
	AgentID         *string          `json:"agentId"`
	AutoAddNewUsers bool             `json:"autoAddNewUsers"`
	FallbackChain   []string         `json:"fallbackChain"`
	IsOrg           bool             `json:"isOrg"`
	SubLimits       []subLimitAPI    `json:"subLimits"`
	ModelAccess     *modelAccessBody `json:"modelAccess"`
	MemberGroups    []memberGroupAPI `json:"memberGroups"`
}

type subLimitScopeBody struct {
	Type       string `json:"type"`
	ProviderID string `json:"providerId,omitempty"`
	ModelID    string `json:"modelId,omitempty"`
	AliasName  string `json:"aliasName,omitempty"`
	RouterID   string `json:"routerId,omitempty"`
}

type subLimitCreateBody struct {
	Scope     subLimitScopeBody `json:"scope"`
	CapAmount string            `json:"capAmount"`
	DailyCap  *string           `json:"dailyCap,omitempty"`
	WeeklyCap *string           `json:"weeklyCap,omitempty"`
}

// subLimitUpdateBody sends caps NON-omitempty so a nil pointer clears (explicit null),
// matching the budget-cap clear semantics. capAmount is required (never cleared).
type subLimitUpdateBody struct {
	CapAmount *string `json:"capAmount,omitempty"`
	DailyCap  *string `json:"dailyCap"`
	WeeklyCap *string `json:"weeklyCap"`
}

type subLimitScopeAPI struct {
	Type       string `json:"type"`
	ProviderID string `json:"providerId"`
	ModelID    string `json:"modelId"`
	AliasName  string `json:"aliasName"`
	RouterID   string `json:"routerId"`
}

type subLimitAPI struct {
	ID        string           `json:"id"`
	Scope     subLimitScopeAPI `json:"scope"`
	CapAmount capString        `json:"capAmount"`
	DailyCap  *capString       `json:"dailyCap"`
	WeeklyCap *capString       `json:"weeklyCap"`
}

// toScopeBody maps the flat model scope fields onto the tagged wire scope.
func (s *subLimitModel) toScopeBody() subLimitScopeBody {
	b := subLimitScopeBody{Type: optString(s.ScopeType)}
	switch b.Type {
	case "provider":
		b.ProviderID = optString(s.ScopeID)
	case "model":
		b.ModelID = optString(s.ScopeID)
	case "router":
		b.RouterID = optString(s.ScopeID)
	case "alias":
		b.AliasName = optString(s.AliasName)
	}
	return b
}

// scopeKeyFromAPI mirrors subLimitModel.scopeKey for a server sub-limit.
func scopeKeyFromAPI(a *subLimitAPI) string {
	switch a.Scope.Type {
	case "alias":
		return "alias:" + a.Scope.AliasName
	case "model":
		return "model:" + a.Scope.ModelID
	case "router":
		return "router:" + a.Scope.RouterID
	default: // provider
		return "provider:" + a.Scope.ProviderID
	}
}

// reconcileSubLimits brings the budget's sub-limits to the desired set using
// the gateway sub-resource endpoints: GET current, then create new ones,
// update changed ones, and delete ones no longer desired. Matching is by
// scopeKey (stable scope identity), independent of server-assigned ids.
func (r *costCenterResource) reconcileSubLimits(ctx context.Context, budgetID string, desired []subLimitModel) error {
	base := "/api/v1/admin/budgets/" + budgetID + "/sub-limits"

	var current []subLimitAPI
	if err := r.client.do(ctx, "GET", base, nil, nil, &current); err != nil {
		// Some gateways return the sub-limits only on the budget detail GET; if
		// the dedicated list 404s, treat as empty (create-all path).
		if !isNotFound(err) {
			return err
		}
	}
	byKey := make(map[string]*subLimitAPI, len(current))
	for i := range current {
		byKey[scopeKeyFromAPI(&current[i])] = &current[i]
	}

	desiredKeys := make(map[string]struct{}, len(desired))
	for i := range desired {
		d := &desired[i]
		key := d.scopeKey()
		desiredKeys[key] = struct{}{}
		cap := optString(d.CapAmount)
		if existing, ok := byKey[key]; ok {
			body := subLimitUpdateBody{
				CapAmount: &cap,
				DailyCap:  ptrIf(d.DailyCap),
				WeeklyCap: ptrIf(d.WeeklyCap),
			}
			if err := r.client.do(ctx, "PATCH", base+"/"+existing.ID, nil, body, nil); err != nil {
				return err
			}
		} else {
			body := subLimitCreateBody{
				Scope:     d.toScopeBody(),
				CapAmount: cap,
				DailyCap:  ptrIf(d.DailyCap),
				WeeklyCap: ptrIf(d.WeeklyCap),
			}
			if err := r.client.do(ctx, "POST", base, nil, body, nil); err != nil {
				return err
			}
		}
	}
	// Delete any current sub-limit no longer desired.
	for i := range current {
		if _, ok := desiredKeys[scopeKeyFromAPI(&current[i])]; !ok {
			if err := r.client.do(ctx, "DELETE", base+"/"+current[i].ID, nil, nil, nil); err != nil && !isNotFound(err) {
				return err
			}
		}
	}
	return nil
}

func (r *costCenterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan costCenterResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	currency := optString(plan.Currency)
	if currency == "" {
		currency = "USD"
	}
	body := costCenterCreateBody{
		Name:            plan.Name.ValueString(),
		Currency:        currency,
		Description:     ptrIf(plan.Description),
		IsOrg:           boolPtr(plan.IsOrg),
		Mode:            ptrIf(plan.Mode),
		MonthlyCap:      ptrIf(plan.MonthlyCap),
		WeeklyCap:       ptrIf(plan.WeeklyCap),
		DailyCap:        ptrIf(plan.DailyCap),
		AgentID:         ptrIf(plan.AgentID),
		AutoAddNewUsers: boolPtr(plan.AutoAddNewUsers),
		FallbackChain:   listOrNil(ctx, plan.FallbackChain),
		ModelAccess:     modelAccessBodyOf(ctx, plan.ModelAccess),
		MemberGroups:    memberGroupsBodyOf(plan.MemberGroups),
	}
	var out costCenterAPI
	if err := r.client.do(ctx, "POST", "/api/v1/admin/budgets", nil, body, &out); err != nil {
		resp.Diagnostics.AddError("Create cost center failed", err.Error())
		return
	}
	oldGateway := len(plan.MemberGroups) > 0 && len(out.MemberGroups) == 0
	r.apply(&plan, &out, currency)
	if oldGateway {
		// The budget exists now; keep it in state (tainted by the error) so the
		// next apply does not collide with it on the unique name.
		plan.MemberGroups = nil
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		resp.Diagnostics.AddError("Create cost center failed", memberGroupsNeedGateway)
		return
	}
	if len(plan.SubLimits) > 0 {
		if err := r.reconcileSubLimits(ctx, out.ID, plan.SubLimits); err != nil {
			resp.Diagnostics.AddError("Reconcile cost center sub-limits failed", err.Error())
			return
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *costCenterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state costCenterResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var out costCenterAPI
	if err := r.client.do(ctx, "GET", "/api/v1/admin/budgets/"+state.ID.ValueString(), nil, nil, &out); err != nil {
		if isNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Read cost center failed", err.Error())
		return
	}
	r.apply(&state, &out, optString(state.Currency))
	// Reflect server sub-limits into state ONLY when THIS resource manages them
	// (state already carries some). When state has none, the sub-limits are
	// config-driven (owned by gateway-config.yaml, gateway >= v0.17.8) — reflecting
	// the server's list would make every `terraform plan` show a spurious
	// "remove sub_limits" (which Update then skips), i.e. PERPETUAL DRIFT. Leaving
	// them unreflected keeps the resource stable; a config change re-reconciles on
	// the gateway side. (TF-managed sub-limits still get drift detection.)
	if len(state.SubLimits) > 0 && out.SubLimits != nil {
		state.SubLimits = subLimitsFromAPI(out.SubLimits)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *costCenterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state costCenterResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := costCenterUpdateBody{
		Name:            ptrIf(plan.Name),
		Description:     ptrIf(plan.Description),
		MonthlyCap:      ptrIf(plan.MonthlyCap),
		WeeklyCap:       ptrIf(plan.WeeklyCap),
		DailyCap:        ptrIf(plan.DailyCap),
		AutoAddNewUsers: boolPtr(plan.AutoAddNewUsers),
		FallbackChain:   listOrNil(ctx, plan.FallbackChain),
		ModelAccess:     modelAccessBodyOf(ctx, plan.ModelAccess),
		MemberGroups:    memberGroupsBodyOf(plan.MemberGroups),
	}
	var out costCenterAPI
	if err := r.client.do(ctx, "PATCH", "/api/v1/admin/budgets/"+state.ID.ValueString(), nil, body, &out); err != nil {
		resp.Diagnostics.AddError("Update cost center failed", err.Error())
		return
	}
	plan.ID = state.ID
	oldGateway := len(plan.MemberGroups) > 0 && len(out.MemberGroups) == 0
	if oldGateway {
		// The PATCH already applied the other fields. Record them, but keep the
		// groups as stored so state does not claim what the gateway ignored.
		plan.MemberGroups = state.MemberGroups
	}
	r.apply(&plan, &out, optString(plan.Currency))
	if oldGateway {
		// Sub-limits are skipped on purpose: the update failed, so the next
		// apply (planned against this state) reconciles them.
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		resp.Diagnostics.AddError("Update cost center failed", memberGroupsNeedGateway)
		return
	}
	// Only reconcile sub-limits when this resource declares some (mirrors Create).
	// An empty/absent `sub_limits` means "not Terraform-managed" — the sub-limits
	// are owned by gateway-config.yaml (reconciled on boot), so we must NOT treat
	// empty as "delete all" and clobber the config-driven caps.
	if len(plan.SubLimits) > 0 {
		if err := r.reconcileSubLimits(ctx, state.ID.ValueString(), plan.SubLimits); err != nil {
			resp.Diagnostics.AddError("Reconcile cost center sub-limits failed", err.Error())
			return
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *costCenterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state costCenterResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.do(ctx, "DELETE", "/api/v1/admin/budgets/"+state.ID.ValueString(), nil, nil, nil); err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Delete cost center failed", err.Error())
	}
}

func (r *costCenterResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	// Managed-but-empty, so the Read that follows reflects the gateway's groups
	// instead of hiding them (null would mean "not managed").
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("member_groups"), []memberGroupModel{})...)
}

// subLimitsFromAPI converts the server sub-limit list to the model slice used
// for state. The mapping is scope-driven: alias scopes populate alias_name;
// all others populate scope_id from their respective typed field.
func subLimitsFromAPI(apiList []subLimitAPI) []subLimitModel {
	out := make([]subLimitModel, 0, len(apiList))
	for _, a := range apiList {
		m := subLimitModel{
			ScopeType: types.StringValue(a.Scope.Type),
			CapAmount: types.StringValue(a.CapAmount.String()),
		}
		switch a.Scope.Type {
		case "alias":
			m.AliasName = types.StringValue(a.Scope.AliasName)
		case "model":
			m.ScopeID = types.StringValue(a.Scope.ModelID)
		case "router":
			m.ScopeID = types.StringValue(a.Scope.RouterID)
		default: // provider
			m.ScopeID = types.StringValue(a.Scope.ProviderID)
		}
		if a.DailyCap != nil {
			m.DailyCap = types.StringValue(a.DailyCap.String())
		}
		if a.WeeklyCap != nil {
			m.WeeklyCap = types.StringValue(a.WeeklyCap.String())
		}
		out = append(out, m)
	}
	return out
}

// apply copies API fields into the model. currencyFallback resolves the
// Optional+Computed currency to a known value when the gateway omits it.
func (r *costCenterResource) apply(m *costCenterResourceModel, a *costCenterAPI, currencyFallback string) {
	m.ID = types.StringValue(a.ID)
	m.Name = types.StringValue(a.Name)
	if a.Currency != "" {
		m.Currency = types.StringValue(a.Currency)
	} else if currencyFallback != "" {
		m.Currency = types.StringValue(currencyFallback)
	} else {
		m.Currency = types.StringValue("USD")
	}
	// description is Optional (not Computed): only reflect a server value when the
	// response carries one, otherwise keep the planned/null value.
	if a.Description != "" {
		m.Description = types.StringValue(a.Description)
	}
	// is_org is Optional-only (NOT Computed): when unset in config its planned
	// value is null. Reflecting the server's false here would make the result
	// inconsistent with the plan, so only reflect a server value when the model
	// already carries a known (non-null) one. When the config explicitly set it,
	// the gateway echoes it back and we round-trip exactly.
	if !m.IsOrg.IsNull() && !m.IsOrg.IsUnknown() {
		m.IsOrg = types.BoolValue(a.IsOrg)
	}
	// mode is Optional+Computed (server defaults to "pool"): always reflect.
	if a.Mode != "" {
		m.Mode = types.StringValue(a.Mode)
	}
	// Caps are Optional (not Computed): only reflect a server value when present,
	// leave the planned/null value otherwise (mirrors the existing monthly_cap handling).
	if a.MonthlyCap != nil && *a.MonthlyCap != "" {
		m.MonthlyCap = types.StringValue(a.MonthlyCap.String())
	}
	if a.WeeklyCap != nil && *a.WeeklyCap != "" {
		m.WeeklyCap = types.StringValue(a.WeeklyCap.String())
	}
	if a.DailyCap != nil && *a.DailyCap != "" {
		m.DailyCap = types.StringValue(a.DailyCap.String())
	}
	if a.AgentID != nil && *a.AgentID != "" {
		m.AgentID = types.StringValue(*a.AgentID)
	}
	// auto_add_new_users is Optional-only: only reflect when the model already
	// carries a known value, to avoid an inconsistent-result vs a null plan.
	if !m.AutoAddNewUsers.IsNull() && !m.AutoAddNewUsers.IsUnknown() {
		m.AutoAddNewUsers = types.BoolValue(a.AutoAddNewUsers)
	}
	// model_access is Optional-only: reflect only when this resource manages it
	// (the model already carries an object). Otherwise a list set in the
	// dashboard would show as a perpetual "remove model_access" diff. A list
	// cleared on the gateway reads as null, so the drift shows and is re-applied.
	if m.ModelAccess != nil {
		if a.ModelAccess != nil {
			m.ModelAccess = modelAccessFromAPI(m.ModelAccess, a.ModelAccess)
		} else {
			m.ModelAccess = nil
		}
	}
	// member_groups is Optional-only: reflect only when this resource manages it
	// (the model carries a list, possibly empty). Unmanaged stays null so groups
	// set in the dashboard are no perpetual diff.
	if m.MemberGroups != nil {
		m.MemberGroups = memberGroupsFromAPI(m.MemberGroups, a.MemberGroups)
	}
	// fallback_chain is Optional-only and NOT reflected here (leave the configured
	// value) — the gateway stores it but reflecting an empty server list onto a
	// null plan would be an inconsistent result.
}
