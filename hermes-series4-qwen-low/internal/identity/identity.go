// Package identity derives the createdby tag value from a CloudTrail
// userIdentity, correctly handling IAM users, assumed roles (including
// role chaining via sessionContext.sessionIssuer), root accounts, and
// service principals.
package identity

import (
	"strings"

	"tagcompliance/internal/events"
)

// DerivedBy returns the tag-safe value for the createdby tag.
//
// Precedence:
//  1. Role-chained sessions: if sessionContext.sessionIssuer.arn is present,
//     the identity that *created the session* (the issuing role) is the
//     meaningful creator, e.g. "assumed-role/OrgRole".
//  2. AssumedRole without chaining: "assumed-role/<RoleName>".
//  3. IAMUser: "iam-user/<userName or principalId>".
//  4. Service-invoked calls (invokedBy set): "service/<invokedBy>".
//  5. Root: "root".
//  6. Fallback: sanitized principalId or ARN, else "unknown".
func DerivedBy(c events.Caller) string {
	if c.SessionIssuerARN != "" {
		if role := roleNameFromARN(c.SessionIssuerARN); role != "" {
			return sanitize("assumed-role/" + role)
		}
	}
	switch {
	case strings.EqualFold(c.Type, "AssumedRole"):
		if role := roleNameFromARN(c.ARN); role != "" {
			return sanitize("assumed-role/" + role)
		}
		return sanitize("assumed-role/unknown")
	case strings.EqualFold(c.Type, "IAMUser"):
		name := c.UserName
		if name == "" {
			name = c.PrincipalID
		}
		if name == "" {
			name = resourceFromARN(c.ARN)
		}
		if name == "" {
			return "iam-user/unknown"
		}
		return sanitize("iam-user/" + name)
	case c.InvokedBy != "":
		return sanitize("service/" + c.InvokedBy)
	case strings.EqualFold(c.Type, "Root"):
		return "root"
	default:
		if c.PrincipalID != "" {
			return sanitize(c.PrincipalID)
		}
		if c.ARN != "" {
			return sanitize(c.ARN)
		}
		return "unknown"
	}
}

// roleNameFromARN extracts the role name from an IAM or STS ARN, e.g.
// "arn:aws:sts::123456789012:assumed-role/MyRole/session" -> "MyRole" and
// "arn:aws:iam::123456789012:role/OrgRole" -> "OrgRole".
func roleNameFromARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) < 6 {
		return ""
	}
	res := parts[5]
	seg := strings.SplitN(res, "/", 3)
	if len(seg) >= 2 && (seg[0] == "assumed-role" || seg[0] == "role") {
		return seg[1]
	}
	return ""
}

func resourceFromARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) < 6 {
		return ""
	}
	return parts[5]
}

// sanitize makes a value legal for an AWS tag: only letters, digits, and
// spaces plus the +=.:/@_- characters are allowed, max 256 chars.
func sanitize(v string) string {
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case strings.ContainsRune(" +=.:/@_-", r):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
		if b.Len() >= 256 {
			break
		}
	}
	out := b.String()
	if len(out) > 256 {
		out = out[:256]
	}
	if out == "" {
		return "unknown"
	}
	return out
}
