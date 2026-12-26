package call

import (
	"strings"
	"time"
	"unicode"
)

// Answer is how the user's reply to a read-back is understood. The rule is strict: only a plain yes
// is a Yes, so anything else never runs a tool.
type Answer uint8

// The answers (a closed set, kept as an enum).
const (
	AnswerUnclear Answer = iota
	AnswerYes
	AnswerNo
)

func (a Answer) String() string {
	switch a {
	case AnswerYes:
		return "yes"
	case AnswerNo:
		return "no"
	}
	return "unclear"
}

// Words that say yes or no, German and English together (the user may answer in either, whatever the
// call's language is). Words are compared after lower-casing and removing punctuation.
var (
	yesWords = wordSet("ja", "jap", "jo", "jawohl", "genau", "klar", "gerne", "gern", "sicher", "richtig", "stimmt", "passt", "okay", "ok",
		"mach", "machs", "tu", "tue", "mache", "bestätigt", "bestätige", "einverstanden", "natürlich", "unbedingt",
		"yes", "yeah", "yep", "yup", "sure", "correct", "right", "confirm", "confirmed", "absolutely")
	// fillers may stand next to a yes but never alone and never with other words. "aber", "und" and
	// "but" are not fillers: they announce more to come.
	fillerWords = wordSet("bitte", "das", "es", "dann", "mal", "jetzt", "doch", "so", "gut", "danke", "the", "that", "now", "then", "thanks", "please")
	noWords     = wordSet("nein", "nee", "nö", "ne", "nicht", "kein", "keine", "stopp", "stop", "abbrechen", "abbruch", "lass", "lieber", "falsch", "vergiss", "halt", "warte",
		"no", "nope", "cancel", "don't", "dont", "never", "wrong", "wait", "negative", "nah")
	// yesPhrases are rewritten to one yes word before the words are checked.
	yesPhrases = strings.NewReplacer("in ordnung", "okay", "auf jeden fall", "ja", "go ahead", "yes", "do it", "yes", "sounds good", "yes")
)

func wordSet(w ...string) map[string]bool {
	m := make(map[string]bool, len(w))
	for _, x := range w {
		m[x] = true
	}
	return m
}

// ParseAnswer decides yes, no or unclear for the transcript of the user's reply.
//
//   - Yes: every word is a yes word or a filler ("bitte", "das"), at least one is a yes word, and no
//     no word is present. "Ja", "ja bitte", "mach das", "yes please" are yes; "ja aber Hafermilch",
//     "ja nein", "vielleicht" and "ja, und was kostet das?" are not.
//   - No: a no word is present and no yes word: "nein", "lieber nicht", "nein, doch Hafermilch".
//   - Everything else, including a yes next to a no and an empty text, is unclear.
func ParseAnswer(text string) Answer {
	clean := strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\'' && r != '’'
	}), " ")
	words := strings.Fields(yesPhrases.Replace(clean))
	if len(words) == 0 || len(words) > 8 { // a long reply is a new request, not a yes
		return AnswerUnclear
	}
	var yes, no, other bool
	for _, w := range words {
		w = strings.ReplaceAll(w, "’", "'")
		switch {
		case noWords[w]:
			no = true
		case yesWords[w]:
			yes = true
		case fillerWords[w]:
		default:
			other = true
		}
	}
	switch {
	case yes && no:
		return AnswerUnclear
	case no:
		return AnswerNo
	case yes && !other:
		return AnswerYes
	}
	return AnswerUnclear
}

// ConfirmResult is how a confirmation ended (a closed set, kept as an enum).
type ConfirmResult uint8

// The results of a confirmation.
const (
	ConfirmYes         ConfirmResult = iota + 1 // the user said yes; the tool ran
	ConfirmNo                                   // the user said no
	ConfirmUnclear                              // twice no clear answer: treated as no
	ConfirmTimeout                              // no answer in time: treated as no
	ConfirmInterrupted                          // the user cut the question off, or the connection went: treated as no
	ConfirmFailed                               // the question could not be asked
)

func (r ConfirmResult) String() string {
	switch r {
	case ConfirmYes:
		return "yes"
	case ConfirmNo:
		return "no"
	case ConfirmUnclear:
		return "unclear"
	case ConfirmTimeout:
		return "timeout"
	case ConfirmInterrupted:
		return "interrupted"
	case ConfirmFailed:
		return "failed"
	}
	return "unknown"
}

// ConfirmResults returns every result.
func ConfirmResults() []ConfirmResult {
	return []ConfirmResult{ConfirmYes, ConfirmNo, ConfirmUnclear, ConfirmTimeout, ConfirmInterrupted, ConfirmFailed}
}

// ToolOutcome is how a tool call ended (a closed set, kept as an enum).
type ToolOutcome uint8

// The outcomes of a tool call.
const (
	ToolOK        ToolOutcome = iota + 1 // the tool ran and succeeded
	ToolError                            // the tool or its server reported an error
	ToolTimeout                          // the call took too long
	ToolDenied                           // not allowed for this person, or no such tool
	ToolInvalid                          // the arguments did not fit
	ToolCancelled                        // a write that was not confirmed, or a turn that was cut off
)

func (o ToolOutcome) String() string {
	switch o {
	case ToolOK:
		return "ok"
	case ToolError:
		return "error"
	case ToolTimeout:
		return "timeout"
	case ToolDenied:
		return "denied"
	case ToolInvalid:
		return "invalid"
	case ToolCancelled:
		return "cancelled"
	}
	return "unknown"
}

// ToolOutcomes returns every outcome.
func ToolOutcomes() []ToolOutcome {
	return []ToolOutcome{ToolOK, ToolError, ToolTimeout, ToolDenied, ToolInvalid, ToolCancelled}
}

// ToolPhase is what a ToolEvent says (a closed set, kept as an enum).
type ToolPhase uint8

// The phases a tool call shows to the client.
const (
	PhaseStarted   ToolPhase = iota + 1 // the call runs
	PhaseDone                           // it succeeded
	PhaseFailed                         // it failed (error, timeout, not allowed)
	PhaseConfirm                        // a write tool waits for the user's yes (ExpiresIn says how long)
	PhaseDeclined                       // the user said no (or it was unclear twice)
	PhaseCancelled                      // not confirmed in time, or the user cut it off
)

func (p ToolPhase) String() string {
	switch p {
	case PhaseStarted:
		return "started"
	case PhaseDone:
		return "done"
	case PhaseFailed:
		return "failed"
	case PhaseConfirm:
		return "confirm"
	case PhaseDeclined:
		return "declined"
	case PhaseCancelled:
		return "cancelled"
	}
	return "unknown"
}

// ToolEvent is what the client is told about a tool call: the name and the phase, never arguments or
// results (plain data, kept).
type ToolEvent struct {
	Tool      ToolName
	Phase     ToolPhase
	ExpiresIn time.Duration // only for PhaseConfirm
}

// The service's own sentences around a confirmation. They are fixed text, not the model's.

func (l Language) confirmAgain(readback string) string {
	if l.s == "de" {
		return "Das habe ich nicht verstanden. Bitte sag Ja oder Nein. " + readback
	}
	return "I didn't catch that. Please say yes or no. " + readback
}

func (l Language) declined() string {
	if l.s == "de" {
		return "Okay, ich habe nichts geändert."
	}
	return "Okay, I didn't change anything."
}

func (l Language) giveUp() string {
	if l.s == "de" {
		return "Ich habe dich nicht verstanden, deshalb habe ich nichts geändert."
	}
	return "I couldn't tell, so I didn't change anything."
}

func (l Language) toolFailed() string {
	if l.s == "de" {
		return "Das hat leider nicht geklappt."
	}
	return "Sorry, that didn't work."
}

// toolResultText is what the model reads when a call failed in a way the service knows.
func toolErrorText(kind ToolOutcome) string {
	switch kind {
	case ToolDenied:
		return "Fehler: Dieses Werkzeug steht nicht zur Verfügung."
	case ToolInvalid:
		return "Fehler: Die Argumente passen nicht zum Werkzeug. Es wurde nichts geändert."
	case ToolTimeout:
		return "Fehler: Zeitüberschreitung. Es ist unklar, ob etwas geändert wurde; sage das dem Nutzer ehrlich."
	case ToolCancelled:
		return "Nicht ausgeführt: Der Nutzer hat nicht zugestimmt."
	}
	return "Fehler: Der Dienst ist gerade nicht erreichbar. Es wurde nichts geändert."
}
