package call

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Limits of tool traffic. They keep a prompt small and a bad server from flooding the model.
const (
	// MaxToolArgsBytes is the largest argument object the service passes on.
	MaxToolArgsBytes = 8 << 10
	// MaxToolResultBytes is the largest tool result fed back to the model; the rest is cut.
	MaxToolResultBytes = 8 << 10
)

// ToolName is the name of a tool: 1 to 64 characters of [a-z0-9_]. Create it with ParseToolName.
type ToolName struct{ s string }

// ParseToolName accepts 1 to 64 lower-case letters, digits and underscores.
func ParseToolName(s string) (ToolName, error) {
	if !validName(s, 64, '_') {
		return ToolName{}, fmt.Errorf("tool name %q must be 1 to 64 characters of a-z, 0-9 and _", s)
	}
	return ToolName{s: s}, nil
}

// String is the name, or "" for the zero value.
func (n ToolName) String() string { return n.s }

// IsZero reports whether n was not made by ParseToolName.
func (n ToolName) IsZero() bool { return n.s == "" }

// Endpoint names a tool server of the catalogue ("shopping"). Create it with ParseEndpoint.
type Endpoint struct{ s string }

// ParseEndpoint accepts 1 to 32 lower-case letters, digits and hyphens.
func ParseEndpoint(s string) (Endpoint, error) {
	if !validName(s, 32, '-') {
		return Endpoint{}, fmt.Errorf("endpoint %q must be 1 to 32 characters of a-z, 0-9 and -", s)
	}
	return Endpoint{s: s}, nil
}

// String is the name, or "" for the zero value.
func (e Endpoint) String() string { return e.s }

// IsZero reports whether e was not made by ParseEndpoint.
func (e Endpoint) IsZero() bool { return e.s == "" }

func validName(s string, max int, sep rune) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != sep {
			return false
		}
	}
	return true
}

// ToolArgs is the JSON object of arguments a model passes to a tool. It can hold what the user said,
// so it prints redacted. Create it with ParseToolArgs.
type ToolArgs struct{ raw []byte }

// ParseToolArgs accepts a JSON object of at most MaxToolArgsBytes; empty input means {}.
func ParseToolArgs(b []byte) (ToolArgs, error) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return ToolArgs{raw: []byte("{}")}, nil
	}
	if len(b) > MaxToolArgsBytes {
		return ToolArgs{}, errors.New("tool arguments are too large")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return ToolArgs{}, errors.New("tool arguments are not a JSON object")
	}
	return ToolArgs{raw: append([]byte(nil), b...)}, nil
}

// JSON is the object as text, for the one place that sends it on (the adapter, the model request).
func (a ToolArgs) JSON() []byte { return a.raw }

// Decode unmarshals the arguments into v.
func (a ToolArgs) Decode(v any) error {
	if a.raw == nil {
		return errors.New("tool arguments are empty")
	}
	return json.Unmarshal(a.raw, v)
}

// IsZero reports whether a was not made by ParseToolArgs.
func (a ToolArgs) IsZero() bool { return a.raw == nil }

// String never shows the arguments.
func (a ToolArgs) String() string { return fmt.Sprintf("ToolArgs(%d bytes)", len(a.raw)) }

// GoString never shows the arguments.
func (a ToolArgs) GoString() string { return a.String() }

// ToolCall is one request of the model to run a tool: the model's ID of the call, the tool and its
// arguments (plain data, kept: the values inside carry the rules).
type ToolCall struct {
	ID   string
	Name ToolName
	Args ToolArgs
}

// ToolResult is what a tool answered, as text. Create it with NewToolResult.
type ToolResult struct {
	text   string
	failed bool
}

// NewToolResult cuts text to MaxToolResultBytes (at a character boundary, with a marker) and keeps
// whether the tool itself reported an error.
func NewToolResult(text string, failed bool) ToolResult {
	if len(text) > MaxToolResultBytes {
		cut := MaxToolResultBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + " …[gekürzt]"
	}
	return ToolResult{text: text, failed: failed}
}

// Text is the result.
func (r ToolResult) Text() string { return r.text }

// Failed reports that the tool answered with an error (its text says what).
func (r ToolResult) Failed() bool { return r.failed }

// ToolSpec is what the model is told about a tool (plain data, kept: no rule of its own).
type ToolSpec struct {
	Name        ToolName
	Description string
	// Schema is the JSON Schema of the arguments object.
	Schema []byte
}

// ToolDef is one entry of the service's tool catalogue. The catalogue, not the tool server, says
// whether a tool changes anything and how it is read back: a server's own hints are not trusted for
// that. One implementation per tool group (for example the shopping list).
type ToolDef interface {
	Name() ToolName
	Endpoint() Endpoint
	// Write reports a tool with side effects, which never runs without a spoken yes.
	Write() bool
	// Description replaces the server's description in the model's tool list; "" keeps the server's.
	Description() string
	// Readback is the question asked before a write tool runs, built from the structured arguments
	// (never by the model). It returns an error if the arguments cannot be read back, in which case
	// the tool does not run.
	Readback(lang Language, args ToolArgs) (string, error)
}

// ToolBackend is one tool server (the adapter speaks MCP). Calls are made as a person: the adapter
// sends either the person's own token (ADR-0033) or the service's key and the subject (ADR-0032).
type ToolBackend interface {
	// List returns the tools the server offers. It may cache.
	List(ctx context.Context, caller Caller) ([]ToolSpec, error)
	// Call runs one tool. A tool that reports an error returns a failed ToolResult; an error return
	// means the server could not be asked (wrap ErrToolUnavailable) or the call timed out.
	Call(ctx context.Context, caller Caller, name ToolName, args ToolArgs) (ToolResult, error)
}

// Errors of tool use; match them with errors.Is.
var (
	// ErrToolDenied means the person may not use the tool, or no such tool exists. Both look the same
	// to the model, so it learns nothing about tools it was not offered.
	ErrToolDenied = errors.New("call: tool not allowed")
	// ErrToolArgs means the arguments do not fit the tool.
	ErrToolArgs = errors.New("call: invalid tool arguments")
	// ErrToolUnavailable means the tool server could not be reached or answered with a failure.
	ErrToolUnavailable = errors.New("call: tool server unavailable")
	// ErrNotConfirmed means a write tool was asked to run without the user's yes.
	ErrNotConfirmed = errors.New("call: write tool needs a confirmation")
)

// Approval is the user's yes to one write call. Only the session can make a granted one (after
// ParseAnswer found a yes); the zero value grants nothing. A ToolRunner refuses a write tool without
// it, so no code path outside the confirmation flow can run a write.
type Approval struct{ granted bool }

// Granted reports whether the user said yes.
func (a Approval) Granted() bool { return a.granted }

func grantApproval() Approval { return Approval{granted: true} }

// ToolPlan is what the service knows about a call before it runs.
type ToolPlan struct {
	// Write is true for a tool that needs a spoken yes first.
	Write bool
	// Readback is the question to speak for a write tool; "" for a read tool.
	Readback string
}

// ToolRunner is what a Session needs from the tools: the list the model sees, a check of one call,
// and running it. The implementation applies the per-person allow-list on every method (ADR-0032).
type ToolRunner interface {
	// Tools lists what the person may use now. It may return the tools of the endpoints that
	// answered together with an error for those that did not.
	Tools(ctx context.Context, caller Caller) ([]ToolSpec, error)
	// Plan checks that the person may use the tool and that the arguments can be read back; it
	// wraps ErrToolDenied or ErrToolArgs otherwise.
	Plan(ctx context.Context, subject Subject, lang Language, call ToolCall) (ToolPlan, error)
	// Run runs the call. A write tool needs a granted Approval (ErrNotConfirmed otherwise).
	Run(ctx context.Context, caller Caller, call ToolCall, appr Approval) (ToolResult, error)
}

// NoTools is the ToolRunner of a service without tools: nothing to offer, nothing to run.
func NoTools() ToolRunner { return noTools{} }

type noTools struct{}

func (noTools) Tools(context.Context, Caller) ([]ToolSpec, error) { return nil, nil }
func (noTools) Plan(context.Context, Subject, Language, ToolCall) (ToolPlan, error) {
	return ToolPlan{}, ErrToolDenied
}
func (noTools) Run(context.Context, Caller, ToolCall, Approval) (ToolResult, error) {
	return ToolResult{}, ErrToolDenied
}

// ToolRule is one line of the allow-list: the grants of one person. A grant is a tool name, an
// endpoint name (every catalogue tool of the endpoint) or "*" (every tool of the catalogue) (plain
// data, kept: NewToolbox validates it).
type ToolRule struct {
	Subject Subject
	Grants  []string
}

// ToolboxConfig is what NewToolbox needs (plain settings, kept).
type ToolboxConfig struct {
	// Catalogue is every tool the service knows. A tool that is not in it is never offered, whatever a
	// server lists.
	Catalogue []ToolDef
	// Backends maps an endpoint to its server. Catalogue tools of an endpoint without a backend are
	// not offered.
	Backends map[Endpoint]ToolBackend
	// Rules is the allow-list; a person without a rule has no tools (default deny).
	Rules []ToolRule
}

// NewToolbox returns the ToolRunner over a catalogue, its backends and the allow-list. It rejects a
// grant that names nothing in the catalogue, so a typo cannot silently deny (or, worse, look like it
// allows) a tool.
func NewToolbox(cfg ToolboxConfig) (ToolRunner, error) {
	tb := &toolbox{byName: map[ToolName]ToolDef{}, backends: cfg.Backends, grants: map[Subject]map[string]bool{}}
	endpoints := map[string]bool{}
	for _, d := range cfg.Catalogue {
		if d == nil || d.Name().IsZero() || d.Endpoint().IsZero() {
			return nil, errors.New("call: catalogue entry without name or endpoint")
		}
		if _, dup := tb.byName[d.Name()]; dup {
			return nil, fmt.Errorf("call: tool %s is in the catalogue twice", d.Name())
		}
		tb.byName[d.Name()] = d
		tb.order = append(tb.order, d.Name())
		endpoints[d.Endpoint().String()] = true
	}
	sort.Slice(tb.order, func(i, j int) bool { return tb.order[i].s < tb.order[j].s })
	for _, r := range cfg.Rules {
		if r.Subject.IsZero() {
			return nil, errors.New("call: allow-list rule without a subject")
		}
		set := tb.grants[r.Subject]
		if set == nil {
			set = map[string]bool{}
			tb.grants[r.Subject] = set
		}
		for _, g := range r.Grants {
			g = strings.TrimSpace(g)
			_, isTool := tb.byName[ToolName{s: g}]
			if g != "*" && !endpoints[g] && !isTool {
				return nil, fmt.Errorf("call: allow-list grant %q is neither *, an endpoint nor a tool of the catalogue", g)
			}
			set[g] = true
		}
	}
	return tb, nil
}

type toolbox struct {
	byName   map[ToolName]ToolDef
	order    []ToolName
	backends map[Endpoint]ToolBackend
	grants   map[Subject]map[string]bool
}

func (tb *toolbox) allowed(subject Subject, d ToolDef) bool {
	g := tb.grants[subject]
	return g != nil && (g["*"] || g[d.Endpoint().s] || g[d.Name().s])
}

func (tb *toolbox) def(subject Subject, name ToolName) (ToolDef, ToolBackend, error) {
	d := tb.byName[name]
	if d == nil || subject.IsZero() || !tb.allowed(subject, d) {
		return nil, nil, ErrToolDenied
	}
	b := tb.backends[d.Endpoint()]
	if b == nil {
		return nil, nil, ErrToolDenied
	}
	return d, b, nil
}

func (tb *toolbox) Tools(ctx context.Context, caller Caller) ([]ToolSpec, error) {
	if caller == nil {
		return nil, nil
	}
	subject := caller.Subject()
	byEndpoint := map[Endpoint][]ToolDef{}
	for _, n := range tb.order {
		d := tb.byName[n]
		if tb.allowed(subject, d) && tb.backends[d.Endpoint()] != nil {
			byEndpoint[d.Endpoint()] = append(byEndpoint[d.Endpoint()], d)
		}
	}
	var specs []ToolSpec
	var errs []error
	for _, n := range tb.order { // endpoints in the order of their first tool
		d := tb.byName[n]
		defs, ok := byEndpoint[d.Endpoint()]
		if !ok {
			continue
		}
		delete(byEndpoint, d.Endpoint())
		listed, err := tb.backends[d.Endpoint()].List(ctx, caller)
		if err != nil {
			errs = append(errs, fmt.Errorf("endpoint %s: %w", d.Endpoint(), err))
			continue
		}
		offered := map[ToolName]ToolSpec{}
		for _, sp := range listed {
			offered[sp.Name] = sp
		}
		for _, def := range defs {
			sp, ok := offered[def.Name()]
			if !ok {
				continue
			}
			if desc := def.Description(); desc != "" {
				sp.Description = desc
			}
			specs = append(specs, sp)
		}
	}
	return specs, errors.Join(errs...)
}

func (tb *toolbox) Plan(_ context.Context, subject Subject, lang Language, call ToolCall) (ToolPlan, error) {
	d, _, err := tb.def(subject, call.Name)
	if err != nil {
		return ToolPlan{}, err
	}
	if call.Args.IsZero() {
		return ToolPlan{}, fmt.Errorf("%w: no arguments", ErrToolArgs)
	}
	if !d.Write() {
		return ToolPlan{}, nil
	}
	rb, err := d.Readback(lang, call.Args)
	if err != nil {
		return ToolPlan{}, fmt.Errorf("%w: %w", ErrToolArgs, err)
	}
	if strings.TrimSpace(rb) == "" {
		return ToolPlan{}, fmt.Errorf("%w: nothing to read back", ErrToolArgs)
	}
	return ToolPlan{Write: true, Readback: rb}, nil
}

func (tb *toolbox) Run(ctx context.Context, caller Caller, call ToolCall, appr Approval) (ToolResult, error) {
	if caller == nil {
		return ToolResult{}, ErrToolDenied
	}
	d, b, err := tb.def(caller.Subject(), call.Name)
	if err != nil {
		return ToolResult{}, err
	}
	if d.Write() && !appr.Granted() {
		return ToolResult{}, ErrNotConfirmed
	}
	if call.Args.IsZero() {
		return ToolResult{}, fmt.Errorf("%w: no arguments", ErrToolArgs)
	}
	return b.Call(ctx, caller, call.Name, call.Args)
}
