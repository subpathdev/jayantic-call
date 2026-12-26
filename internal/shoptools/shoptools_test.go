package shoptools

import (
	"strings"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
)

func lang(t *testing.T, s string) call.Language {
	t.Helper()
	l, err := call.ParseLanguage(s)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func def(t *testing.T, name string) call.ToolDef {
	t.Helper()
	for _, d := range Catalogue() {
		if d.Name().String() == name {
			return d
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func TestCatalogue(t *testing.T) {
	write := map[string]bool{"list_items": false, "list_categories": false, "add_items": true, "check_items": true, "update_items": true, "remove_items": true}
	got := map[string]bool{}
	for _, d := range Catalogue() {
		got[d.Name().String()] = d.Write()
		if d.Endpoint().String() != "shopping" {
			t.Errorf("%s: endpoint %s", d.Name(), d.Endpoint())
		}
	}
	for n, w := range write {
		if g, ok := got[n]; !ok || g != w {
			t.Errorf("%s: write = %v (present %v), want %v", n, g, ok, w)
		}
	}
	for _, n := range []string{"clear_bought", "save_category", "rename_category", "merge_categories", "delete_category", "remove_category_name"} {
		if _, ok := got[n]; ok {
			t.Errorf("%s must stay out of v1", n)
		}
	}
}

func TestReadback(t *testing.T) {
	tests := []struct {
		name, tool, lang, args, want string
	}{
		{"add one", "add_items", "de", `{"items":[{"name":"Milch"}]}`, "Soll ich Milch auf die Einkaufsliste setzen?"},
		{"add with quantity", "add_items", "de", `{"items":[{"name":"Butter","quantity":"2 Packungen"}]}`, "Soll ich 2 Packungen Butter auf die Einkaufsliste setzen?"},
		{"add two", "add_items", "de", `{"items":[{"name":"Brot"},{"name":"Eier","quantity":"10"}]}`, "Soll ich Brot und 10 Eier auf die Einkaufsliste setzen?"},
		{"add three", "add_items", "de", `{"items":[{"name":"A"},{"name":"B"},{"name":"C"}]}`, "Soll ich A, B und C auf die Einkaufsliste setzen?"},
		{"add with category and day", "add_items", "de", `{"items":[{"name":"Zahnpasta","category":"Drogerie","buy_on":"2026-12-28"}]}`,
			"Soll ich Zahnpasta (Kategorie Drogerie, für den 28.12.2026) auf die Einkaufsliste setzen?"},
		{"add private", "add_items", "de", `{"items":[{"name":"Geschenk","private":true}]}`, "Soll ich Geschenk (privat) auf die Einkaufsliste setzen?"},
		{"add english", "add_items", "en", `{"items":[{"name":"Milk","quantity":"2"},{"name":"Bread"}]}`, "Shall I add 2 Milk and Bread to the shopping list?"},
		{"check", "check_items", "de", `{"names":["Milch","Brot"]}`, "Soll ich Milch und Brot als gekauft abhaken?"},
		{"remove", "remove_items", "de", `{"names":["Milch"]}`, "Soll ich Milch von der Einkaufsliste löschen?"},
		{"remove english", "remove_items", "en", `{"names":["Milk"]}`, "Shall I delete Milk from the shopping list?"},
		{"update quantity", "update_items", "de", `{"names":["Butter"],"quantity":"3"}`, "Soll ich bei Butter die Menge auf 3 setzen?"},
		{"update two fields", "update_items", "de", `{"names":["Butter"],"quantity":"3","category":"Supermarkt"}`, "Soll ich bei Butter die Menge auf 3 setzen und die Kategorie auf Supermarkt setzen?"},
		{"update clears the date", "update_items", "de", `{"names":["Butter"],"buy_on":""}`, "Soll ich bei Butter den Termin entfernen?"},
		{"update undo a tick", "update_items", "de", `{"names":["Milch"],"bought":false}`, "Soll ich Milch wieder auf die Einkaufsliste setzen?"},
		{"update tick", "update_items", "de", `{"names":["Milch"],"bought":true}`, "Soll ich Milch als gekauft abhaken?"},
		{"control characters are not spoken", "add_items", "de", "{\"items\":[{\"name\":\"Milch\\n\\u0007  fett\"}]}", "Soll ich Milch fett auf die Einkaufsliste setzen?"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args, err := call.ParseToolArgs([]byte(tt.args))
			if err != nil {
				t.Fatal(err)
			}
			got, err := def(t, tt.tool).Readback(lang(t, tt.lang), args)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestReadbackRefusesWhatItCannotRead(t *testing.T) {
	nine := `{"names":["a","b","c","d","e","f","g","h","i"]}`
	tests := []struct{ tool, args string }{
		{"add_items", `{}`},
		{"add_items", `{"items":[]}`},
		{"add_items", `{"items":[{"name":""}]}`},
		{"add_items", `{"items":[{"name":"Milch","color":"weiß"}]}`}, // a field that would run unread
		{"add_items", `{"items":[{"name":"Milch","buy_on":"morgen"}]}`},
		{"check_items", `{"names":[]}`},
		{"check_items", nine},
		{"remove_items", nine},
		{"remove_items", `{"names":[" "]}`},
		{"remove_items", `{"names":["Milch"],"all":true}`},
		{"update_items", `{"names":["Milch"]}`},
		{"update_items", `{"names":["Milch"],"bought":true,"quantity":"2"}`},
		{"update_items", `{"quantity":"2"}`},
	}
	for _, tt := range tests {
		args, err := call.ParseToolArgs([]byte(tt.args))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := def(t, tt.tool).Readback(lang(t, "de"), args); err == nil {
			t.Errorf("%s %s read back as %q", tt.tool, tt.args, got)
		}
	}
	if _, err := def(t, "list_items").Readback(lang(t, "de"), call.ToolArgs{}); err == nil {
		t.Error("a read tool has a read-back")
	}
}

func TestReadbackNamesEveryItem(t *testing.T) {
	args, _ := call.ParseToolArgs([]byte(`{"items":[{"name":"A"},{"name":"B"},{"name":"C"},{"name":"D"},{"name":"E"},{"name":"F"},{"name":"G"},{"name":"H"}]}`))
	got, err := def(t, "add_items").Readback(lang(t, "de"), args)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range strings.Split("A B C D E F G H", " ") {
		if !strings.Contains(got, n) {
			t.Errorf("%q does not name %s", got, n)
		}
	}
}
