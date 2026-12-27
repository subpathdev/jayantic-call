package call_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
)

func subj(t *testing.T, s string) call.Subject {
	t.Helper()
	v, err := call.ParseSubject(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func de(t *testing.T) call.Language {
	t.Helper()
	l, err := call.ParseLanguage("de")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func catalogue() []call.ToolDef {
	return []call.ToolDef{
		calltest.Def{Tool: "list_items", Group: "shopping"},
		calltest.Def{Tool: "add_items", Group: "shopping", IsWrite: true, ReadbackText: "Soll ich Milch auf die Liste setzen?"},
		calltest.Def{Tool: "add_note", Group: "notes", IsWrite: true, ReadbackText: "Notiz?"},
	}
}

func newToolbox(t *testing.T, rules ...call.ToolRule) (call.ToolRunner, *calltest.Backend, *calltest.Backend) {
	t.Helper()
	shop := &calltest.Backend{
		Specs:   []call.ToolSpec{calltest.Spec("list_items", "List"), calltest.Spec("add_items", "Add"), calltest.Spec("clear_bought", "Clear")},
		Results: map[string]call.ToolResult{"list_items": call.NewToolResult("Milch", false), "add_items": call.NewToolResult("ok", false)},
	}
	notes := &calltest.Backend{Specs: []call.ToolSpec{calltest.Spec("add_note", "Note")}, Results: map[string]call.ToolResult{"add_note": call.NewToolResult("ok", false)}}
	shopEp, _ := call.ParseEndpoint("shopping")
	notesEp, _ := call.ParseEndpoint("notes")
	tb, err := call.NewToolbox(call.ToolboxConfig{
		Catalogue: catalogue(),
		Backends:  map[call.Endpoint]call.ToolBackend{shopEp: shop, notesEp: notes},
		Rules:     rules,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tb, shop, notes
}

func names(specs []call.ToolSpec) []string {
	var out []string
	for _, s := range specs {
		out = append(out, s.Name.String())
	}
	return out
}

func TestToolboxAllowList(t *testing.T) {
	jan, partner, stranger := subj(t, "jan"), subj(t, "partner"), subj(t, "stranger")
	tb, _, _ := newToolbox(t,
		call.ToolRule{Subject: jan, Grants: []string{"*"}},
		call.ToolRule{Subject: partner, Grants: []string{"list_items", "add_items"}},
	)
	tests := []struct {
		name    string
		subject call.Subject
		tool    string
		want    bool
	}{
		{"jan wildcard, shopping", jan, "add_items", true},
		{"jan wildcard, notes", jan, "add_note", true},
		{"partner listed tool", partner, "list_items", true},
		{"partner listed write tool", partner, "add_items", true},
		{"partner other endpoint", partner, "add_note", false},
		{"stranger has no rule", stranger, "list_items", false},
		{"unknown tool", jan, "delete_everything", false},
		{"in the server's list but not in the catalogue", jan, "clear_bought", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tb.Plan(context.Background(), tt.subject, de(t), calltest.Call("c1", tt.tool, `{}`))
			if got := err == nil; got != tt.want {
				t.Errorf("allowed = %v (%v), want %v", got, err, tt.want)
			}
			if err != nil && !errors.Is(err, call.ErrToolDenied) {
				t.Errorf("error %v does not wrap ErrToolDenied", err)
			}
		})
	}
}

func TestToolboxGrantForms(t *testing.T) {
	a := subj(t, "a")
	for grant, want := range map[string][]string{
		"shopping":   {"add_items", "list_items"},
		"list_items": {"list_items"},
		"*":          {"add_items", "list_items", "add_note"},
	} {
		tb, _, _ := newToolbox(t, call.ToolRule{Subject: a, Grants: []string{grant}})
		specs, err := tb.Tools(context.Background(), calltest.Caller(a.String()))
		if err != nil {
			t.Fatal(err)
		}
		got := names(specs)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("grant %q offers %v, want %v", grant, got, want)
		}
	}
}

func TestToolboxDefaultDenyOffersNothing(t *testing.T) {
	tb, shop, _ := newToolbox(t)
	specs, err := tb.Tools(context.Background(), calltest.Caller("nobody"))
	if err != nil || len(specs) != 0 {
		t.Errorf("specs %v err %v", specs, err)
	}
	if _, err := tb.Run(context.Background(), calltest.Caller("nobody"), calltest.Call("c", "list_items", `{}`), call.Approval{}); !errors.Is(err, call.ErrToolDenied) {
		t.Errorf("err = %v", err)
	}
	if len(shop.Calls()) != 0 {
		t.Error("the backend was called for a person without rights")
	}
}

func TestToolboxRejectsUnknownGrants(t *testing.T) {
	for _, g := range []string{"shoping", "list_item", "", "SHOPPING"} {
		_, err := call.NewToolbox(call.ToolboxConfig{Catalogue: catalogue(), Rules: []call.ToolRule{{Subject: subj(t, "a"), Grants: []string{g}}}})
		if err == nil {
			t.Errorf("grant %q accepted", g)
		}
	}
	if _, err := call.NewToolbox(call.ToolboxConfig{Catalogue: []call.ToolDef{calltest.Def{Tool: "a", Group: "x"}, calltest.Def{Tool: "a", Group: "x"}}}); err == nil {
		t.Error("duplicate catalogue entry accepted")
	}
}

func TestToolboxOffersOnlyCatalogueToolsWithCatalogueDescription(t *testing.T) {
	a := subj(t, "a")
	shop := &calltest.Backend{Specs: []call.ToolSpec{calltest.Spec("list_items", "server text"), calltest.Spec("clear_bought", "x")}}
	ep, _ := call.ParseEndpoint("shopping")
	tb, err := call.NewToolbox(call.ToolboxConfig{
		Catalogue: []call.ToolDef{calltest.Def{Tool: "list_items", Group: "shopping", Desc: "service text"}},
		Backends:  map[call.Endpoint]call.ToolBackend{ep: shop},
		Rules:     []call.ToolRule{{Subject: a, Grants: []string{"*"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	specs, _ := tb.Tools(context.Background(), calltest.Caller(a.String()))
	if len(specs) != 1 || specs[0].Name.String() != "list_items" || specs[0].Description != "service text" {
		t.Errorf("specs = %+v", specs)
	}
}

func TestToolboxListFailureKeepsOtherEndpoints(t *testing.T) {
	a := subj(t, "a")
	tb, shop, _ := newToolbox(t, call.ToolRule{Subject: a, Grants: []string{"*"}})
	shop.ListErr = errors.New("down")
	specs, err := tb.Tools(context.Background(), calltest.Caller(a.String()))
	if err == nil {
		t.Error("no error for the failed endpoint")
	}
	if got := names(specs); len(got) != 1 || got[0] != "add_note" {
		t.Errorf("specs = %v", got)
	}
}

func TestToolboxWriteNeedsApproval(t *testing.T) {
	a := subj(t, "a")
	tb, shop, _ := newToolbox(t, call.ToolRule{Subject: a, Grants: []string{"*"}})
	c := calltest.Call("c", "add_items", `{"items":[{"name":"Milch"}]}`)
	if _, err := tb.Run(context.Background(), calltest.Caller(a.String()), c, call.Approval{}); !errors.Is(err, call.ErrNotConfirmed) {
		t.Fatalf("err = %v, want ErrNotConfirmed", err)
	}
	if len(shop.Calls()) != 0 {
		t.Fatal("a write ran without a yes")
	}
}

func TestToolboxPlan(t *testing.T) {
	a := subj(t, "a")
	tb, _, _ := newToolbox(t, call.ToolRule{Subject: a, Grants: []string{"*"}})
	p, err := tb.Plan(context.Background(), a, de(t), calltest.Call("c", "add_items", `{}`))
	if err != nil || !p.Write || p.Readback != "Soll ich Milch auf die Liste setzen?" {
		t.Errorf("plan = %+v err %v", p, err)
	}
	p, err = tb.Plan(context.Background(), a, de(t), calltest.Call("c", "list_items", `{}`))
	if err != nil || p.Write || p.Readback != "" {
		t.Errorf("read plan = %+v err %v", p, err)
	}
	if _, err = tb.Plan(context.Background(), a, de(t), call.ToolCall{ID: "c", Name: calltest.Def{Tool: "list_items", Group: "shopping"}.Name()}); !errors.Is(err, call.ErrToolArgs) {
		t.Errorf("a call without arguments: %v", err)
	}
}

func TestToolValues(t *testing.T) {
	for _, s := range []string{"", "Add", "a b", "a-b", strings.Repeat("a", 65)} {
		if _, err := call.ParseToolName(s); err == nil {
			t.Errorf("tool name %q accepted", s)
		}
	}
	if _, err := call.ParseToolName("add_items2"); err != nil {
		t.Error(err)
	}
	for _, s := range []string{`[1]`, `"x"`, `nope`, `{"a":` + strings.Repeat("1", call.MaxToolArgsBytes) + `}`} {
		if _, err := call.ParseToolArgs([]byte(s)); err == nil {
			t.Errorf("arguments %.20q accepted", s)
		}
	}
	a, err := call.ParseToolArgs(nil)
	if err != nil || string(a.JSON()) != "{}" {
		t.Errorf("empty arguments: %q %v", a.JSON(), err)
	}
	a, _ = call.ParseToolArgs([]byte(`{"items":[{"name":"Milch"}]}`))
	for _, s := range []string{a.String(), strings.TrimSpace(strings.Join([]string{call.ToolArgs{}.String()}, ""))} {
		if strings.Contains(s, "Milch") {
			t.Errorf("arguments print their content: %s", s)
		}
	}
	long := call.NewToolResult(strings.Repeat("ä", call.MaxToolResultBytes), false)
	if len(long.Text()) > call.MaxToolResultBytes+30 || !strings.HasSuffix(long.Text(), "[gekürzt]") {
		t.Errorf("result not cut: %d bytes", len(long.Text()))
	}
	for _, r := range long.Text() {
		if r == '\uFFFD' {
			t.Fatal("result cut inside a character")
		}
	}
}
