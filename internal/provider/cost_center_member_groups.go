package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	memberGroupsMax         = 50
	memberGroupIDMaxLen     = 256
	memberGroupLabelMaxLen  = 200
	memberGroupPriorityMin  = 1
	memberGroupPriorityMax  = 1000
	memberGroupDefaultPrio  = 100
	memberGroupsNeedGateway = "member_groups needs gateway >= 1.26.1: the gateway ignored the field and answered without memberGroups"
)

// memberGroupModel is one entry of member_groups (gateway >= 1.26.1).
type memberGroupModel struct {
	GroupID  types.String `tfsdk:"group_id"`
	Label    types.String `tfsdk:"label"`
	Priority types.Int64  `tfsdk:"priority"`
}

// memberGroupBody is the request shape. Terraform is authoritative for a
// managed list, so every field is always sent; label "" clears a stored label.
type memberGroupBody struct {
	GroupID  string `json:"groupId"`
	Label    string `json:"label"`
	Priority int64  `json:"priority"`
}

// memberGroupAPI is the answer shape. displayName is answer-only (a best-effort
// Graph name) and deliberately not declared, so it can never reach state.
type memberGroupAPI struct {
	GroupID  string  `json:"groupId"`
	Label    *string `json:"label"`
	Priority int64   `json:"priority"`
}

var guidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// canonicalGroupID mirrors the gateway: trimmed, and a GUID lowercased. Any
// other id (an OIDC group name or path) keeps its case.
func canonicalGroupID(s string) string {
	s = strings.TrimSpace(s)
	if guidRe.MatchString(s) {
		return strings.ToLower(s)
	}
	return s
}

// memberGroupsBodyOf maps the plan to the request. nil (not managed) yields nil
// so the key is omitted; a managed empty list yields a pointer to a non-nil
// empty slice, which serialises as [].
func memberGroupsBodyOf(groups []memberGroupModel) *[]memberGroupBody {
	if groups == nil {
		return nil
	}
	out := make([]memberGroupBody, 0, len(groups))
	for _, g := range groups {
		prio := int64(memberGroupDefaultPrio)
		if p := int64Ptr(g.Priority); p != nil {
			prio = *p
		}
		out = append(out, memberGroupBody{GroupID: optString(g.GroupID), Label: optString(g.Label), Priority: prio})
	}
	return &out
}

// validateMemberGroups returns one message per problem. Unknown values (from
// other resources) are skipped; they are checked again at apply time.
func validateMemberGroups(ctx context.Context, list types.List) []string {
	if list.IsNull() || list.IsUnknown() {
		return nil
	}
	var groups []memberGroupModel
	if d := list.ElementsAs(ctx, &groups, false); d.HasError() {
		return nil
	}
	var msgs []string
	if len(groups) > memberGroupsMax {
		msgs = append(msgs, fmt.Sprintf("member_groups takes at most %d entries, got %d", memberGroupsMax, len(groups)))
	}
	seen := make(map[string]int, len(groups))
	for i, g := range groups {
		if !g.GroupID.IsUnknown() && !g.GroupID.IsNull() {
			id := g.GroupID.ValueString()
			switch {
			case strings.TrimSpace(id) == "":
				msgs = append(msgs, fmt.Sprintf("member_groups[%d].group_id must not be blank", i))
			case id != strings.TrimSpace(id):
				msgs = append(msgs, fmt.Sprintf("member_groups[%d].group_id must not start or end with whitespace", i))
			case utf8.RuneCountInString(id) > memberGroupIDMaxLen:
				msgs = append(msgs, fmt.Sprintf("member_groups[%d].group_id must be at most %d characters", i, memberGroupIDMaxLen))
			default:
				key := canonicalGroupID(id)
				if first, dup := seen[key]; dup {
					msgs = append(msgs, fmt.Sprintf("member_groups[%d].group_id duplicates member_groups[%d] (ids are compared trimmed and, for a GUID, case-insensitively)", i, first))
				} else {
					seen[key] = i
				}
			}
		}
		if !g.Label.IsUnknown() && !g.Label.IsNull() {
			// The gateway trims labels and stores a blank one as absent, so an
			// untrimmed label would come back different from the plan.
			if l := g.Label.ValueString(); l != strings.TrimSpace(l) {
				msgs = append(msgs, fmt.Sprintf("member_groups[%d].label must not start or end with whitespace (omit it or use \"\" for no label)", i))
			} else if utf8.RuneCountInString(l) > memberGroupLabelMaxLen {
				msgs = append(msgs, fmt.Sprintf("member_groups[%d].label must be at most %d characters", i, memberGroupLabelMaxLen))
			}
		}
		if !g.Priority.IsUnknown() && !g.Priority.IsNull() {
			if p := g.Priority.ValueInt64(); p < memberGroupPriorityMin || p > memberGroupPriorityMax {
				msgs = append(msgs, fmt.Sprintf("member_groups[%d].priority must be between %d and %d, got %d", i, memberGroupPriorityMin, memberGroupPriorityMax, p))
			}
		}
	}
	return msgs
}

// memberGroupsFromAPI reflects the server list onto the prior (planned or
// stored) list. Entries are matched by canonical id, not index, and keep the
// config's spelling of the id; the result follows the prior order, then any
// server-only entries. A prior entry the server lacks is dropped (drift). The
// result is never nil, so a managed empty list stays an empty list.
func memberGroupsFromAPI(prior []memberGroupModel, api []memberGroupAPI) []memberGroupModel {
	byKey := make(map[string]*memberGroupAPI, len(api))
	for i := range api {
		byKey[canonicalGroupID(api[i].GroupID)] = &api[i]
	}
	out := make([]memberGroupModel, 0, len(api))
	used := make(map[string]bool, len(api))
	for _, p := range prior {
		key := canonicalGroupID(optString(p.GroupID))
		a, ok := byKey[key]
		if !ok || used[key] {
			continue
		}
		used[key] = true
		out = append(out, memberGroupEntry(p.GroupID, p.Label, a))
	}
	for i := range api {
		key := canonicalGroupID(api[i].GroupID)
		if used[key] {
			continue
		}
		used[key] = true
		out = append(out, memberGroupEntry(types.StringValue(api[i].GroupID), types.StringNull(), &api[i]))
	}
	return out
}

func memberGroupEntry(priorID, priorLabel types.String, a *memberGroupAPI) memberGroupModel {
	label := types.StringNull()
	switch {
	case a.Label != nil && *a.Label != "":
		label = types.StringValue(*a.Label)
	}
	// The gateway trims a label and stores a blank one as absent. Keep the
	// planned spelling when it trims to what the gateway holds (this covers an
	// explicit "" and a label that only became known at apply time).
	if !priorLabel.IsNull() && !priorLabel.IsUnknown() {
		apiLabel := ""
		if a.Label != nil {
			apiLabel = *a.Label
		}
		if strings.TrimSpace(priorLabel.ValueString()) == apiLabel {
			label = priorLabel
		}
	}
	prio := a.Priority
	if prio == 0 {
		prio = memberGroupDefaultPrio
	}
	return memberGroupModel{GroupID: priorID, Label: label, Priority: types.Int64Value(prio)}
}
