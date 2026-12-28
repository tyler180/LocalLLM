// Package tags computes the required tags and plans a non-destructive merge
// against a resource's existing tags.
package tags

import (
	"errors"
	"fmt"

	"github.com/example/tag-compliance/internal/config"
	"github.com/example/tag-compliance/internal/event"
)

var ErrUnmappedAccount = errors.New("account has no environment mapping")

// Conflict records a required tag that already exists with a different value.
// The existing value is preserved; the conflict is reported, not overwritten.
type Conflict struct {
	Key      string `json:"key"`
	Existing string `json:"existing"`
	Expected string `json:"expected"`
}

// Desired returns the three required tags for a parsed event, or an error
// when the source account has no environment mapping or the caller cannot
// be identified.
func Desired(cfg *config.Config, ev *event.ParsedEvent) (map[string]string, error) {
	env, ok := cfg.EnvironmentFor(ev.SourceAccount)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnmappedAccount, ev.SourceAccount)
	}
	createdBy := ev.UserIdentity.CreatedBy()
	if createdBy == "" {
		return nil, errors.New("cannot derive createdby from caller identity")
	}
	if cfg.ManagedBy == "" {
		return nil, errors.New("managedby is not configured")
	}
	return map[string]string{
		"environment": env,
		"managedby":   cfg.ManagedBy,
		"createdby":   createdBy,
	}, nil
}

// Plan returns the subset of desired tags that should be written (missing or
// empty on the resource) and the conflicts for desired tags that already
// exist with a different, non-empty value. Existing tags are never deleted
// and non-required tags are untouched.
func Plan(existing, desired map[string]string) (toApply map[string]string, conflicts []Conflict) {
	toApply = map[string]string{}
	for _, key := range []string{"environment", "managedby", "createdby"} {
		want, ok := desired[key]
		if !ok || want == "" {
			continue
		}
		if cur, present := existing[key]; present && cur != "" {
			if cur != want {
				conflicts = append(conflicts, Conflict{Key: key, Existing: cur, Expected: want})
			}
			continue // preserve existing value
		}
		toApply[key] = want
	}
	return toApply, conflicts
}
