package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	guidLower = "3f2a9c1e-0b7d-4e5a-9c11-8a6d2f4b7e90"
	guidUpper = "3F2A9C1E-0B7D-4E5A-9C11-8A6D2F4B7E90"
)

func mg(id string, label *string, prio int64) memberGroupModel {
	m := memberGroupModel{GroupID: types.StringValue(id), Label: types.StringNull(), Priority: types.Int64Value(prio)}
	if label != nil {
		m.Label = types.StringValue(*label)
	}
	return m
}

func sp(s string) *string { return &s }

// fakeGateway stores what POST/PATCH send (like the gateway: GUIDs lowercased,
// order kept, absent = unchanged) and answers with displayName added.
type fakeGateway struct {
	mu        sync.Mutex
	groups    []map[string]any
	omitField bool // simulate a gateway older than 1.26.1
	posts     []map[string]any
	patches   []map[string]any
}

func (g *fakeGateway) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if req.Method == "POST" || req.Method == "PATCH" {
			body := decodeBody(t, req)
			if req.Method == "POST" {
				g.posts = append(g.posts, body)
			} else {
				g.patches = append(g.patches, body)
			}
			if raw, ok := body["memberGroups"].([]any); ok && !g.omitField {
				g.groups = nil
				for _, e := range raw {
					m := e.(map[string]any)
					id := canonicalGroupID(m["groupId"].(string))
					out := map[string]any{"groupId": id, "priority": m["priority"], "displayName": "Graph name"}
					// Like the gateway: trim, then empty -> absent.
					if l := strings.TrimSpace(m["label"].(string)); l != "" {
						out["label"] = l
					}
					g.groups = append(g.groups, out)
				}
			}
		}
		out := map[string]any{"id": "budget_1", "name": "cc", "currency": "EUR"}
		if len(g.groups) > 0 {
			out["memberGroups"] = g.groups
		}
		_ = json.NewEncoder(w).Encode(out)
	}
}

func ccGroupsModel(groups []memberGroupModel) costCenterResourceModel {
	m := ccBaseModel(nil)
	m.MemberGroups = groups
	return m
}

func doCreate(t *testing.T, r *costCenterResource, m costCenterResourceModel) (*resource.CreateResponse, costCenterResourceModel) {
	t.Helper()
	resp := &resource.CreateResponse{State: ccState(t, m)}
	r.Create(context.Background(), resource.CreateRequest{Plan: ccPlan(t, m)}, resp)
	var got costCenterResourceModel
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	}
	return resp, got
}

func doUpdate(t *testing.T, r *costCenterResource, state, plan costCenterResourceModel) (*resource.UpdateResponse, costCenterResourceModel) {
	t.Helper()
	resp := &resource.UpdateResponse{State: ccState(t, state)}
	r.Update(context.Background(), resource.UpdateRequest{Plan: ccPlan(t, plan), State: ccState(t, state)}, resp)
	var got costCenterResourceModel
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	}
	return resp, got
}

func doRead(t *testing.T, r *costCenterResource, state costCenterResourceModel) costCenterResourceModel {
	t.Helper()
	resp := &resource.ReadResponse{State: ccState(t, state)}
	r.Read(context.Background(), resource.ReadRequest{State: ccState(t, state)}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics)
	}
	var got costCenterResourceModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	return got
}

// Null member_groups: nothing on the wire, and groups held by the gateway are
// not reflected into state (create, update and read).
func TestCostCenterMemberGroupsUnmanaged(t *testing.T) {
	gw := &fakeGateway{groups: []map[string]any{{"groupId": "/dash", "priority": 100}}}
	r := ccTestServer(t, gw.handler(t))
	m := ccGroupsModel(nil)

	resp, got := doCreate(t, r, m)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	if _, ok := gw.posts[0]["memberGroups"]; ok {
		t.Errorf("POST must omit memberGroups, got %v", gw.posts[0]["memberGroups"])
	}
	if got.MemberGroups != nil {
		t.Errorf("create must keep member_groups null, got %+v", got.MemberGroups)
	}
	uresp, got := doUpdate(t, r, m, m)
	if uresp.Diagnostics.HasError() {
		t.Fatalf("update: %v", uresp.Diagnostics)
	}
	if _, ok := gw.patches[0]["memberGroups"]; ok {
		t.Errorf("PATCH must omit memberGroups, got %v", gw.patches[0]["memberGroups"])
	}
	if got.MemberGroups != nil {
		t.Errorf("update must keep member_groups null, got %+v", got.MemberGroups)
	}
	if got := doRead(t, r, m); got.MemberGroups != nil {
		t.Errorf("read must not reflect dashboard groups, got %+v", got.MemberGroups)
	}
}

// Two groups on create: groupId/label/priority on the wire (a null label goes
// out as ""), state matches the plan, displayName never reaches state.
func TestCostCenterMemberGroupsCreateTwo(t *testing.T) {
	gw := &fakeGateway{}
	r := ccTestServer(t, gw.handler(t))
	plan := []memberGroupModel{mg(guidLower, sp("Owners"), 10), mg("/cenodia-owners", nil, 100)}

	resp, got := doCreate(t, r, ccGroupsModel(plan))
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	wire, _ := json.Marshal(gw.posts[0]["memberGroups"])
	want := `[{"groupId":"` + guidLower + `","label":"Owners","priority":10},{"groupId":"/cenodia-owners","label":"","priority":100}]`
	if string(wire) != want {
		t.Errorf("memberGroups on the wire = %s, want %s", wire, want)
	}
	if len(got.MemberGroups) != 2 || !got.MemberGroups[0].Label.Equal(types.StringValue("Owners")) ||
		!got.MemberGroups[1].Label.IsNull() || !got.MemberGroups[1].Priority.Equal(types.Int64Value(100)) {
		t.Errorf("state does not match the plan: %+v", got.MemberGroups)
	}
}

// A null priority (unknown in a real plan is resolved by the schema default)
// goes out as 100 even when the model carries none.
func TestCostCenterMemberGroupsBodyDefaultsPriority(t *testing.T) {
	g := memberGroupModel{GroupID: types.StringValue("g"), Label: types.StringNull(), Priority: types.Int64Null()}
	b := memberGroupsBodyOf([]memberGroupModel{g})
	if b == nil || (*b)[0].Priority != 100 {
		t.Fatalf("priority = %+v, want 100", b)
	}
}

// Update replaces the list; [] sends [] and reads back an empty list; create
// with [] sends [] too.
func TestCostCenterMemberGroupsReplaceAndClear(t *testing.T) {
	gw := &fakeGateway{}
	r := ccTestServer(t, gw.handler(t))

	resp, created := doCreate(t, r, ccGroupsModel([]memberGroupModel{}))
	if resp.Diagnostics.HasError() {
		t.Fatalf("create []: %v", resp.Diagnostics)
	}
	if b, _ := json.Marshal(gw.posts[0]["memberGroups"]); string(b) != "[]" {
		t.Errorf("create [] must send [], got %s", b)
	}
	if created.MemberGroups == nil || len(created.MemberGroups) != 0 {
		t.Errorf("create [] must stay an empty list, got %#v", created.MemberGroups)
	}

	first := ccGroupsModel([]memberGroupModel{mg("a", nil, 100), mg("b", sp("B"), 5)})
	_, s1 := doUpdate(t, r, created, first)
	second := ccGroupsModel([]memberGroupModel{mg("c", nil, 7)})
	uresp, s2 := doUpdate(t, r, s1, second)
	if uresp.Diagnostics.HasError() {
		t.Fatalf("update: %v", uresp.Diagnostics)
	}
	if b, _ := json.Marshal(gw.patches[1]["memberGroups"]); !strings.Contains(string(b), `"groupId":"c"`) || strings.Contains(string(b), `"a"`) {
		t.Errorf("update must send the whole new list, got %s", b)
	}
	if len(s2.MemberGroups) != 1 || s2.MemberGroups[0].GroupID.ValueString() != "c" {
		t.Errorf("state after replace = %+v", s2.MemberGroups)
	}

	cresp, s3 := doUpdate(t, r, s2, ccGroupsModel([]memberGroupModel{}))
	if cresp.Diagnostics.HasError() {
		t.Fatalf("clear: %v", cresp.Diagnostics)
	}
	if b, _ := json.Marshal(gw.patches[2]["memberGroups"]); string(b) != "[]" {
		t.Errorf("clear must send [], got %s", b)
	}
	if s3.MemberGroups == nil || len(s3.MemberGroups) != 0 {
		t.Errorf("clear must read back as an empty list, got %#v", s3.MemberGroups)
	}
	if rd := doRead(t, r, s3); rd.MemberGroups == nil || len(rd.MemberGroups) != 0 {
		t.Errorf("read after clear must stay an empty list, got %#v", rd.MemberGroups)
	}
}

// An upper-case GUID in the config is lowercased by the gateway; state keeps
// the config spelling and a refresh shows no diff.
func TestCostCenterMemberGroupsKeepConfigSpelling(t *testing.T) {
	gw := &fakeGateway{}
	r := ccTestServer(t, gw.handler(t))
	plan := ccGroupsModel([]memberGroupModel{mg("/Keep-Case", nil, 100), mg(guidUpper, sp("L"), 100)})

	resp, got := doCreate(t, r, plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	if got.MemberGroups[1].GroupID.ValueString() != guidUpper || got.MemberGroups[0].GroupID.ValueString() != "/Keep-Case" {
		t.Errorf("state must keep the config spelling, got %+v", got.MemberGroups)
	}
	if gw.groups[1]["groupId"] != guidLower {
		t.Fatalf("fake gateway should have lowercased the GUID, got %v", gw.groups[1]["groupId"])
	}
	rd := doRead(t, r, got)
	for i := range got.MemberGroups {
		if !got.MemberGroups[i].GroupID.Equal(rd.MemberGroups[i].GroupID) || !got.MemberGroups[i].Label.Equal(rd.MemberGroups[i].Label) || !got.MemberGroups[i].Priority.Equal(rd.MemberGroups[i].Priority) {
			t.Errorf("refresh drifted at %d: %+v vs %+v", i, got.MemberGroups[i], rd.MemberGroups[i])
		}
	}
}

// Entries are matched by canonical id, not index: a reordered answer keeps the
// prior order; a server-only entry is appended (drift) and a missing one dropped.
func TestMemberGroupsFromAPIMatchesByID(t *testing.T) {
	prior := []memberGroupModel{mg(guidUpper, nil, 100), mg("/b", nil, 100), mg("/gone", nil, 100)}
	api := []memberGroupAPI{{GroupID: "/new", Priority: 3}, {GroupID: "/b", Label: sp("B"), Priority: 20}, {GroupID: guidLower, Priority: 1}}
	got := memberGroupsFromAPI(prior, api)
	ids := []string{}
	for _, g := range got {
		ids = append(ids, g.GroupID.ValueString())
	}
	if strings.Join(ids, ",") != guidUpper+",/b,/new" {
		t.Fatalf("order/ids = %v", ids)
	}
	if !got[1].Label.Equal(types.StringValue("B")) || !got[1].Priority.Equal(types.Int64Value(20)) {
		t.Errorf("fields must come from the matching entry, got %+v", got[1])
	}
}

// displayName is answer-only: it is never sent, and an answer that carries it
// leaves no trace in state (even for a group without a label).
func TestCostCenterMemberGroupsIgnoresDisplayName(t *testing.T) {
	gw := &fakeGateway{}
	r := ccTestServer(t, gw.handler(t))
	_, got := doCreate(t, r, ccGroupsModel([]memberGroupModel{mg("g1", nil, 100)}))
	if !got.MemberGroups[0].Label.IsNull() {
		t.Errorf("label must stay null, got %v", got.MemberGroups[0].Label)
	}
	if _, uresp := doUpdate(t, r, got, got); len(uresp.MemberGroups) != 1 {
		t.Fatalf("update: %+v", uresp.MemberGroups)
	}
	for _, body := range append(append([]map[string]any{}, gw.posts...), gw.patches...) {
		b, _ := json.Marshal(body)
		if strings.Contains(string(b), "displayName") {
			t.Errorf("request body must not carry displayName: %s", b)
		}
	}
	// The fake answers with displayName "Graph name"; a Read must not surface it.
	rd := doRead(t, r, got)
	if !rd.MemberGroups[0].Label.IsNull() {
		t.Errorf("read must not turn displayName into a label, got %v", rd.MemberGroups[0].Label)
	}
}

// A gateway older than 1.26.1 answers without memberGroups: a clear error on
// create (state kept, so the budget is not orphaned) and on update (state not
// touched).
func TestCostCenterMemberGroupsOldGateway(t *testing.T) {
	gw := &fakeGateway{omitField: true}
	r := ccTestServer(t, gw.handler(t))
	plan := ccGroupsModel([]memberGroupModel{mg("g1", nil, 100)})

	resp, _ := doCreate(t, r, plan)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "gateway >= 1.26.1") {
		t.Fatalf("create must fail with the version hint, got %v", resp.Diagnostics)
	}
	var kept costCenterResourceModel
	if d := resp.State.Get(context.Background(), &kept); d.HasError() {
		t.Fatalf("saved state unreadable: %v", d)
	}
	if kept.ID.ValueString() != "budget_1" || kept.MemberGroups != nil {
		t.Errorf("create must keep the created budget in state with member_groups null, got id %q groups %#v", kept.ID.ValueString(), kept.MemberGroups)
	}

	// Update: the other fields were applied, so state records them; the groups
	// stay as stored (null here), not what the old gateway ignored.
	prior := ccGroupsModel(nil)
	prior.Name = types.StringValue("before")
	uplan := ccGroupsModel([]memberGroupModel{mg("g1", nil, 100)})
	uresp, _ := doUpdate(t, r, prior, uplan)
	if !uresp.Diagnostics.HasError() || !strings.Contains(uresp.Diagnostics.Errors()[0].Detail(), "gateway >= 1.26.1") {
		t.Fatalf("update must fail with the version hint, got %v", uresp.Diagnostics)
	}
	var after costCenterResourceModel
	if d := uresp.State.Get(context.Background(), &after); d.HasError() {
		t.Fatalf("saved state unreadable: %v", d)
	}
	if after.Name.ValueString() != "cc" || after.MemberGroups != nil {
		t.Errorf("update must record the applied fields and keep the stored groups, got name %q groups %#v", after.Name.ValueString(), after.MemberGroups)
	}

	// Managed empty on an old gateway is fine (nothing to echo).
	if resp, _ := doCreate(t, r, ccGroupsModel([]memberGroupModel{})); resp.Diagnostics.HasError() {
		t.Errorf("an empty managed list must work on an old gateway: %v", resp.Diagnostics)
	}
}

func groupList(t *testing.T, groups []memberGroupModel) types.List {
	t.Helper()
	ot := ccTestSchema(t).Schema.Attributes["member_groups"].GetType().(interface{ ElementType() attr.Type }).ElementType()
	l, d := types.ListValueFrom(context.Background(), ot, groups)
	if d.HasError() {
		t.Fatalf("list: %v", d)
	}
	return l
}

func TestMemberGroupsValidate(t *testing.T) {
	many := make([]memberGroupModel, 51)
	for i := range many {
		many[i] = mg(strings.Repeat("g", 1)+string(rune('A'+i/26))+string(rune('a'+i%26)), nil, 100)
	}
	unknownID := memberGroupModel{GroupID: types.StringUnknown(), Label: types.StringNull(), Priority: types.Int64Value(100)}
	tests := []struct {
		name   string
		groups []memberGroupModel
		want   string // "" = valid
	}{
		{"valid", []memberGroupModel{mg(guidLower, sp("L"), 1), mg("/x", nil, 1000)}, ""},
		{"empty list valid", []memberGroupModel{}, ""},
		{"blank id", []memberGroupModel{mg("   ", nil, 100)}, "must not be blank"},
		{"empty id", []memberGroupModel{mg("", nil, 100)}, "must not be blank"},
		{"leading whitespace", []memberGroupModel{mg(" g", nil, 100)}, "whitespace"},
		{"trailing whitespace", []memberGroupModel{mg("g ", nil, 100)}, "whitespace"},
		{"id 256 ok", []memberGroupModel{mg(strings.Repeat("a", 256), nil, 100)}, ""},
		{"id too long", []memberGroupModel{mg(strings.Repeat("a", 257), nil, 100)}, "at most 256"},
		{"label 200 ok", []memberGroupModel{mg("g", sp(strings.Repeat("a", 200)), 100)}, ""},
		{"label leading whitespace", []memberGroupModel{mg("g", sp(" L"), 100)}, "label must not start or end with whitespace"},
		{"label trailing whitespace", []memberGroupModel{mg("g", sp("L "), 100)}, "label must not start or end with whitespace"},
		{"label whitespace only", []memberGroupModel{mg("g", sp("  "), 100)}, "label must not start or end with whitespace"},
		{"empty label ok", []memberGroupModel{mg("g", sp(""), 100)}, ""},
		{"label 150 non-ASCII runes ok", []memberGroupModel{mg("g", sp(strings.Repeat("ä", 150)), 100)}, ""},
		{"label 201 runes", []memberGroupModel{mg("g", sp(strings.Repeat("ä", 201)), 100)}, "at most 200"},
		{"id 200 non-ASCII runes ok", []memberGroupModel{mg(strings.Repeat("ä", 200), nil, 100)}, ""},
		{"id 257 runes", []memberGroupModel{mg(strings.Repeat("ä", 257), nil, 100)}, "at most 256"},
		{"label too long", []memberGroupModel{mg("g", sp(strings.Repeat("a", 201)), 100)}, "at most 200"},
		{"duplicate", []memberGroupModel{mg("/a", nil, 100), mg("/a", nil, 100)}, "duplicates"},
		{"duplicate GUID by case", []memberGroupModel{mg(guidUpper, nil, 100), mg(guidLower, nil, 100)}, "duplicates"},
		{"non-GUID differing by case is distinct", []memberGroupModel{mg("/A", nil, 100), mg("/a", nil, 100)}, ""},
		{"50 entries ok", many[:50], ""},
		{"51 entries", many, "at most 50"},
		{"priority 0", []memberGroupModel{mg("g", nil, 0)}, "between 1 and 1000"},
		{"priority 1001", []memberGroupModel{mg("g", nil, 1001)}, "between 1 and 1000"},
		{"unknown id skipped", []memberGroupModel{unknownID, unknownID}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msgs := validateMemberGroups(context.Background(), groupList(t, tc.groups))
			joined := strings.Join(msgs, "; ")
			if tc.want == "" && joined != "" {
				t.Errorf("unexpected errors: %s", joined)
			}
			if tc.want != "" && !strings.Contains(joined, tc.want) {
				t.Errorf("errors = %q, want it to contain %q", joined, tc.want)
			}
		})
	}
	if msgs := validateMemberGroups(context.Background(), types.ListNull(groupList(t, nil).ElementType(context.Background()))); len(msgs) != 0 {
		t.Errorf("null list must be valid: %v", msgs)
	}
	if msgs := validateMemberGroups(context.Background(), types.ListUnknown(groupList(t, nil).ElementType(context.Background()))); len(msgs) != 0 {
		t.Errorf("unknown list must be skipped: %v", msgs)
	}
}

// The check is wired into ValidateConfig on the member_groups attribute.
func TestCostCenterValidateConfigMemberGroups(t *testing.T) {
	m := ccGroupsModel([]memberGroupModel{mg("/a", nil, 100), mg("/a", nil, 100)})
	st := ccState(t, m)
	req := resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: st.Schema, Raw: st.Raw}}
	resp := &resource.ValidateConfigResponse{}
	(&costCenterResource{}).ValidateConfig(context.Background(), req, resp)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "duplicates") {
		t.Fatalf("expected a duplicate error, got %v", resp.Diagnostics)
	}
}

// The gateway trims labels (and stores a blank one as absent). Terraform
// re-runs ValidateConfig with the known value at apply, so an untrimmed label
// is refused before any request in practice; this guards the reflection helper
// as a backstop, so that such a label never makes the result differ from the plan.
func TestCostCenterMemberGroupsUntrimmedLabelAtApply(t *testing.T) {
	gw := &fakeGateway{}
	r := ccTestServer(t, gw.handler(t))
	plan := ccGroupsModel([]memberGroupModel{mg("g1", sp(" Team "), 100), mg("g2", sp("   "), 100)})
	resp, got := doCreate(t, r, plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	for i, want := range []string{" Team ", "   "} {
		if !got.MemberGroups[i].Label.Equal(types.StringValue(want)) {
			t.Errorf("entry %d label = %v, want the planned %q kept", i, got.MemberGroups[i].Label, want)
		}
	}
}

// Read sees the gateway change a priority and a label of a managed group.
func TestCostCenterMemberGroupsReadShowsDrift(t *testing.T) {
	gw := &fakeGateway{groups: []map[string]any{{"groupId": "g1", "priority": float64(7), "label": "Changed"}}}
	r := ccTestServer(t, gw.handler(t))
	got := doRead(t, r, ccGroupsModel([]memberGroupModel{mg("g1", sp("Old"), 100)}))
	g := got.MemberGroups[0]
	if !g.Label.Equal(types.StringValue("Changed")) || !g.Priority.Equal(types.Int64Value(7)) {
		t.Errorf("read must reflect the drifted label and priority, got %+v", g)
	}
}

// import leaves member_groups empty-but-managed so the next Read reflects the
// gateway's groups instead of leaving them invisible.
func TestCostCenterImportThenReadReflectsGroups(t *testing.T) {
	gw := &fakeGateway{groups: []map[string]any{{"groupId": "/dash", "priority": float64(5), "label": "D"}}}
	r := ccTestServer(t, gw.handler(t))
	st := tfsdk.State{Schema: ccTestSchema(t).Schema}
	st.Raw = ccState(t, costCenterResourceModel{FallbackChain: types.ListNull(types.StringType)}).Raw // all-null object
	iresp := &resource.ImportStateResponse{State: st}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "budget_1"}, iresp)
	if iresp.Diagnostics.HasError() {
		t.Fatalf("import: %v", iresp.Diagnostics)
	}
	var imported costCenterResourceModel
	if d := iresp.State.Get(context.Background(), &imported); d.HasError() {
		t.Fatalf("get imported: %v", d)
	}
	if imported.MemberGroups == nil || len(imported.MemberGroups) != 0 {
		t.Fatalf("import must set member_groups to an empty list, got %#v", imported.MemberGroups)
	}
	got := doRead(t, r, imported)
	if len(got.MemberGroups) != 1 || got.MemberGroups[0].GroupID.ValueString() != "/dash" {
		t.Errorf("read after import must reflect the gateway's groups, got %+v", got.MemberGroups)
	}
}
