package call_test

import (
	"strings"
	"testing"

	"github.com/subpathdev/jayantic-call/internal/call"
)

func TestParseAnswer(t *testing.T) {
	tests := []struct {
		text string
		want call.Answer
	}{
		// yes
		{"Ja", call.AnswerYes},
		{"ja.", call.AnswerYes},
		{"Ja, bitte!", call.AnswerYes},
		{"ja mach das", call.AnswerYes},
		{"Mach das bitte", call.AnswerYes},
		{"Genau", call.AnswerYes},
		{"Klar, gerne", call.AnswerYes},
		{"in Ordnung", call.AnswerYes},
		{"Auf jeden Fall", call.AnswerYes},
		{"Okay", call.AnswerYes},
		{"Yes", call.AnswerYes},
		{"yes please", call.AnswerYes},
		{"Yeah, go ahead", call.AnswerYes},
		{"do it", call.AnswerYes},
		{"JA!!!", call.AnswerYes},
		// no
		{"Nein", call.AnswerNo},
		{"nein danke", call.AnswerNo},
		{"Lieber nicht", call.AnswerNo},
		{"Nee, lass mal", call.AnswerNo},
		{"Stopp", call.AnswerNo},
		{"Abbrechen", call.AnswerNo},
		{"Nein, nimm lieber Hafermilch", call.AnswerNo},
		{"nicht jetzt", call.AnswerNo},
		{"No", call.AnswerNo},
		{"No, don't do that", call.AnswerNo},
		{"Nope", call.AnswerNo},
		{"ja nicht", call.AnswerUnclear}, // a yes next to a no is never a yes
		// unclear: more than a yes, both, nothing, or something else
		{"", call.AnswerUnclear},
		{"   ", call.AnswerUnclear},
		{"Hm", call.AnswerUnclear},
		{"Vielleicht", call.AnswerUnclear},
		{"Ja, aber mit Hafermilch", call.AnswerUnclear},
		{"Ja und nimm auch Brot", call.AnswerUnclear},
		{"ja nein", call.AnswerUnclear},
		{"Ja oder nein?", call.AnswerUnclear},
		{"Was kostet das?", call.AnswerUnclear},
		{"bitte", call.AnswerUnclear},
		{"das", call.AnswerUnclear},
		{"danke", call.AnswerUnclear},
		{"Wie spät ist es", call.AnswerUnclear},
		{"ja ja ja ja ja ja ja ja ja", call.AnswerUnclear}, // a long reply is not a plain yes
		{"it", call.AnswerUnclear},
		{"Ja, setz bitte auch noch Butter auf die Liste", call.AnswerUnclear},
	}
	for _, tt := range tests {
		t.Run(strings.TrimSpace(tt.text), func(t *testing.T) {
			if got := call.ParseAnswer(tt.text); got != tt.want {
				t.Errorf("ParseAnswer(%q) = %s, want %s", tt.text, got, tt.want)
			}
		})
	}
}
