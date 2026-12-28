// Package resolver derives the pipeline's view of an event: target account,
// region, caller identity (including assumed-role chains), and whether the
// resource is Auto Scaling managed.
package resolver

import (
	"fmt"
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/models"
)

// Resolved is the normalized view of one CloudTrail event.
type Resolved struct {
	// AccountID owns the resource (CloudTrail recipientAccountId).
	AccountID string
	// Region the event/resource was issued in.
	Region string
	// Caller is the createdby value derived from the identity.
	Caller string
	// CallerARN is the raw identity ARN (diagnostics).
	CallerARN string
	// CallerType is the CloudTrail identity type.
	CallerType string
	// ASGManaged is true when the event shows Auto Scaling ownership.
	ASGManaged bool
	// ASGGroup is the autoscaling group name when detected.
	ASGGroup string
}

const asgTagKey = "aws:autoscaling:groupName"

// Resolve extracts account, region, caller and ASG ownership from an event.
func Resolve(e models.CloudTrailEvent) (Resolved, error) {
	r := Resolved{
		AccountID:  e.RecipientAccount,
		Region:     e.AWSRegion,
		CallerARN:  e.UserIdentity.ARN,
		CallerType: e.UserIdentity.Type,
	}
	if r.AccountID == "" {
		return r, fmt.Errorf("event %s: no recipientAccountId", e.EventID)
	}
	if r.Region == "" {
		return r, fmt.Errorf("event %s: no awsRegion", e.EventID)
	}
	r.Caller = CallerFromIdentity(e.UserIdentity)

	// ASG detection: either the create request carried the autoscaling
	// group tag, or the created instances already carry it.
	if g := tagValue(e.RequestParameters, asgTagKey); g != "" {
		r.ASGManaged = true
		r.ASGGroup = g
	} else if g := instanceASGTag(e); g != "" {
		r.ASGManaged = true
		r.ASGGroup = g
	}
	return r, nil
}

// CallerFromIdentity derives the createdby value from a CloudTrail
// user identity, including assumed-role sessions:
//
//	AssumedRole  -> assumed-role/<RoleName>/<SessionName>
//	IAMUser      -> iam-user/<userName or principalId>
//	Root         -> root-account/<accountId>
//	AWS service  -> service/<invokedBy or source>
func CallerFromIdentity(id models.UserIdentity) string {
	arn := id.ARN
	switch {
	case id.Type == "AssumedRole" || strings.Contains(arn, ":assumed-role/"):
		// arn:aws:sts::123456789012:assumed-role/PlatformAdmin/session-abc
		if role, session, ok := splitAssumedRole(arn); ok {
			return fmt.Sprintf("assumed-role/%s/%s", role, session)
		}
		return fmt.Sprintf("assumed-role/%s", arn)
	case id.Type == "IAMUser":
		if id.ARN != "" {
			if u := lastSegment(id.ARN); u != "" {
				return "iam-user/" + u
			}
		}
		if id.PrincipalID != "" {
			return "iam-user/" + id.PrincipalID
		}
		return "iam-user/unknown"
	case id.Type == "Root":
		return "root-account/" + id.AccountID
	default:
		if src := invokedBy(id); src != "" {
			return "service/" + src
		}
		return "unknown/" + id.Type
	}
}

func invokedBy(id models.UserIdentity) string {
	// CloudTrail puts the invoking service in userIdentity.invokedBy or
	// additionalEventData; we only have the typed fields here, so fall
	// back to the ARN service segment.
	if id.ARN != "" {
		parts := strings.SplitN(id.ARN, ":", 6)
		if len(parts) >= 5 && parts[4] != "" {
			return parts[4]
		}
	}
	return ""
}

func splitAssumedRole(arn string) (role, session string, ok bool) {
	// arn:aws:sts::acct:assumed-role/RoleName/SessionName
	idx := strings.Index(arn, ":assumed-role/")
	if idx < 0 {
		return "", "", false
	}
	rest := arn[idx+len(":assumed-role/"):]
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func lastSegment(arn string) string {
	if i := strings.LastIndex(arn, "/"); i >= 0 && i < len(arn)-1 {
		return arn[i+1:]
	}
	if i := strings.LastIndex(arn, ":"); i >= 0 && i < len(arn)-1 {
		return arn[i+1:]
	}
	return ""
}

// tagValue digs a tag key out of a requestParameters map that may carry
// tagSpecifications (EC2) or tags (RDS) lists.
func tagValue(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	if v, ok := findTagInAny(params["tagSpecifications"], key); ok {
		return v
	}
	if v, ok := findTagInAny(params["tags"], key); ok {
		return v
	}
	return ""
}

// findTagInAny walks the assorted tag shapes CloudTrail uses:
//
//	tagSpecifications: [{"ResourceType":"instance","Tag":[{"Key":..,"Value":..}]}]
//	tags: [{"Key":..,"Value":..}]
func findTagInAny(v any, key string) (string, bool) {
	switch t := v.(type) {
	case []any:
		for _, item := range t {
			if s, ok := findTagInAny(item, key); ok {
				return s, true
			}
		}
	case map[string]any:
		if k, _ := t["Key"].(string); k == key {
			if val, ok := t["Value"].(string); ok {
				return val, true
			}
			return "", true
		}
		for _, item := range t {
			if s, ok := findTagInAny(item, key); ok {
				return s, true
			}
		}
	}
	return "", false
}

func instanceASGTag(e models.CloudTrailEvent) string {
	set, ok := e.ResponseElements["instancesSet"].(map[string]any)
	if !ok {
		return ""
	}
	items, ok := set["items"].([]any)
	if !ok {
		return ""
	}
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		tagSet, ok := m["tagSet"].(map[string]any)
		if !ok {
			continue
		}
		if g := tagValue(tagSet, asgTagKey); g != "" {
			return g
		}
	}
	return ""
}

// ExistingTagsFromRequest extracts the tags that were attached at creation
// time (tagSpecifications / tags in requestParameters) as a flat map. These
// are the "existing valid tags" the pipeline must preserve.
func ExistingTagsFromRequest(e models.CloudTrailEvent) map[string]string {
	out := map[string]string{}
	collectTags(e.RequestParameters["tagSpecifications"], out)
	collectTags(e.RequestParameters["tags"], out)
	return out
}

func collectTags(v any, out map[string]string) {
	switch t := v.(type) {
	case []any:
		for _, item := range t {
			collectTags(item, out)
		}
	case map[string]any:
		if k, ok := t["Key"].(string); ok {
			if val, ok := t["Value"].(string); ok {
				out[k] = val
			} else {
				out[k] = ""
			}
			return
		}
		for _, item := range t {
			collectTags(item, out)
		}
	}
}
