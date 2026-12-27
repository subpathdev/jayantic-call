package call

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// maxCallsPerRound bounds what one model answer may ask for at once.
const maxCallsPerRound = 5

// voice speaks one turn's answer: model text goes through the chunker, fixed sentences (the
// read-back, the declines) go in as they are, and everything is synthesised ahead and sent in order.
type voice struct {
	s        *session
	t        *turn
	queue    chan *item
	sendDone chan struct{}
	chunker  Chunker
	idx      int
}

func (s *session) newVoice(t *turn) *voice {
	lookahead := s.cfg.Lookahead
	if lookahead <= 0 {
		lookahead = 2
	}
	v := &voice{s: s, t: t, queue: make(chan *item, lookahead), sendDone: make(chan struct{}), chunker: NewChunker(s.cfg.Chunker)}
	go func() {
		defer close(v.sendDone)
		s.send(t, v.queue)
	}()
	return v
}

func (v *voice) emit(sentences []string, ask bool) {
	for _, sent := range sentences {
		v.s.enqueue(v.t, v.queue, v.idx, sent, ask)
		v.idx++
	}
}

// text adds a piece of the model's answer.
func (v *voice) text(piece string) { v.emit(v.chunker.Push(piece), false) }

// flush speaks what the model said so far, even without a sentence end.
func (v *voice) flush() { v.emit(v.chunker.Flush(), false) }

// say speaks a fixed sentence after what the model said so far. ask marks the read-back of a
// confirmation: the turn then waits in Confirming only if that sentence really was sent.
func (v *voice) say(sentence string, ask bool) {
	v.flush()
	v.emit([]string{sentence}, ask)
}

// end speaks the rest and waits until everything is sent (or the turn was cancelled).
func (v *voice) end() {
	if v.t.ctx.Err() == nil {
		v.flush()
	}
	close(v.queue)
	<-v.sendDone
}

// plainStream gives a Chat's TokenStream the shape of a ReplyStream.
type plainStream struct{ ts TokenStream }

func (p plainStream) Next() (Reply, error) {
	piece, err := p.ts.Next()
	return Reply{Text: piece}, err
}
func (p plainStream) Close() error { return p.ts.Close() }

// run is a turn made of the user's utterance: transcribe it, then answer.
func (s *session) run(t *turn, utterance PCM, voiceEnd time.Time) {
	defer close(t.done)
	defer t.wg.Wait()

	if t.announce != "" {
		s.speakAnnouncement(t)
		return
	}
	text, ok := s.hear(t, utterance, voiceEnd)
	if !ok {
		return
	}
	s.answer(t, s.addUser(text), 0)
}

// hear transcribes the utterance and shows the text to the client. ok is false if the turn is over
// (cancelled, nothing heard, or the speech-to-text failed and the turn was finished).
func (s *session) hear(t *turn, utterance PCM, voiceEnd time.Time) (text string, ok bool) {
	s.mark(t.id, MarkSpeechEnd, voiceEnd, "")
	s.markNow(t.id, MarkEndpoint, "")

	text, err := s.d.Transcriber.Transcribe(t.ctx, utterance, s.cfg.Lang)
	if t.ctx.Err() != nil {
		return "", false
	}
	text = trimText(text)
	if err != nil || text == "" {
		if err != nil {
			s.fail(t, FailSpeechToText, BackendSTT, "stt", err)
		}
		s.finish(t)
		return "", false
	}
	s.markNow(t.id, MarkTranscript, "")
	s.d.Output.Transcript(t.id, text)
	return text, true
}

// addUser puts the user's text into the history and returns the conversation for the model (without
// the system prompt).
func (s *session) addUser(text string) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hist = trimHistory(append(s.hist, Message{Role: RoleUser, Text: text}), s.cfg.MaxHistory)
	return append([]Message(nil), s.hist...)
}

// toolSpecs asks for the tools the person may use. A failure only costs the tools of that turn.
func (s *session) toolSpecs(t *turn) []ToolSpec {
	if s.d.Tools == nil || s.d.ToolChat == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(t.ctx, s.cfg.ToolTimeout)
	defer cancel()
	specs, err := s.d.Tools.Tools(ctx, s.cfg.Subject)
	if err != nil && t.ctx.Err() == nil {
		s.markNow(t.id, MarkError, "tools: "+err.Error())
	}
	return specs
}

func (s *session) system(withTools bool) []Message {
	if s.cfg.SystemPrompt == "" {
		return nil
	}
	p := s.cfg.SystemPrompt
	if withTools {
		// Tools take dates (a due date, a day to buy): the model cannot know today's.
		p += " " + today(s.d.Clock.Now().In(s.cfg.Location))
		if s.cfg.ToolPrompt != "" {
			p += " " + s.cfg.ToolPrompt
		}
	}
	return []Message{{Role: RoleSystem, Text: p}}
}

// answer lets the model answer the conversation and speaks it. Tool calls the model makes are run
// (read tools at once) or asked about (write tools) and their results fed back, up to the round
// limit. round says how many rounds earlier calls of this turn already used.
func (s *session) answer(t *turn, conv []Message, round int) {
	specs := s.toolSpecs(t)
	v := s.newVoice(t)
	first := true // the first model piece of this turn, whichever round it comes in
	var ask *pending

	for ask == nil {
		msgs := append(s.system(len(specs) > 0), conv...)
		stream, err := s.openStream(t, msgs, specs)
		if err != nil {
			v.end()
			if t.ctx.Err() == nil {
				s.fail(t, FailModel, BackendLLM, "chat", err)
				s.finish(t)
			}
			return
		}
		calls, said, err := s.consume(t, v, stream, &first)
		_ = stream.Close()
		if err != nil && !errors.Is(err, io.EOF) && t.ctx.Err() == nil {
			s.fail(t, FailModel, BackendLLM, "chat stream", err)
			calls = nil
		}
		if t.ctx.Err() != nil {
			v.end()
			return
		}
		if len(calls) == 0 {
			break
		}
		v.flush()
		round++
		if round > s.cfg.MaxToolRounds {
			s.markNow(t.id, MarkError, "tools: too many rounds")
			v.say(s.cfg.Lang.toolFailed(), false)
			break
		}
		conv = append(conv, Message{Role: RoleAssistant, Text: said, Calls: calls})
		var results []Message
		results, ask = s.handleCalls(t, calls, conv, round)
		if ask == nil {
			conv = append(conv, results...)
			continue
		}
		t.setAsk(ask)
		v.say(ask.readback, true)
	}
	v.end()
	if t.ctx.Err() != nil {
		return
	}
	s.markNow(t.id, MarkTurnDone, "")
	s.d.Output.TurnDone(t.id)
	s.finishTurn(t, ask)
}

func (s *session) openStream(t *turn, msgs []Message, specs []ToolSpec) (ReplyStream, error) {
	if len(specs) > 0 {
		return s.d.ToolChat.StreamTools(t.ctx, msgs, specs)
	}
	ts, err := s.d.Chat.Stream(t.ctx, msgs)
	if err != nil {
		return nil, err
	}
	return plainStream{ts}, nil
}

// consume reads one model answer: text goes to the voice as it arrives, tool calls are collected.
func (s *session) consume(t *turn, v *voice, stream ReplyStream, first *bool) (calls []ToolCall, said string, err error) {
	var sb strings.Builder
	for {
		r, err := stream.Next()
		if *first && (r.Text != "" || r.Call != nil) {
			*first = false
			s.markNow(t.id, MarkFirstToken, "")
		}
		if r.Text != "" {
			sb.WriteString(r.Text)
			v.text(r.Text)
		}
		if r.Call != nil && len(calls) < maxCallsPerRound {
			calls = append(calls, *r.Call)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return calls, sb.String(), err
		}
	}
}

// handleCalls goes through the calls of one answer. Read tools run now. The first write tool becomes
// the pending confirmation; any further write is told "not run" and may be asked again later. The
// results are in the order of the calls; the slot of the pending call stays empty.
func (s *session) handleCalls(t *turn, calls []ToolCall, conv []Message, round int) ([]Message, *pending) {
	results := make([]Message, len(calls))
	var ask *pending
	for i, c := range calls {
		plan, err := s.d.Tools.Plan(t.ctx, s.cfg.Subject, s.cfg.Lang, c)
		if err != nil {
			out := ToolDenied
			if errors.Is(err, ErrToolArgs) {
				out = ToolInvalid
			}
			s.d.Metrics.ToolCall(c.Name, out, 0)
			s.markNow(t.id, MarkTool, fmt.Sprintf("tool=%s outcome=%s", c.Name, out))
			s.d.Output.ToolEvent(t.id, ToolEvent{Tool: c.Name, Phase: PhaseFailed})
			results[i] = Message{Role: RoleTool, CallID: c.ID, Text: toolErrorText(out)}
			continue
		}
		switch {
		case !plan.Write:
			results[i] = s.runTool(t.ctx, t, c, Approval{})
		case ask == nil:
			ask = &pending{call: c, readback: plan.Readback, conv: conv, results: results, at: i, round: round}
		default:
			s.d.Metrics.ToolCall(c.Name, ToolCancelled, 0)
			results[i] = Message{Role: RoleTool, CallID: c.ID, Text: "Nicht ausgeführt: Es wird immer nur eine Änderung auf einmal bestätigt. Frage nach dieser Änderung erneut."}
		}
	}
	return results, ask
}

// runTool runs one call and reports it. A write call arrives with a granted Approval and runs on a
// context that a barge-in does not cancel, so that a yes the user gave is not left half done.
func (s *session) runTool(ctx context.Context, t *turn, c ToolCall, appr Approval) Message {
	s.d.Output.ToolEvent(t.id, ToolEvent{Tool: c.Name, Phase: PhaseStarted})
	rctx, cancel := context.WithTimeout(ctx, s.cfg.ToolTimeout)
	defer cancel()
	start := s.d.Clock.Now()
	res, err := s.d.Tools.Run(rctx, s.cfg.Subject, c, appr)
	took := s.d.Clock.Now().Sub(start)

	out := ToolOK
	text := res.Text()
	switch {
	case err == nil && res.Failed():
		out = ToolError
	case err == nil:
	case errors.Is(err, ErrToolDenied), errors.Is(err, ErrNotConfirmed):
		out, text = ToolDenied, toolErrorText(ToolDenied)
	case errors.Is(err, ErrToolArgs):
		out, text = ToolInvalid, toolErrorText(ToolInvalid)
	case errors.Is(err, context.DeadlineExceeded):
		out, text = ToolTimeout, toolErrorText(ToolTimeout)
	case errors.Is(err, context.Canceled):
		out, text = ToolCancelled, toolErrorText(ToolCancelled)
	default:
		out, text = ToolError, toolErrorText(ToolError)
	}
	s.d.Metrics.ToolCall(c.Name, out, took)
	s.markNow(t.id, MarkTool, fmt.Sprintf("tool=%s outcome=%s took=%s", c.Name, out, took.Round(time.Millisecond)))
	phase := PhaseDone
	if out != ToolOK {
		phase = PhaseFailed
	}
	s.d.Output.ToolEvent(t.id, ToolEvent{Tool: c.Name, Phase: phase})
	return Message{Role: RoleTool, CallID: c.ID, Text: text}
}

// pending is a write call that waits for the user's yes. It is made by the turn that asked and is
// handed to the session when the question was sent.
type pending struct {
	turn     TurnID
	call     ToolCall
	readback string
	// conv is the conversation up to the model's tool call; results holds the answers to the same
	// answer's other calls (the slot at stays empty until the write ran).
	conv    []Message
	results []Message
	at      int
	round   int
	asked   int // how many times the user was asked again after an unclear answer
	stop    chan struct{}
}

// setAsk remembers the confirmation a turn is asking for, so a cancel can account for it.
func (t *turn) setAsk(p *pending) {
	t.mu.Lock()
	t.ask = p
	t.mu.Unlock()
}

func (t *turn) pendingAsk() *pending {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ask
}

// finishTurn ends a turn that ran to the end. With ask set and its question sent, the session waits
// for the answer in Confirming; with the question not sent the confirmation fails and nothing runs.
func (s *session) finishTurn(t *turn, ask *pending) {
	clips := t.spokenClips()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn != t {
		return
	}
	s.turn = nil
	if t.announce == "" {
		texts := make([]string, len(clips))
		for i, c := range clips {
			texts[i] = c.text
		}
		s.keepHeard(t.id, texts)
		if len(texts) > 0 {
			s.recent = &finished{id: t.id, clips: clips, text: strings.Join(texts, " ")}
		}
	}
	if ask == nil {
		s.transition(t.id, Listening)
		return
	}
	if !t.askSent.Load() {
		s.confirmDone(t.id, ask, ConfirmFailed)
		s.transition(t.id, Listening)
		return
	}
	t.setAsk(nil) // handed over: the session answers for it from here
	ask.turn = t.id
	s.pending = ask
	s.transition(t.id, Confirming)
	s.armConfirm(ask)
	s.d.Output.ToolEvent(t.id, ToolEvent{Tool: ask.call.Name, Phase: PhaseConfirm, ExpiresIn: s.cfg.ConfirmTimeout})
}

// armConfirm starts the wait for an answer. Callers hold s.mu.
func (s *session) armConfirm(p *pending) {
	stop := make(chan struct{})
	p.stop = stop
	timeout := s.d.Clock.After(s.cfg.ConfirmTimeout)
	go func() {
		select {
		case <-timeout:
			s.confirmTimeout(p, stop)
		case <-stop:
		}
	}()
}

// disarmConfirm stops the wait's timer. Callers hold s.mu.
func (s *session) disarmConfirm(p *pending) {
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
}

func (s *session) confirmTimeout(p *pending, stop chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-stop:
		return
	default:
	}
	if s.pending != p || s.state != Confirming {
		return
	}
	s.pending = nil
	s.disarmConfirm(p)
	s.confirmDone(p.turn, p, ConfirmTimeout)
	s.transition(p.turn, Listening)
}

// dropPending cancels the pending confirmation, if there is one. Callers hold s.mu.
func (s *session) dropPending(result ConfirmResult) {
	p := s.pending
	if p == nil {
		return
	}
	s.pending = nil
	s.disarmConfirm(p)
	s.confirmDone(p.turn, p, result)
}

// confirmDone records how a confirmation ended: the metric, the log mark and the client's event. A
// confirmation that did not end in a yes also counts its tool call as cancelled.
func (s *session) confirmDone(turn TurnID, p *pending, r ConfirmResult) {
	s.d.Metrics.Confirmation(r)
	s.markNow(turn, MarkConfirm, fmt.Sprintf("tool=%s result=%s", p.call.Name, r))
	switch r {
	case ConfirmYes:
		return
	case ConfirmNo, ConfirmUnclear:
		s.d.Output.ToolEvent(turn, ToolEvent{Tool: p.call.Name, Phase: PhaseDeclined})
	default:
		s.d.Output.ToolEvent(turn, ToolEvent{Tool: p.call.Name, Phase: PhaseCancelled})
	}
	s.d.Metrics.ToolCall(p.call.Name, ToolCancelled, 0)
}

// runConfirm is a turn made of the user's reply to a read-back.
func (s *session) runConfirm(t *turn, utterance PCM, voiceEnd time.Time, p *pending) {
	defer close(t.done)
	defer t.wg.Wait()

	s.mark(t.id, MarkSpeechEnd, voiceEnd, "")
	s.markNow(t.id, MarkEndpoint, "")
	text, err := s.d.Transcriber.Transcribe(t.ctx, utterance, s.cfg.Lang)
	if t.ctx.Err() != nil {
		return
	}
	text = trimText(text)
	if err != nil {
		s.fail(t, FailSpeechToText, BackendSTT, "stt", err)
		text = ""
	}
	if text != "" {
		s.markNow(t.id, MarkTranscript, "")
		s.d.Output.Transcript(t.id, text)
		s.mu.Lock()
		s.hist = trimHistory(append(s.hist, Message{Role: RoleUser, Text: text}), s.cfg.MaxHistory)
		s.mu.Unlock()
	}

	switch ParseAnswer(text) {
	case AnswerYes:
		s.confirmed(t, p)
	case AnswerNo:
		s.declined(t, p, ConfirmNo, s.cfg.Lang.declined())
	default:
		if p.asked == 0 {
			p.asked++
			v := s.newVoice(t)
			t.setAsk(p)
			v.say(s.cfg.Lang.confirmAgain(p.readback), true)
			v.end()
			if t.ctx.Err() != nil {
				return
			}
			s.d.Output.TurnDone(t.id)
			s.finishTurn(t, p)
			return
		}
		s.declined(t, p, ConfirmUnclear, s.cfg.Lang.giveUp())
	}
}

// declined ends a confirmation without running the tool and says so.
func (s *session) declined(t *turn, p *pending, r ConfirmResult, sentence string) {
	t.setAsk(nil)
	s.mu.Lock()
	s.confirmDone(t.id, p, r)
	s.mu.Unlock()
	v := s.newVoice(t)
	v.say(sentence, false)
	v.end()
	if t.ctx.Err() != nil {
		return
	}
	s.d.Output.TurnDone(t.id)
	s.finish(t)
}

// confirmed runs the write call the user said yes to and lets the model answer with its result.
func (s *session) confirmed(t *turn, p *pending) {
	t.setAsk(nil)
	s.mu.Lock()
	s.confirmDone(t.id, p, ConfirmYes)
	s.mu.Unlock()
	p.results[p.at] = s.runTool(context.WithoutCancel(t.ctx), t, p.call, grantApproval())
	if t.ctx.Err() != nil {
		return
	}
	conv := append(append([]Message(nil), p.conv...), p.results...)
	s.answer(t, conv, p.round)
}

func (s *session) speakAnnouncement(t *turn) {
	v := s.newVoice(t)
	v.emit([]string{t.announce}, false)
	v.end()
	if t.ctx.Err() != nil {
		return
	}
	s.markNow(t.id, MarkAnnounced, "")
	s.d.Output.TurnDone(t.id)
	s.finish(t)
}
