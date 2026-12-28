// Package policy implements the tag compliance rules: required tags,
// createdby derivation from the CloudTrail caller identity, and merge /
// conflict planning against tags that already exist on the resource.
package policy

import (
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/cloudtrail"
)

// Required tag keys enforced by the pipeline.
const (
	TagEnvironment = "environment"
	TagManagedBy   = "managedby"
	TagCreatedBy   = "createdby"
)

// Conflict records an existing tag whose value disagrees with the required
// value. Conflicts are reported, never overwritten.
type Conflict struct {
	Key      string
	Existing string
	Desired  string
}

// Plan is the outcome of comparing desired tags against existing ones.
type Plan struct {
	// Add contains the missing required tags to apply.
	Add map[string]string
	// Preserved contains existing valid tags that are kept as-is.
	Preserved map[string]string
	// Conflicts lists existing valid tags that disagree with desired values.
	Conflicts []Conflict
}

// BuildDesired returns the required tag set for a resource.
func BuildDesired(env, managedBy, createdBy string) map[string]string {
	desired := map[string]string{}
	if strings.TrimSpace(env) != "" {
		desired[TagEnvironment] = env
	}
	if strings.TrimSpace(managedBy) != "" {
		desired[TagManagedBy] = strings.TrimSpace(managedBy)
	}
	if strings.TrimSpace(createdBy) != "" {
		desired[TagCreatedBy] = strings.TrimSpace(createdBy)
	}
	return desired
}

// PlanTags compares desired tags with tags that already exist on the
// resource:
//   - missing or empty existing tag  -> added
//   - existing equal to desired      -> preserved (idempotent no-op)
//   - existing valid but different   -> conflict, existing value wins
//   - unrelated existing tags        -> preserved untouched
func PlanTags(existing, desired map[string]string) Plan {
	plan := Plan{
		Add:       map[string]string{},
		Preserved: map[string]string{},
	}
	for key, want := range desired {
		have, ok := existing[key]
		switch {
		case !ok || strings.TrimSpace(have) == "":
			plan.Add[key] = want
		case have == want:
			plan.Preserved[key] = have
		default:
			plan.Conflicts = append(plan.Conflicts, Conflict{
				Key:      key,
				Existing: have,
				Desired:  want,
			})
		}
	}
	for key, value := range existing {
		if _, wanted := desired[key]; wanted {
			continue
		}
		if strings.TrimSpace(value) != "" {
			plan.Preserved[key] = value
		}
	}
	return plan
}

// CreatedBy derives the value of the required "createdby" tag from the
// CloudTrail caller identity, unwrapping assumed roles to the issuing
// principal where possible.
//
// Examples:
//
//	AssumedRole issued by IAM user deploy-bot  -> "iam-user/deploy-bot"
//	AssumedRole issued by role TerraformExec   -> "iam-role/TerraformExec"
//	AssumedRole without issuer info            -> "iam-role/<role name>"
//	IAMUser ci-bot                             -> "iam-user/ci-bot"
//	AWSAccount (root)                          -> "root-account"
func CreatedBy(u cloudtrail.UserIdentity) string {
	if u.Type == "AssumedRole" && u.SessionContext != nil && u.SessionContext.SessionIssuer != nil {
		if label := principalLabel(u.SessionContext.SessionIssuer.ARN,
			u.SessionContext.SessionIssuer.Type); label != "" {
			return label
		}
	}
	if label := principalLabel(u.ARN, u.Type); label != "" {
		return label
	}
	if u.PrincipalID != "" {
		return u.PrincipalID
	}
	return "unknown"
}

// principalLabel converts an ARN + identity type into a stable label.
func principalLabel(arn, identityType string) string {
	switch {
	case strings.Contains(arn, ":assumed-role/"):
		return "iam-role/" + arnSegment(arn, ":assumed-role/")
	case strings.Contains(arn, ":user/"):
		return "iam-user/" + arnSegment(arn, ":user/")
	case strings.Contains(arn, ":role/"):
		return "iam-role/" + arnSegment(arn, ":role/")
	case identityType == "AWSAccount" || strings.HasSuffix(arn, ":root"):
		return "root-account"
	default:
		return ""
	}
}

// arnSegment returns the path segment following the given marker, e.g.
// arnSegment("arn:aws:sts::1:assumed-role/Ops/session", ":assumed-role/")
// returns "Ops".
func arnSegment(arn, marker string) string {
	idx := strings.Index(arn, marker)
	if idx < 0 {
		return ""
	}
	rest := arn[idx+len(marker):]
	if slash := strings.Index(rest, "/"); slash >= 0 {
		rest = rest[:slash]
	}
	return rest
}
