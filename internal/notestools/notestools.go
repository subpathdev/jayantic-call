// Package notestools is the call service's catalogue entry for the notes MCP server
// (subpathdev/notes-mcp): which of its tools a call may use, which of them change the notes, and the
// question the service speaks before a change. It knows the argument shapes of those tools; it knows
// nothing about MCP or HTTP.
//
// Reading runs at once. The only changes are to single tasks (add_task, update_task), because only
// there can one spoken sentence say everything that will be written. Not in the catalogue on purpose:
// write_note and edit_note (a note's new text cannot be read back and approved by ear), create_note,
// set_adr_status and close_day (structural or many fields at once; use Claude or Open WebUI) and
// list_notes (the full list is long; search_notes finds notes).
//
// The notes belong to one person and the server does not look at the subject header: who may use
// these tools is decided by the service's allow-list and, again, by the gateway route.
package notestools

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/readback"
)

// EndpointName is the name of the notes endpoint in the allow-list and in the configuration.
const EndpointName = "notes"

const (
	// maxDescription is the longest task a call may add: all of it is read back.
	maxDescription = 200
	// maxSpokenTask is how much of an existing task's text is spoken to identify it.
	maxSpokenTask = 120
	// maxTags is how many tags one task may get.
	maxTags = 5
)

// Catalogue returns the notes tools of the call service.
func Catalogue() []call.ToolDef {
	ep := mustEndpoint()
	return []call.ToolDef{
		read{base{"list_tasks", ep, "List the user's open tasks for a day (default today): in progress, overdue, due, due soon and scheduled. Use it for every question about tasks or todos. Read-only."}},
		read{base{"search_notes", ep, "Search the user's notes for a plain text, ignoring case. Returns matching paths and lines. Read-only."}},
		read{base{"read_note", ep, "Read one note by its path, as search_notes returned it. Long notes are cut off. Read-only."}},
		read{base{"list_unclosed_days", ep, "List past days whose daily note still lacks steps, sleep, late meal or summary. Read-only."}},
		addTask{base{"add_task", ep, "Add one task to the user's notes. description is one line of plain text; due is a date YYYY-MM-DD, today or later: if the user named none, use today. Set scheduled, priority or tags only if the user said it."}},
		updateTask{base{"update_task", ep, "Change one task: status done, cancelled, in_progress or todo, or a new due or scheduled date or priority. Call list_tasks first in the same turn and pass path, line and the unchanged description (as current) from its result."}},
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

// --- add_task ---

type addTask struct{ base }

func (addTask) Write() bool { return true }

type addArgs struct {
	Description string   `json:"description"`
	Due         string   `json:"due"`
	Scheduled   string   `json:"scheduled"`
	Priority    string   `json:"priority"`
	Tags        []string `json:"tags"`
	// ID and DependsOn are accepted only empty: ids cannot be checked by ear.
	ID        string   `json:"id"`
	DependsOn []string `json:"depends_on"`
}

func (addTask) Readback(lang call.Language, args call.ToolArgs) (string, error) {
	var a addArgs
	if err := readback.Decode(args, &a); err != nil {
		return "", err
	}
	if a.ID != "" || len(a.DependsOn) > 0 {
		return "", errors.New("ids and dependencies cannot be set by voice")
	}
	if err := speakable(a.Description, maxDescription); err != nil {
		return "", fmt.Errorf("description: %w", err)
	}
	de := lang.String() == "de"
	due, err := readback.Date(de, a.Due)
	if err != nil {
		return "", err
	}
	if due == "" {
		return "", errors.New("a task needs a due date")
	}
	details := []string{readback.Pick(de, "fällig am ", "due ") + due}
	sched, err := readback.Date(de, a.Scheduled)
	if err != nil {
		return "", err
	}
	if sched != "" {
		details = append(details, readback.Pick(de, "geplant für den ", "scheduled ")+sched)
	}
	if a.Priority != "" {
		p, err := priority(de, a.Priority)
		if err != nil {
			return "", err
		}
		details = append(details, readback.Pick(de, "Priorität ", "priority ")+p)
	}
	if len(a.Tags) > maxTags {
		return "", fmt.Errorf("at most %d tags", maxTags)
	}
	for _, tag := range a.Tags {
		if !tagPattern.MatchString(tag) {
			return "", fmt.Errorf("tag %q is not a plain word", readback.Clean(tag))
		}
		details = append(details, "Tag "+tag)
	}
	list := strings.Join(details, ", ")
	if de {
		return "Soll ich die Aufgabe „" + a.Description + "“ anlegen, " + list + "?", nil
	}
	return "Shall I add the task “" + a.Description + "”, " + list + "?", nil
}

var tagPattern = regexp.MustCompile(`^[\p{L}\p{N}_/-]{1,40}$`)

// speakable rejects text that would be written differently from how it is spoken: too long to read
// back in full, more than one line, or holding characters that are not heard (control characters,
// invisible format characters).
func speakable(s string, max int) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("is empty")
	}
	if utf8.RuneCountInString(s) > max {
		return fmt.Errorf("is longer than %d characters", max)
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return errors.New("must be one line of plain text")
		}
	}
	return nil
}

func priority(de bool, p string) (string, error) {
	names := map[string][2]string{
		"highest": {"höchste", "highest"},
		"high":    {"hoch", "high"},
		"medium":  {"mittel", "medium"},
		"low":     {"niedrig", "low"},
		"lowest":  {"niedrigste", "lowest"},
	}
	n, ok := names[p]
	if !ok {
		return "", fmt.Errorf("unknown priority %q", readback.Clean(p))
	}
	return readback.Pick(de, n[0], n[1]), nil
}

// --- update_task ---

type updateTask struct{ base }

func (updateTask) Write() bool { return true }

type updateArgs struct {
	Path      string    `json:"path"`
	Line      int       `json:"line"`
	Current   string    `json:"current"`
	Status    string    `json:"status"`
	Scheduled string    `json:"scheduled"`
	Due       string    `json:"due"`
	Priority  *string   `json:"priority"`
	DependsOn *[]string `json:"depends_on"`
}

func (updateTask) Readback(lang call.Language, args call.ToolArgs) (string, error) {
	var a updateArgs
	if err := readback.Decode(args, &a); err != nil {
		return "", err
	}
	if a.DependsOn != nil {
		return "", errors.New("dependencies cannot be changed by voice")
	}
	if a.Path == "" || a.Line < 1 {
		return "", errors.New("path and line are required: list the tasks first")
	}
	task := spokenTask(a.Current)
	if task == "" {
		return "", errors.New("current is required: the task's description")
	}
	de := lang.String() == "de"

	var changes []string
	add := func(german, english string) { changes = append(changes, readback.Pick(de, german, english)) }
	due, err := readback.Date(de, a.Due)
	if err != nil {
		return "", err
	}
	if due != "" {
		add("die Fälligkeit auf den "+due+" setzen", "set the due date to "+due)
	}
	sched, err := readback.Date(de, a.Scheduled)
	if err != nil {
		return "", err
	}
	if sched != "" {
		add("den Termin auf den "+sched+" setzen", "schedule it for "+sched)
	}
	if a.Priority != nil {
		if *a.Priority == "" {
			add("die Priorität entfernen", "remove the priority")
		} else {
			p, err := priority(de, *a.Priority)
			if err != nil {
				return "", err
			}
			add("die Priorität auf "+p+" setzen", "set the priority to "+p)
		}
	}
	switch a.Status {
	case "":
	case "done":
		add("sie als erledigt abhaken", "tick it off as done")
	case "cancelled":
		add("sie abbrechen", "cancel it")
	case "in_progress":
		add("sie als begonnen markieren", "mark it as started")
	case "todo":
		add("sie wieder öffnen", "reopen it")
	default:
		return "", fmt.Errorf("unknown status %q", readback.Clean(a.Status))
	}
	if len(changes) == 0 {
		return "", errors.New("nothing to change")
	}
	list := readback.Join(de, changes)
	if de {
		return "Bei der Aufgabe „" + task + "“: Soll ich " + list + "?", nil
	}
	return "For the task “" + task + "”: shall I " + list + "?", nil
}

// link matches a wiki link or a Markdown link; only its text is worth hearing.
var link = regexp.MustCompile(`\[\[(?:[^\]|]*\|)?([^\]|]+)\]\]|\[([^\]]+)\]\([^)]*\)`)

// spokenTask is the text of an existing task as it is spoken to identify it. The full text goes to
// the server, which changes the line only if it still holds exactly that task.
func spokenTask(s string) string {
	return readback.Shorten(link.ReplaceAllString(s, "$1$2"), maxSpokenTask)
}
