package events

import "errors"

// errorAs is errors.As, isolated so tests read cleanly.
func errorAs(err error, target any) bool { return errors.As(err, target) }
