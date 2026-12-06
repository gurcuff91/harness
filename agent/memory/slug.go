package memory

import (
	"errors"
	"fmt"
	"regexp"
)

// MaxSlugLen is the longest slug a memory can have.
const MaxSlugLen = 100

// ErrInvalidSlug: the slug is not a plain identifier.
var ErrInvalidSlug = errors.New("invalid memory slug")

var slugRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidateSlug says whether slug is a plain identifier: letters, digits, '.',
// '_' and '-', starting with a letter or a digit, at most MaxSlugLen. A
// session's system prompt LISTS the slugs of its memories, so a slug with a
// newline or markup would put text of its own into the prompt of every later
// session (of every project, for a global memory). Any Store that lists slugs
// to a model should refuse what this refuses.
func ValidateSlug(slug string) error {
	if len(slug) > MaxSlugLen {
		return fmt.Errorf("%w: longer than %d characters", ErrInvalidSlug, MaxSlugLen)
	}
	if !slugRe.MatchString(slug) {
		return fmt.Errorf("%w: use letters, digits, '.', '_' and '-', starting with a letter or a digit (e.g. \"db-schema\")", ErrInvalidSlug)
	}
	return nil
}
