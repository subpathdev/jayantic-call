package call

import (
	"regexp"
	"strings"
	"unicode"
)

// ChunkerOptions tune how the model's text is cut for speech. A plain settings struct
// (kept: no rule beyond "zero means off").
type ChunkerOptions struct {
	// MinWords merges a sentence with fewer words into the next one (voice-router reads
	// sentences under 3 words in the English voice). 0 or 1 turns merging off.
	MinWords int
	// EarlyClauseWords lets the first chunk end at a comma/colon/semicolon once it has this
	// many words, to start speaking sooner. 0 turns it off.
	EarlyClauseWords int
}

// Chunker cuts a token stream into speakable sentences.
type Chunker interface {
	// Push adds a piece of model output and returns the sentences that are now complete.
	Push(piece string) []string
	// Flush returns what is left at the end of the answer.
	Flush() []string
}

// NewChunker returns a Chunker. Sentences end at . ! ? … or a line break when more text follows;
// abbreviations ("z. B.", "Dr.") and German ordinals ("am 3. Mai") do not end one.
func NewChunker(opt ChunkerOptions) Chunker { return &chunker{opt: opt} }

type chunker struct {
	opt     ChunkerOptions
	buf     []rune
	carry   string // short sentences waiting to be merged into the next one
	emitted int
}

var abbreviations = map[string]bool{
	"z.b": true, "d.h": true, "u.a": true, "z.t": true, "i.d.r": true, "o.ä": true, "s.o": true, "v.a": true,
	"dr": true, "prof": true, "bzw": true, "ca": true, "usw": true, "nr": true, "vgl": true,
	"evtl": true, "ggf": true, "etc": true, "inkl": true, "max": true, "min": true, "str": true,
	"hr": true, "fr": true, "mr": true, "mrs": true, "ms": true, "st": true, "tel": true, "ggü": true,
	"e.g": true, "i.e": true, "vs": true, "mio": true, "mrd": true, "jh": true, "bsp": true, "sog": true,
}

var months = map[string]bool{
	"januar": true, "februar": true, "märz": true, "april": true, "mai": true, "juni": true, "juli": true,
	"august": true, "september": true, "oktober": true, "november": true, "dezember": true,
}

func (c *chunker) Push(piece string) []string {
	c.buf = append(c.buf, []rune(piece)...)
	var out []string
	for {
		cut := c.findCut()
		if cut < 0 {
			return out
		}
		sentence := string(c.buf[:cut])
		c.buf = c.buf[cut:]
		if s, ok := c.accept(sentence, false); ok {
			out = append(out, s)
		}
	}
}

func (c *chunker) Flush() []string {
	rest := string(c.buf)
	c.buf = nil
	var out []string
	if s, ok := c.accept(rest, true); ok {
		out = append(out, s)
	}
	return out
}

// accept cleans a sentence, merges short ones and reports whether to emit now.
func (c *chunker) accept(sentence string, last bool) (string, bool) {
	s := cleanForSpeech(sentence)
	if s == "" {
		if last && c.carry != "" {
			s, c.carry = c.carry, ""
			c.emitted++
			return s, true
		}
		return "", false
	}
	if c.carry != "" {
		s = c.carry + " " + s
		c.carry = ""
	}
	if !last && wordCount(s) < c.opt.MinWords {
		c.carry = s
		return "", false
	}
	c.emitted++
	return s, true
}

// findCut returns the rune index just after the end of the first complete sentence, or -1.
func (c *chunker) findCut() int {
	b := c.buf
	for i, r := range b {
		switch r {
		case '\n':
			return i + 1
		case '.', '!', '?', '…':
			j := i + 1
			for j < len(b) && strings.ContainsRune("\"'”“)»*_", b[j]) { // closing quotes and markdown
				j++
			}
			if j >= len(b) {
				return -1 // need to see what follows
			}
			if !unicode.IsSpace(b[j]) {
				continue // "3.5", "z.B", "e.V."
			}
			k := j
			for k < len(b) && unicode.IsSpace(b[k]) && b[k] != '\n' {
				k++
			}
			if k >= len(b) {
				return -1 // wait for the next word
			}
			if r == '.' && c.notAnEnd(b[:i], b[k:]) {
				continue
			}
			return j
		case ',', ';', ':':
			if c.opt.EarlyClauseWords > 0 && c.emitted == 0 && c.carry == "" &&
				i+1 < len(b) && unicode.IsSpace(b[i+1]) && wordCount(string(b[:i])) >= c.opt.EarlyClauseWords {
				return i + 1
			}
		}
	}
	return -1
}

// notAnEnd decides whether a '.' after before and ahead of next is an abbreviation or ordinal.
func (c *chunker) notAnEnd(before, next []rune) bool {
	word := lastWord(before)
	if word == "" {
		return false
	}
	if abbreviations[strings.ToLower(word)] {
		return true
	}
	if r := []rune(word); len(r) == 1 && unicode.IsLetter(r[0]) { // "z. B.", "d. h.", "u. a."
		return true
	}
	if isDigits(word) { // ordinal: "am 3. Mai", "der 5. Platz"
		nextWord := firstWord(next)
		if nextWord == "" {
			return false
		}
		r := []rune(nextWord)[0]
		return unicode.IsLower(r) || months[strings.ToLower(nextWord)]
	}
	return false
}

func lastWord(r []rune) string {
	end := len(r)
	i := end
	for i > 0 && !unicode.IsSpace(r[i-1]) {
		i--
	}
	return strings.Trim(string(r[i:end]), "\"'„“”(»«")
}

func firstWord(r []rune) string {
	i := 0
	for i < len(r) && !unicode.IsSpace(r[i]) {
		i++
	}
	return strings.Trim(string(r[:i]), "\"'„“”(»«.,;:!?")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func wordCount(s string) int { return len(strings.Fields(s)) }

var (
	mdLink   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	mdMarks  = strings.NewReplacer("**", "", "__", "", "*", "", "`", "", "#", "")
	bulletRe = regexp.MustCompile(`^\s*[-•]\s+`)
)

// cleanForSpeech drops markdown that a voice would read aloud ("Stern") and returns "" for text
// without a letter or digit.
func cleanForSpeech(s string) string {
	s = bulletRe.ReplaceAllString(s, "")
	s = mdLink.ReplaceAllString(s, "$1")
	s = mdMarks.Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return s
		}
	}
	return ""
}
