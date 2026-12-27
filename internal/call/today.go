package call

import (
	"fmt"
	"time"
)

var weekdays = [7]string{"Sonntag", "Montag", "Dienstag", "Mittwoch", "Donnerstag", "Freitag", "Samstag"}

// today is the sentence that tells the model the date, in the system prompt's language.
func today(now time.Time) string {
	return fmt.Sprintf("Heute ist %s, der %s.", weekdays[now.Weekday()], now.Format("2006-01-02"))
}
