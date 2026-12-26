// Package shoptools is the call service's catalogue entry for the shopping list MCP server
// (subpathdev/shopping): which of its tools a call may use, which of them change the list, and the
// question the service speaks before a change. It knows the argument shapes of those tools; it knows
// nothing about MCP or HTTP.
//
// Not in the catalogue on purpose: clear_bought (archives every bought item at once: too much for one
// spoken yes) and the category tools save_category, rename_category, merge_categories,
// delete_category and remove_category_name (rare, structural, and hard to read back in a sentence;
// the web app is the place for them).
package shoptools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// EndpointName is the name of the shopping endpoint in the allow-list and in the configuration.
const EndpointName = "shopping"

// maxReadback is the most items one question lists: the user must hear everything they approve.
const maxReadback = 8

// Catalogue returns the shopping tools of the call service.
func Catalogue() []call.ToolDef {
	ep := mustEndpoint()
	return []call.ToolDef{
		read{base{"list_items", ep, "List the shopping list: open items by category, with quantity and due date. Read-only. Pass language=de."}},
		read{base{"list_categories", ep, "List the known shop categories. Read-only. Pass language=de."}},
		addItems{base{"add_items", ep, "Add items to the shopping list, several in one call (name, optional quantity). Set category or buy_on only if the user said it; never invent a category. A name already on the list is not added twice."}},
		checkItems{base{"check_items", ep, "Tick items off the shopping list as bought, by name, several in one call."}},
		removeItems{base{"remove_items", ep, "Delete items from the shopping list by name, several in one call."}},
		updateItems{base{"update_items", ep, "Change quantity, category or buy_on of items by name, or bought=false to put a ticked item back on the list."}},
	}
}

// Names are the tool names of the catalogue, for the metrics.
func Names() []call.ToolName {
	var out []call.ToolName
	for _, d := range Catalogue() {
		out = append(out, d.Name())
	}
	return out
}

func mustEndpoint() call.Endpoint {
	e, err := call.ParseEndpoint(EndpointName)
	if err != nil {
		panic(err)
	}
	return e
}

type base struct {
	name string
	ep   call.Endpoint
	desc string
}

func (b base) Name() call.ToolName {
	n, err := call.ParseToolName(b.name)
	if err != nil {
		panic(err)
	}
	return n
}
func (b base) Endpoint() call.Endpoint { return b.ep }
func (b base) Description() string     { return b.desc }

// read tools change nothing and are never read back.
type read struct{ base }

func (read) Write() bool { return false }
func (read) Readback(call.Language, call.ToolArgs) (string, error) {
	return "", errors.New("a read tool has no read-back")
}

// decode reads the arguments strictly: a field the service cannot read back is an error, so what is
// spoken is what runs.
func decode(args call.ToolArgs, v any) error {
	dec := json.NewDecoder(bytes.NewReader(args.JSON()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("arguments: %w", err)
	}
	return nil
}

// --- add_items ---

type addItems struct{ base }

func (addItems) Write() bool { return true }

type addArgs struct {
	Items []struct {
		Name     string `json:"name"`
		Quantity string `json:"quantity"`
		Category string `json:"category"`
		BuyOn    string `json:"buy_on"`
		Private  bool   `json:"private"`
	} `json:"items"`
}

func (addItems) Readback(lang call.Language, args call.ToolArgs) (string, error) {
	var a addArgs
	if err := decode(args, &a); err != nil {
		return "", err
	}
	if len(a.Items) == 0 || len(a.Items) > maxReadback {
		return "", fmt.Errorf("between 1 and %d items per call", maxReadback)
	}
	de := lang.String() == "de"
	var items []string
	for _, it := range a.Items {
		name := clean(it.Name)
		if name == "" {
			return "", errors.New("an item has no name")
		}
		var extras []string
		if c := clean(it.Category); c != "" {
			extras = append(extras, pick(de, "Kategorie ", "category ")+c)
		}
		if d, err := day(de, it.BuyOn); err != nil {
			return "", err
		} else if d != "" {
			extras = append(extras, d)
		}
		if it.Private {
			extras = append(extras, pick(de, "privat", "private"))
		}
		items = append(items, withQuantity(clean(it.Quantity), name, extras))
	}
	list := join(de, items)
	if de {
		return "Soll ich " + list + " auf die Einkaufsliste setzen?", nil
	}
	return "Shall I add " + list + " to the shopping list?", nil
}

// --- check_items, remove_items ---

type namesArgs struct {
	Names []string `json:"names"`
}

func readNames(args call.ToolArgs) ([]string, error) {
	var a namesArgs
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	return cleanNames(a.Names)
}

func cleanNames(in []string) ([]string, error) {
	if len(in) == 0 || len(in) > maxReadback {
		return nil, fmt.Errorf("between 1 and %d names per call", maxReadback)
	}
	var out []string
	for _, n := range in {
		n = clean(n)
		if n == "" {
			return nil, errors.New("a name is empty")
		}
		out = append(out, n)
	}
	return out, nil
}

type checkItems struct{ base }

func (checkItems) Write() bool { return true }
func (checkItems) Readback(lang call.Language, args call.ToolArgs) (string, error) {
	names, err := readNames(args)
	if err != nil {
		return "", err
	}
	de := lang.String() == "de"
	if de {
		return "Soll ich " + join(de, names) + " als gekauft abhaken?", nil
	}
	return "Shall I tick off " + join(de, names) + " as bought?", nil
}

type removeItems struct{ base }

func (removeItems) Write() bool { return true }
func (removeItems) Readback(lang call.Language, args call.ToolArgs) (string, error) {
	names, err := readNames(args)
	if err != nil {
		return "", err
	}
	de := lang.String() == "de"
	if de {
		return "Soll ich " + join(de, names) + " von der Einkaufsliste löschen?", nil
	}
	return "Shall I delete " + join(de, names) + " from the shopping list?", nil
}

// --- update_items ---

type updateItems struct{ base }

func (updateItems) Write() bool { return true }

type updateArgs struct {
	Names    []string `json:"names"`
	Category *string  `json:"category"`
	BuyOn    *string  `json:"buy_on"`
	Quantity *string  `json:"quantity"`
	Bought   *bool    `json:"bought"`
	Private  *bool    `json:"private"`
}

func (updateItems) Readback(lang call.Language, args call.ToolArgs) (string, error) {
	var a updateArgs
	if err := decode(args, &a); err != nil {
		return "", err
	}
	names, err := cleanNames(a.Names)
	if err != nil {
		return "", err
	}
	de := lang.String() == "de"
	var changes []string
	add := func(deText, enText string) { changes = append(changes, pick(de, deText, enText)) }
	if a.Quantity != nil {
		if q := clean(*a.Quantity); q != "" {
			add("die Menge auf "+q+" setzen", "set the quantity to "+q)
		} else {
			add("die Menge entfernen", "remove the quantity")
		}
	}
	if a.Category != nil {
		if c := clean(*a.Category); c != "" {
			add("die Kategorie auf "+c+" setzen", "set the category to "+c)
		} else {
			add("die Kategorie entfernen", "remove the category")
		}
	}
	if a.BuyOn != nil {
		d, err := day(de, *a.BuyOn)
		if err != nil {
			return "", err
		}
		if d != "" {
			add("den Termin auf "+strings.TrimPrefix(d, "für ")+" setzen", "set the date to "+strings.TrimPrefix(d, "for "))
		} else {
			add("den Termin entfernen", "remove the date")
		}
	}
	if a.Private != nil {
		if *a.Private {
			add("auf privat stellen", "make it private")
		} else {
			add("für alle sichtbar machen", "show to everyone")
		}
	}
	list := join(de, names)
	switch {
	case a.Bought != nil && len(changes) == 0:
		if *a.Bought {
			return pick(de, "Soll ich "+list+" als gekauft abhaken?", "Shall I tick off "+list+" as bought?"), nil
		}
		return pick(de, "Soll ich "+list+" wieder auf die Einkaufsliste setzen?", "Shall I put "+list+" back on the shopping list?"), nil
	case len(changes) == 0:
		return "", errors.New("nothing to change")
	case a.Bought != nil:
		return "", errors.New("change the status and the details in separate calls")
	}
	return pick(de, "Soll ich bei "+list+" "+join(de, changes)+"?", "Shall I "+join(false, changes)+" for "+list+"?"), nil
}

// --- helpers ---

func pick(de bool, german, english string) string {
	if de {
		return german
	}
	return english
}

// clean makes text from the model safe to speak: no control characters, one line, at most 80 runes.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}

// withQuantity puts the quantity before the name ("2 Packungen Butter") and the extras after it.
func withQuantity(qty, name string, extras []string) string {
	if qty != "" {
		name = qty + " " + name
	}
	if len(extras) > 0 {
		name += " (" + strings.Join(extras, ", ") + ")"
	}
	return name
}

func join(de bool, parts []string) string {
	and := pick(de, " und ", " and ")
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + and + parts[len(parts)-1]
}

// day reads a YYYY-MM-DD date and says it the way it is spoken ("für den 28.12."); "" stays "".
func day(de bool, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return "", fmt.Errorf("date %q is not YYYY-MM-DD", clean(s))
	}
	if de {
		return "für den " + t.Format("2.1.2006"), nil
	}
	return "for " + t.Format("2 January 2006"), nil
}
