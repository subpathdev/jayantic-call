package call

import (
	"reflect"
	"testing"
)

func chunk(opt ChunkerOptions, pieces ...string) []string {
	c := NewChunker(opt)
	var out []string
	for _, p := range pieces {
		out = append(out, c.Push(p)...)
	}
	return append(out, c.Flush()...)
}

func TestChunker(t *testing.T) {
	tests := []struct {
		name   string
		opt    ChunkerOptions
		pieces []string
		want   []string
	}{
		{"two sentences in one piece", ChunkerOptions{}, []string{"Das ist gut. Das auch."}, []string{"Das ist gut.", "Das auch."}},
		{"split across tokens", ChunkerOptions{}, []string{"Das", " ist", " gut", ".", " Und", " nun", "?"}, []string{"Das ist gut.", "Und nun?"}},
		{"end punctuation waits for next word", ChunkerOptions{}, []string{"Hallo Welt."}, []string{"Hallo Welt."}},
		{"decimal is no end", ChunkerOptions{}, []string{"Es hat 3.5 Grad. Kalt."}, []string{"Es hat 3.5 Grad.", "Kalt."}},
		{"abbreviation z. B.", ChunkerOptions{}, []string{"Das geht z. B. so. Fertig."}, []string{"Das geht z. B. so.", "Fertig."}},
		{"abbreviation Dr.", ChunkerOptions{}, []string{"Dr. Müller kommt morgen. Gut."}, []string{"Dr. Müller kommt morgen.", "Gut."}},
		{"ordinal before month", ChunkerOptions{}, []string{"Am 3. Mai ist Feiertag. Ja."}, []string{"Am 3. Mai ist Feiertag.", "Ja."}},
		{"ordinal before lower case", ChunkerOptions{}, []string{"Der 5. platz ist frei. Gut."}, []string{"Der 5. platz ist frei.", "Gut."}},
		{"number then new sentence", ChunkerOptions{}, []string{"Es sind 42. Dann geht es los."}, []string{"Es sind 42.", "Dann geht es los."}},
		{"newline ends", ChunkerOptions{}, []string{"Erstens\nZweitens"}, []string{"Erstens", "Zweitens"}},
		{"markdown stripped", ChunkerOptions{}, []string{"**Wichtig:** das ist `Code`. Weiter."}, []string{"Wichtig: das ist Code.", "Weiter."}},
		{"bullet stripped", ChunkerOptions{}, []string{"- Äpfel\n- Birnen"}, []string{"Äpfel", "Birnen"}},
		{"only symbols dropped", ChunkerOptions{}, []string{"*** \nHallo"}, []string{"Hallo"}},
		{"short sentence merged into next", ChunkerOptions{MinWords: 3}, []string{"Ja. Das Wetter wird gut."}, []string{"Ja. Das Wetter wird gut."}},
		{"short last sentence still spoken", ChunkerOptions{MinWords: 3}, []string{"Das Wetter wird gut. Ja."}, []string{"Das Wetter wird gut.", "Ja."}},
		{"only a short sentence", ChunkerOptions{MinWords: 3}, []string{"Gute Nacht!"}, []string{"Gute Nacht!"}},
		{"early clause", ChunkerOptions{EarlyClauseWords: 3}, []string{"Das Wetter morgen, wird sonnig und warm. Gut."}, []string{"Das Wetter morgen,", "wird sonnig und warm.", "Gut."}},
		{"early clause too short", ChunkerOptions{EarlyClauseWords: 3}, []string{"Nun, das Wetter wird sonnig. Gut."}, []string{"Nun, das Wetter wird sonnig.", "Gut."}},
		{"early clause only first", ChunkerOptions{EarlyClauseWords: 2}, []string{"Heute wird es warm. Morgen, vielleicht regnet es. Gut."}, []string{"Heute wird es warm.", "Morgen, vielleicht regnet es.", "Gut."}},
		{"quote closes sentence", ChunkerOptions{}, []string{"Er sagte \"Hallo.\" Dann ging er."}, []string{"Er sagte \"Hallo.\"", "Dann ging er."}},
		{"empty", ChunkerOptions{}, []string{""}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chunk(tt.opt, tt.pieces...)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// Feeding the same text one rune at a time must give the same sentences as in one piece.
func TestChunkerTokenSplitInvariance(t *testing.T) {
	text := "Köln hat eine lange Geschichte. Am 3. Mai war z. B. ein Fest! Ja. Und dann kam der Dr. Müller?"
	whole := chunk(ChunkerOptions{MinWords: 3}, text)
	var runes []string
	for _, r := range text {
		runes = append(runes, string(r))
	}
	if got := chunk(ChunkerOptions{MinWords: 3}, runes...); !reflect.DeepEqual(got, whole) {
		t.Errorf("per rune %q differs from whole %q", got, whole)
	}
}
