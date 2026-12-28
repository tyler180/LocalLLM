// Package tags computes the required tags for a CloudTrail event and
// decides, against the resource's existing tags, what must be written.
// Policy (documented in the README):
//   - environment comes from the account mapping and is authoritative in
//     the sense that a missing value is filled in. An existing non-empty
//     environment that disagrees with the mapping is a conflict: the
//     existing value is preserved and the conflict is reported, never
//     silently overwritten.
//   - managedby and createdby, when present and non-empty, are preserved
//     exactly; only missing values are filled in.
//   - createdby is derived from the CloudTrail caller, including assumed
//     roles (userIdentity.arn, falling back to principalId, then account).
package tags

import (
	"fmt"
	"strings"

	"github.com/example/tag-compliance/internal/eventparse"
)

const (
	KeyEnvironment = "environment"
	KeyManagedBy   = "managedby"
	KeyCreatedBy   = "createdby"
)

// Desired returns the three required tags for an event, or an error when
// the caller cannot be identified.
func Desired(ev *eventparse.Event, environment, managedBy string) (map[string]string, error) {
	createdBy, err := CreatedBy(ev)
	if err != nil {
		return nil, err
	}
	if environment == "" {
		return nil, fmt.Errorf("no environment configured for account %s", ev.SourceAccount())
	}
	if managedBy == "" {
		return nil, fmt.Errorf("managedby value is not configured")
	}
	return map[string]string{
		KeyEnvironment: environment,
		KeyManagedBy:   managedBy,
		KeyCreatedBy:   createdBy,
	}, nil
}

// CreatedBy derives the createdby value from the event's caller.
// Precedence: userIdentity.arn, then principalId, then accountId. For an
// AssumedRole caller the ARN (arn:aws:sts::<acct>:assumed-role/<role>/<session>)
// or the "<role>:<session>" principalId both identify the session that
// launched the resource.
func CreatedBy(ev *eventparse.Event) (string, error) {
	ui := ev.UserIdentity
	switch {
	case ui.ARN != "":
		return ui.ARN, nil
	case ui.PrincipalID != "":
		return ui.PrincipalID, nil
	case ui.AccountID != "":
		return "account:" + ui.AccountID, nil
	default:
		return "", fmt.Errorf("event %s/%s has no identifiable caller (userIdentity is empty)", ev.EventSource, ev.EventName)
	}
}

// Diff compares desired tags against existing tags and returns the subset
// that must be written plus any conflicts. A tag is "missing" when absent
// or empty. Existing non-empty values are preserved; an existing
// environment that differs from the desired one is reported as a conflict
// and is not written.
func Diff(desired, existing map[string]string) (add map[string]string, conflicts []string) {
	add = map[string]string{}
	for k, want := range desired {
		have, present := existing[k]
		if !present || strings.TrimSpace(have) == "" {
			add[k] = want
			continue
		}
		if k == KeyEnvironment && have != want {
			conflicts = append(conflicts, fmt.Sprintf("environment: existing %q != mapping-derived %q (preserved)", have, want))
		}
	}
	return add, conflicts
}

// FromKeyValues converts CloudTrail [{"key","value"}] tag lists to a map.
func FromKeyValues(list []eventparse.KeyValue) map[string]string {
	out := make(map[string]string, len(list))
	for _, kv := range list {
		if kv.Key != "" {
			out[kv.Key] = kv.Value
		}
	}
	return out
}

// HasASGTag reports whether a tag list marks a resource as managed by
// Auto Scaling. RunInstances events launched by an ASG carry
// aws:autoscaling:groupName on the instance item.
func HasASGTag(list []eventparse.KeyValue) bool {
	for _, kv := range list {
		if kv.Key == "aws:autoscaling:groupName" || strings.HasPrefix(kv.Key, "aws:autoscaling:") {
			return true
		}
	}
	return false
}
