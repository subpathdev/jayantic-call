package notestools

import (
	"strings"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
)

func TestCatalogue(t *testing.T) {
	writes := map[string]bool{
		"list_tasks": false, "search_notes": false, "read_note": false, "list_unclosed_days": false,
		"add_task": true, "update_task": true,
	}
	defs := Catalogue()
	if len(defs) != len(writes) {
		t.Fatalf("%d tools, want %d: a new tool must be classed here", len(defs), len(writes))
	}
	for _, d := range defs {
		w, ok := writes[d.Name().String()]
		if !ok || w != d.Write() {
			t.Errorf("%s: write = %v, listed = %v", d.Name(), d.Write(), ok)
		}
		if d.Endpoint().String() != EndpointName {
			t.Errorf("%s: endpoint %s", d.Name(), d.Endpoint())
		}
	}
}

func TestReadback(t *testing.T) {
	tests := []struct {
		name, tool, lang, args string
		want                   string // "" means refused
	}{
		{"add", "add_task", "de", `{"description":"Müll rausbringen","due":"2026-12-28"}`,
			"Soll ich die Aufgabe „Müll rausbringen“ anlegen, fällig am 28.12.2026?"},
		{"add with everything", "add_task", "de",
			`{"description":"Backup prüfen","due":"2026-12-31","scheduled":"2026-12-29","priority":"high","tags":["homelab"],"id":"","depends_on":[]}`,
			"Soll ich die Aufgabe „Backup prüfen“ anlegen, fällig am 31.12.2026, geplant für den 29.12.2026, Priorität hoch, Tag homelab?"},
		{"add english", "add_task", "en", `{"description":"Buy milk","due":"2026-12-28","tags":null}`,
			"Shall I add the task “Buy milk”, due 28 December 2026?"},
		{"add without due", "add_task", "de", `{"description":"x"}`, ""},
		{"add empty", "add_task", "de", `{"description":" ","due":"2026-12-28"}`, ""},
		{"add two lines", "add_task", "de", `{"description":"a\nb","due":"2026-12-28"}`, ""},
		{"add invisible character", "add_task", "de", `{"description":"a\u200bb","due":"2026-12-28"}`, ""},
		{"add too long", "add_task", "de", `{"description":"` + strings.Repeat("ä", maxDescription+1) + `","due":"2026-12-28"}`, ""},
		{"add with id", "add_task", "de", `{"description":"x","due":"2026-12-28","id":"a"}`, ""},
		{"add with dependency", "add_task", "de", `{"description":"x","due":"2026-12-28","depends_on":["a"]}`, ""},
		{"add odd tag", "add_task", "de", `{"description":"x","due":"2026-12-28","tags":["a b"]}`, ""},
		{"add unknown priority", "add_task", "de", `{"description":"x","due":"2026-12-28","priority":"urgent"}`, ""},
		{"add unknown field", "add_task", "de", `{"description":"x","due":"2026-12-28","path":"a.md"}`, ""},

		{"tick", "update_task", "de", `{"path":"a.md","line":3,"current":"[[Projects/Jayantic|Jayantic]] testen","status":"done"}`,
			"Bei der Aufgabe „Jayantic testen“: Soll ich sie als erledigt abhaken?"},
		{"move and lower", "update_task", "de", `{"path":"a.md","line":3,"current":"[Doku](https://x.example) lesen","due":"2027-01-02","priority":"low"}`,
			"Bei der Aufgabe „Doku lesen“: Soll ich die Fälligkeit auf den 2.1.2027 setzen und die Priorität auf niedrig setzen?"},
		{"cancel english", "update_task", "en", `{"path":"a.md","line":3,"current":"x","status":"cancelled"}`,
			"For the task “x”: shall I cancel it?"},
		{"remove priority", "update_task", "de", `{"path":"a.md","line":3,"current":"x","priority":""}`,
			"Bei der Aufgabe „x“: Soll ich die Priorität entfernen?"},
		{"nothing to change", "update_task", "de", `{"path":"a.md","line":3,"current":"x"}`, ""},
		{"no path", "update_task", "de", `{"line":3,"current":"x","status":"done"}`, ""},
		{"no current", "update_task", "de", `{"path":"a.md","line":3,"status":"done"}`, ""},
		{"unknown status", "update_task", "de", `{"path":"a.md","line":3,"current":"x","status":"gone"}`, ""},
		{"dependencies", "update_task", "de", `{"path":"a.md","line":3,"current":"x","status":"done","depends_on":[]}`, ""},
		{"bad date", "update_task", "de", `{"path":"a.md","line":3,"current":"x","due":"morgen"}`, ""},
	}
	defs := map[string]call.ToolDef{}
	for _, d := range Catalogue() {
		defs[d.Name().String()] = d
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lang, err := call.ParseLanguage(tt.lang)
			if err != nil {
				t.Fatal(err)
			}
			args, err := call.ParseToolArgs([]byte(tt.args))
			if err != nil {
				t.Fatal(err)
			}
			got, err := defs[tt.tool].Readback(lang, args)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("accepted: %q", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v\nwant %q", got, err, tt.want)
			}
		})
	}
}

func TestReadToolsHaveNoReadback(t *testing.T) {
	lang, _ := call.ParseLanguage("de")
	args, _ := call.ParseToolArgs(nil)
	for _, d := range Catalogue() {
		if d.Write() {
			continue
		}
		if _, err := d.Readback(lang, args); err == nil {
			t.Errorf("%s: a read tool returned a read-back", d.Name())
		}
	}
}
