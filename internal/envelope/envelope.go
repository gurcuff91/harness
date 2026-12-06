// Package envelope keeps text from outside inside the tag that wraps it.
//
// A prompt that comes from somewhere other than the person (a Slack or Telegram
// message, a colleague, a fired schedule) is wrapped in a tag that says where it
// came from, and the model is told that only text inside that tag has that
// origin's authority. That holds only if the text itself cannot close the tag
// or open another one.
package envelope

import "regexp"

// For returns the function that neutralizes tag in a body: every opening or
// closing use of the tag (`<tag`, `</tag`, and tags that extend it with a
// hyphen such as `<tag-attach`), in any letter case, gets a backslash after
// the `<`, so it no longer reads as markup. The text stays readable and
// nothing else changes; a longer word (`<tagged`) is not the tag and is left
// alone.
func For(tag string) func(string) string {
	re := regexp.MustCompile(`(?i)</?` + regexp.QuoteMeta(tag))
	return func(body string) string {
		idx := re.FindAllStringIndex(body, -1)
		if idx == nil {
			return body
		}
		var b []byte
		last := 0
		for _, m := range idx {
			// The tag itself, not a longer word: what follows must not be a
			// letter or a digit ("<slackware" is not "<slack"). The next
			// character is only LOOKED at, never consumed, so two tags in a
			// row are both caught.
			if m[1] < len(body) && isWord(body[m[1]]) {
				continue
			}
			b = append(b, body[last:m[0]+1]...)
			b = append(b, '\\')
			last = m[0] + 1
		}
		if b == nil {
			return body
		}
		return string(append(b, body[last:]...))
	}
}

func isWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
