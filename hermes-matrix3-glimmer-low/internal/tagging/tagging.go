package tagging

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Tag is one key/value pair.
type Tag struct{ Key, Value string }

// DesiredTags computes required tags. Existing valid tags are preserved:
// a required key already present with a non-empty value is left alone and
// reported as preserved; a present-but-empty value is a conflict.
func DesiredTags(existing map[string]string, environment, managedBy, createdBy string) (toApply []Tag, preserved []string, conflicts []string, err error) {
	if environment == "" {
		return nil, nil, nil, errors.New("environment is required")
	}
	if managedBy == "" {
		return nil, nil, nil, errors.New("managedby is required")
	}
	if createdBy == "" {
		return nil, nil, nil, errors.New("createdby is required")
	}
	required := []Tag{{"environment", environment}, {"managedby", managedBy}, {"createdby", createdBy}}
	for _, t := range required {
		if v, ok := existing[t.Key]; ok {
			if v == "" {
				conflicts = append(conflicts, t.Key+": existing value is empty")
			} else if v != t.Value {
				// Preserve existing valid (non-empty) value; report conflict.
				conflicts = append(conflicts, fmt.Sprintf("%s: existing %q != desired %q (preserved)", t.Key, v, t.Value))
				preserved = append(preserved, t.Key)
			} else {
				preserved = append(preserved, t.Key)
			}
			continue
		}
		toApply = append(toApply, t)
	}
	sort.Strings(preserved)
	sort.Strings(conflicts)
	return toApply, preserved, conflicts, nil
}

// CallerFromUserIdentity derives createdby from CloudTrail userIdentity.
// Assumed-role: arn:...:assumed-role/<RoleName>/<SessionName> -> SessionName
// (falling back to RoleName). IAM user -> user name. Unknown -> principalId.
func CallerFromUserIdentity(ui map[string]any) string {
	if ui == nil {
		return ""
	}
	if t, _ := ui["type"].(string); t == "AssumedRole" {
		if arn, _ := ui["arn"].(string); arn != "" {
			if idx := strings.LastIndex(arn, "/"); idx >= 0 && idx+1 < len(arn) {
				return arn[idx+1:]
			}
		}
		if pid, _ := ui["principalId"].(string); pid != "" {
			// principalId is "<role-id>:<session>" or role ARN form.
			if i := strings.Index(pid, ":"); i >= 0 {
				return pid[i+1:]
			}
			return pid
		}
	}
	if t, _ := ui["type"].(string); t == "IAMUser" {
		if n, _ := ui["userName"].(string); n != "" {
			return n
		}
	}
	if pid, _ := ui["principalId"].(string); pid != "" {
		return pid
	}
	if arn, _ := ui["arn"].(string); arn != "" {
		if idx := strings.LastIndex(arn, "/"); idx >= 0 {
			return arn[idx+1:]
		}
	}
	return ""
}
