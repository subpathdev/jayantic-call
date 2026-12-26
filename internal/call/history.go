package call

import "time"

// spoken is a sentence that was sent to the client, with the length of its clip.
type spoken struct {
	text string
	dur  time.Duration
}

// heardSentences returns the sentences that were played to their end when played of audio
// reached the listener. A sentence cut off in the middle is not kept ("whole sentences played
// plus nothing of the rest", design note section 2).
func heardSentences(clips []spoken, played time.Duration) []string {
	var out []string
	var end time.Duration
	for _, c := range clips {
		end += c.dur
		if end > played+time.Millisecond {
			break
		}
		out = append(out, c.text)
	}
	return out
}

// trimHistory keeps at most max messages (max <= 0 keeps all), dropping the oldest question and
// answer first so the history starts with a user message.
func trimHistory(h []Message, max int) []Message {
	if max <= 0 || len(h) <= max {
		return h
	}
	h = h[len(h)-max:]
	for len(h) > 0 && h[0].Role != RoleUser {
		h = h[1:]
	}
	return h
}
