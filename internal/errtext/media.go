// Package errtext removes signed media URLs from playback errors.
package errtext

import "regexp"

// The opaque capability of a local route is in its path. Strip the whole
// link, even when no query is present, and keep the surrounding diagnosis.
var link = regexp.MustCompile(`(?i)\b(?:https?|skd)://[^\s"<>]*`)

func Message(s string) string {
	return link.ReplaceAllString(s, "<URL>")
}

type masked struct {
	text  string
	cause error
}

func (e masked) Error() string { return e.text }
func (e masked) Unwrap() error { return e.cause }

// Media preserves the underlying cause for cancellation, retry and status
// classification. Callers should log the returned error, never its cause.
func Media(err error) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	if safe := Message(raw); safe != raw {
		return masked{text: safe, cause: err}
	}
	return err
}
