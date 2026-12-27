package call_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/calltest"
)

// toolRig is a session with a scripted tool model, a fake tool server and the real Toolbox.
type toolRig struct {
	*rig
	clock   *calltest.Clock
	model   *calltest.ToolLLM
	shop    *calltest.Backend
	metrics *calltest.Metrics
}

type toolRigOpts struct {
	rounds   []calltest.Round
	grants   []string // of subject "jan"; nil means the default deny
	clipHold time.Duration
	toolTime time.Duration
}

func newToolRig(t *testing.T, o toolRigOpts) *toolRig {
	t.Helper()
	r := &rig{
		stt: &calltest.STT{Text: "Setz Milch auf die Liste"}, llm: &calltest.LLM{Answer: "plain"},
		tts: &calltest.TTS{}, out: &calltest.Out{ClipHold: o.clipHold}, marks: &calltest.Marks{},
	}
	tr := &toolRig{rig: r, clock: calltest.NewClock(), metrics: calltest.NewMetrics(), model: &calltest.ToolLLM{Rounds: o.rounds}}
	tr.shop = &calltest.Backend{
		Specs: []call.ToolSpec{calltest.Spec("list_items", "List"), calltest.Spec("add_items", "Add")},
		Results: map[string]call.ToolResult{
			"list_items": call.NewToolResult(`{"open":[{"category":"Obst","items":[{"name":"Äpfel"}]}]}`, false),
			"add_items":  call.NewToolResult(`{"results":[{"outcome":"added"}],"changed":true}`, false),
		},
	}
	ep, _ := call.ParseEndpoint("shopping")
	var rules []call.ToolRule
	if o.grants != nil {
		rules = []call.ToolRule{{Subject: subj(t, "jan"), Grants: o.grants}}
	}
	cat := []call.ToolDef{
		calltest.Def{Tool: "list_items", Group: "shopping"},
		calltest.Def{Tool: "add_items", Group: "shopping", IsWrite: true, ReadbackText: "Soll ich Milch auf die Einkaufsliste setzen?"},
	}
	tb, err := call.NewToolbox(call.ToolboxConfig{Catalogue: cat, Backends: map[call.Endpoint]call.ToolBackend{ep: tr.shop}, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := call.GenerateCallID()
	sess, err := call.NewSession(call.SessionConfig{
		Call: id, Subject: subj(t, "jan"), Lang: de(t), SystemPrompt: "sys", ToolPrompt: "tools", MaxHistory: 16, InputRate: 16000,
		Chunker: call.ChunkerOptions{MinWords: 3}, ToolTimeout: o.toolTime, ConfirmTimeout: 30 * time.Second,
	}, call.SessionDeps{Transcriber: r.stt, Chat: r.llm, Synthesizer: r.tts, Output: r.out, Clock: tr.clock, Observer: r.marks,
		Metrics: tr.metrics, Tools: tb, ToolChat: tr.model})
	if err != nil {
		t.Fatal(err)
	}
	r.sess = sess
	t.Cleanup(sess.Close)
	return tr
}

func (tr *toolRig) metric(f func(m *calltest.Metrics) int) int {
	var n int
	tr.metrics.Get(func(m *calltest.Metrics) { n = f(m) })
	return n
}

func (tr *toolRig) toolCalls(key string) int {
	return tr.metric(func(m *calltest.Metrics) int { return m.ToolCalls[key] })
}

func (tr *toolRig) confirmations(r call.ConfirmResult) int {
	return tr.metric(func(m *calltest.Metrics) int { return m.Confirmations[r] })
}

func (tr *toolRig) waitState(t *testing.T, s call.State) {
	t.Helper()
	tr.waitFor(t, "state "+s.String(), func() bool { return tr.sess.State() == s })
}

func (tr *toolRig) reply(t *testing.T, text string) {
	t.Helper()
	tr.stt.Text = text
	tr.say()
}

func (tr *toolRig) has(ev string) bool { return slices.Contains(tr.out.Events(), ev) }

func (tr *toolRig) hasPrefix(p string) bool {
	for _, e := range tr.out.Events() {
		if strings.HasPrefix(e, p) {
			return true
		}
	}
	return false
}

var (
	listCall = calltest.Call("c1", "list_items", `{"language":"de"}`)
	addCall  = calltest.Call("c2", "add_items", `{"items":[{"name":"Milch"}]}`)
)

func addThenDone() []calltest.Round {
	return []calltest.Round{
		{Calls: []call.ToolCall{addCall}},
		{Text: "Erledigt, die Milch steht auf der Liste."},
	}
}

func TestReadToolRunsAtOnceAndTheResultIsSpoken(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: []calltest.Round{
		{Calls: []call.ToolCall{listCall}},
		{Text: "Auf der Liste stehen Äpfel und sonst nichts."},
	}})
	tr.stt.Text = "Was steht auf der Einkaufsliste"
	tr.say()
	tr.waitState(t, call.Listening)
	tr.drain(t)

	if got := tr.shop.Calls(); len(got) != 1 || got[0].Tool != "list_items" || got[0].Subject != "jan" {
		t.Fatalf("backend calls = %+v", got)
	}
	for _, ev := range []string{"tool list_items started", "tool list_items done", "reply t1/0 Auf der Liste stehen Äpfel und sonst nichts."} {
		if !tr.has(ev) {
			t.Errorf("missing event %q in %v", ev, tr.out.Events())
		}
	}
	if tr.has("state confirming") {
		t.Error("a read tool asked for a confirmation")
	}
	asked := tr.model.Asked()
	if len(asked) != 2 {
		t.Fatalf("model asked %d times", len(asked))
	}
	last := asked[1][len(asked[1])-1]
	if last.Role != call.RoleTool || last.CallID != "c1" || !strings.Contains(last.Text, "Äpfel") {
		t.Errorf("the result was not fed back: %+v", last)
	}
	if p := asked[0][0].Text; !strings.HasPrefix(p, "sys Heute ist ") || !strings.HasSuffix(p, ". tools") {
		t.Errorf("system prompt = %q", asked[0][0].Text)
	}
	if offered := tr.model.Offered()[0]; len(offered) != 2 {
		t.Errorf("model offered %d tools", len(offered))
	}
	if tr.toolCalls("list_items ok") != 1 {
		t.Errorf("metrics: %v", tr.metrics.ToolCalls)
	}
	h := tr.sess.History()
	if len(h) != 2 || h[1].Role != call.RoleAssistant || len(h[1].Calls) != 0 {
		t.Errorf("history keeps only the spoken text: %+v", h)
	}
}

func TestWriteToolWaitsForYesAndRunsNothingBefore(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Confirming)

	if n := len(tr.shop.Calls()); n != 0 {
		t.Fatalf("the write ran before the yes (%d calls)", n)
	}
	for _, ev := range []string{"reply t1/0 Soll ich Milch auf die Einkaufsliste setzen?", "tool add_items confirm", "state confirming"} {
		if !tr.has(ev) {
			t.Errorf("missing %q in %v", ev, tr.out.Events())
		}
	}

	tr.reply(t, "Ja, bitte")
	tr.waitState(t, call.Listening)
	if got := tr.shop.Calls(); len(got) != 1 || got[0].Tool != "add_items" || got[0].Subject != "jan" {
		t.Fatalf("backend calls = %+v", got)
	}
	for _, ev := range []string{"tool add_items started", "tool add_items done", "reply t2/0 Erledigt, die Milch steht auf der Liste."} {
		if !tr.has(ev) {
			t.Errorf("missing %q in %v", ev, tr.out.Events())
		}
	}
	if tr.confirmations(call.ConfirmYes) != 1 || tr.toolCalls("add_items ok") != 1 {
		t.Errorf("metrics: %v %v", tr.metrics.Confirmations, tr.metrics.ToolCalls)
	}
	// The second model request carries the call and its result; the history reads like a dialogue.
	asked := tr.model.Asked()
	m := asked[1]
	if n := len(m); n < 3 || m[n-2].Role != call.RoleAssistant || len(m[n-2].Calls) != 1 || m[n-1].Role != call.RoleTool || m[n-1].CallID != "c2" {
		t.Errorf("second request: %+v", m)
	}
	var roles []string
	for _, h := range tr.sess.History() {
		roles = append(roles, h.Role.String()+":"+h.Text)
	}
	want := []string{"user:Setz Milch auf die Liste", "assistant:Soll ich Milch auf die Einkaufsliste setzen?", "user:Ja, bitte", "assistant:Erledigt, die Milch steht auf der Liste."}
	if !slices.Equal(roles, want) {
		t.Errorf("history = %q", roles)
	}
}

func TestNoNeverRunsTheWrite(t *testing.T) {
	for _, answer := range []string{"Nein", "lieber nicht", "Stopp"} {
		t.Run(answer, func(t *testing.T) {
			tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
			tr.say()
			tr.waitState(t, call.Confirming)
			tr.reply(t, answer)
			tr.waitState(t, call.Listening)
			tr.drain(t)
			if n := len(tr.shop.Calls()); n != 0 {
				t.Fatalf("a no ran the write (%d calls)", n)
			}
			if !tr.has("reply t2/0 Okay, ich habe nichts geändert.") || !tr.has("tool add_items declined") {
				t.Errorf("events: %v", tr.out.Events())
			}
			if tr.confirmations(call.ConfirmNo) != 1 || tr.toolCalls("add_items cancelled") != 1 {
				t.Errorf("metrics: %v %v", tr.metrics.Confirmations, tr.metrics.ToolCalls)
			}
			if got := len(tr.model.Asked()); got != 1 {
				t.Errorf("the model was asked %d times after a no", got)
			}
		})
	}
}

func TestUnclearAnswerAsksOnceMoreThenCountsAsNo(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Confirming)

	tr.reply(t, "Hm, vielleicht")
	tr.waitFor(t, "second question", func() bool {
		return tr.hasPrefix("reply t2/0 Das habe ich nicht verstanden. Bitte sag Ja oder Nein. Soll ich Milch")
	})
	tr.waitState(t, call.Confirming)
	if len(tr.shop.Calls()) != 0 {
		t.Fatal("ran on an unclear answer")
	}
	tr.reply(t, "Ja aber mit Hafermilch")
	tr.waitState(t, call.Listening)
	tr.drain(t)
	if len(tr.shop.Calls()) != 0 {
		t.Fatal("ran on a second unclear answer")
	}
	if !tr.has("reply t3/0 Ich habe dich nicht verstanden, deshalb habe ich nichts geändert.") {
		t.Errorf("events: %v", tr.out.Events())
	}
	if tr.confirmations(call.ConfirmUnclear) != 1 || tr.confirmations(call.ConfirmYes) != 0 {
		t.Errorf("metrics: %v", tr.metrics.Confirmations)
	}
}

func TestUnclearThenYesRuns(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Confirming)
	tr.reply(t, "äh")
	tr.waitFor(t, "second question", func() bool { return tr.hasPrefix("reply t2/0 Das habe ich nicht verstanden") })
	tr.waitState(t, call.Confirming)
	tr.reply(t, "ja")
	tr.waitFor(t, "the write", func() bool { return len(tr.shop.Calls()) == 1 })
	tr.waitState(t, call.Listening)
	if tr.confirmations(call.ConfirmYes) != 1 {
		t.Errorf("metrics: %v", tr.metrics.Confirmations)
	}
}

func TestSilenceCancelsTheConfirmation(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Confirming)
	tr.clock.Advance(29 * time.Second)
	if tr.sess.State() != call.Confirming {
		t.Fatal("gave up too early")
	}
	tr.clock.Advance(2 * time.Second)
	tr.waitState(t, call.Listening)
	if len(tr.shop.Calls()) != 0 || !tr.has("tool add_items cancelled") || tr.confirmations(call.ConfirmTimeout) != 1 {
		t.Errorf("events %v, metrics %v", tr.out.Events(), tr.metrics.Confirmations)
	}
	// A late yes is a new question, not the old confirmation.
	tr.reply(t, "Ja")
	tr.waitState(t, call.Listening)
	tr.drain(t)
	if len(tr.shop.Calls()) != 0 {
		t.Error("a late yes ran the cancelled write")
	}
}

func TestSpeakingDuringTheQuestionIsAnImplicitNo(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone(), clipHold: 300 * time.Millisecond})
	tr.say()
	tr.waitFor(t, "the question is being spoken", func() bool { return tr.sess.State() == call.Speaking && tr.has("clip t1/0") })
	tr.sess.SpeechStarted() // the user talks over the read-back
	tr.waitState(t, call.Hearing)
	if tr.confirmations(call.ConfirmInterrupted) != 1 {
		t.Errorf("metrics: %v", tr.metrics.Confirmations)
	}
	tr.stt.Text = "Ja"
	for range 50 {
		tr.sess.Audio(make([]byte, 640))
	}
	tr.sess.SpeechEnded(time.Now())
	tr.drain(t)
	tr.waitState(t, call.Listening)
	if n := len(tr.shop.Calls()); n != 0 {
		t.Fatalf("a barge-in did not cancel the write (%d calls)", n)
	}
	if !tr.has("tool add_items cancelled") {
		t.Errorf("events: %v", tr.out.Events())
	}
}

func TestInterruptMessageCutsTheQuestionOff(t *testing.T) {
	// The question is 7 words = 700 ms of audio.
	tests := []struct {
		name   string
		played time.Duration
		want   call.State
	}{
		{"cut off in the middle", 200 * time.Millisecond, call.Listening},
		{"heard all but the last moment", 450 * time.Millisecond, call.Confirming},
		{"heard everything", 700 * time.Millisecond, call.Confirming},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
			tr.say()
			tr.waitState(t, call.Confirming)
			tr.sess.Interrupt(tr.sess.LastTurn(), tt.played)
			if got := tr.sess.State(); got != tt.want {
				t.Errorf("state = %s, want %s", got, tt.want)
			}
			if len(tr.shop.Calls()) != 0 {
				t.Error("the write ran")
			}
		})
	}
}

func TestConnectionLossCancelsTheConfirmation(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Confirming)
	tr.sess.Suspend()
	tr.sess.Resume()
	if tr.sess.State() != call.Listening || tr.confirmations(call.ConfirmInterrupted) != 1 {
		t.Errorf("state %s, metrics %v", tr.sess.State(), tr.metrics.Confirmations)
	}
	tr.reply(t, "Ja")
	tr.waitState(t, call.Listening)
	tr.drain(t)
	if len(tr.shop.Calls()) != 0 {
		t.Error("a yes after a reconnect ran the write")
	}
}

func TestCloseCancelsTheConfirmation(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Confirming)
	tr.sess.Close()
	if tr.confirmations(call.ConfirmInterrupted) != 1 || len(tr.shop.Calls()) != 0 {
		t.Errorf("metrics %v, calls %v", tr.metrics.Confirmations, tr.shop.Calls())
	}
}

func TestPersonWithoutRightsGetsNoToolsAndNoRun(t *testing.T) {
	// No grants: the model gets no tools, so the plain chat answers.
	tr := newToolRig(t, toolRigOpts{rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Listening)
	tr.drain(t)
	if len(tr.model.Asked()) != 0 || tr.llm.Histories() == nil {
		t.Errorf("the tool model was used without rights: %d requests", len(tr.model.Asked()))
	}

	// A model that asks for a tool the person may not use is refused and told so.
	tr = newToolRig(t, toolRigOpts{grants: []string{"list_items"}, rounds: []calltest.Round{
		{Calls: []call.ToolCall{addCall}},
		{Text: "Das darf ich nicht."},
	}})
	tr.say()
	tr.waitState(t, call.Listening)
	tr.drain(t)
	if len(tr.shop.Calls()) != 0 || tr.has("state confirming") {
		t.Errorf("a tool that is not allowed ran or asked: %v", tr.out.Events())
	}
	if tr.toolCalls("add_items denied") != 1 || !tr.has("tool add_items failed") {
		t.Errorf("metrics %v, events %v", tr.metrics.ToolCalls, tr.out.Events())
	}
	if offered := tr.model.Offered()[0]; len(offered) != 1 || offered[0].Name.String() != "list_items" {
		t.Errorf("offered %+v", offered)
	}
}

func TestOnlyOneWriteIsAskedAtATime(t *testing.T) {
	second := calltest.Call("c3", "add_items", `{"items":[{"name":"Brot"}]}`)
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: []calltest.Round{
		{Calls: []call.ToolCall{addCall, second}},
		{Text: "Erledigt."},
	}})
	tr.say()
	tr.waitState(t, call.Confirming)
	tr.reply(t, "ja")
	tr.waitState(t, call.Listening)
	if got := tr.shop.Calls(); len(got) != 1 || !strings.Contains(got[0].Args, "Milch") {
		t.Fatalf("calls = %+v", got)
	}
	m := tr.model.Asked()[1]
	var results []string
	for _, x := range m {
		if x.Role == call.RoleTool {
			results = append(results, x.CallID)
		}
	}
	if !slices.Equal(results, []string{"c2", "c3"}) {
		t.Errorf("tool results in the order of the calls: %v", results)
	}
}

func TestInvalidReadbackIsReportedToTheModelNotAsked(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: []calltest.Round{
		{Calls: []call.ToolCall{{ID: "c9", Name: addCall.Name}}}, // no arguments at all
		{Text: "Das habe ich nicht verstanden."},
	}})
	tr.say()
	tr.waitState(t, call.Listening)
	tr.drain(t)
	if tr.has("state confirming") || len(tr.shop.Calls()) != 0 {
		t.Errorf("events: %v", tr.out.Events())
	}
	if tr.toolCalls("add_items invalid") != 1 {
		t.Errorf("metrics %v", tr.metrics.ToolCalls)
	}
}

func TestToolTimeoutIsReportedAndFedBack(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, toolTime: 50 * time.Millisecond, rounds: []calltest.Round{
		{Calls: []call.ToolCall{listCall}},
		{Text: "Die Liste ist gerade nicht erreichbar."},
	}})
	tr.shop.Delay = time.Second
	tr.stt.Text = "Was steht auf der Liste"
	tr.say()
	tr.waitState(t, call.Listening)
	tr.drain(t)
	if tr.toolCalls("list_items timeout") != 1 || !tr.has("tool list_items failed") {
		t.Errorf("metrics %v events %v", tr.metrics.ToolCalls, tr.out.Events())
	}
	last := tr.model.Asked()[1]
	if got := last[len(last)-1].Text; !strings.Contains(got, "Zeitüberschreitung") {
		t.Errorf("the model was told %q", got)
	}
}

func TestBackendFailureIsHiddenFromTheModel(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: []calltest.Round{
		{Calls: []call.ToolCall{listCall}},
		{Text: "Das geht gerade nicht."},
	}})
	tr.shop.Err = context.DeadlineExceeded
	tr.shop.Err = call.ErrToolUnavailable
	tr.stt.Text = "Was steht auf der Liste"
	tr.say()
	tr.waitState(t, call.Listening)
	tr.drain(t)
	last := tr.model.Asked()[1]
	if got := last[len(last)-1].Text; !strings.HasPrefix(got, "Fehler:") || tr.toolCalls("list_items error") != 1 {
		t.Errorf("the model was told %q, metrics %v", got, tr.metrics.ToolCalls)
	}
}

func TestMarksAndLogsNeverCarryArguments(t *testing.T) {
	tr := newToolRig(t, toolRigOpts{grants: []string{"shopping"}, rounds: addThenDone()})
	tr.say()
	tr.waitState(t, call.Confirming)
	tr.reply(t, "ja")
	tr.waitState(t, call.Listening)
	tr.drain(t)
	var seen int
	for _, m := range tr.marks.All() {
		if m.Kind == call.MarkTool || m.Kind == call.MarkConfirm {
			seen++
			if strings.Contains(m.Detail, "Milch") {
				t.Errorf("mark %d carries content: %q", m.Kind, m.Detail)
			}
		}
	}
	if seen != 2 {
		t.Errorf("marks seen: %d", seen)
	}
	for _, e := range tr.out.Events() {
		if strings.HasPrefix(e, "tool ") && strings.Contains(e, "Milch") {
			t.Errorf("tool event carries content: %q", e)
		}
	}
}
