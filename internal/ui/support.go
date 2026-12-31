package ui

import "strings"

// support is where "buy the author a coffee" leads, per window language. The
// app never contacts these pages itself: a click opens one in the user's own
// browser. A language without a link uses the other one; with no link at all
// the window does not mention it.
//
// Any page that takes the money will do, e.g. "https://afdian.com/a/name".
var support = map[string]string{
	"zh": "https://afdian.com/a/rollcall",
	"en": "",
}

func supportLink(lang string) string {
	for _, l := range []string{lang, "zh", "en"} {
		if link := support[l]; strings.HasPrefix(link, "https://") {
			return link
		}
	}
	return ""
}
