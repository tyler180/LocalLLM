// Package identity normalizes CloudTrail caller identities into the values
// used for the createdby tag, including callers that acted through assumed
// roles.
package identity

import (
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/model"
)

const (
	// MaxTagValueLength is the AWS limit for tag values.
	MaxTagValueLength = 256
	// UnknownPrincipal is used when no caller information is available.
	UnknownPrincipal = "unknown"
)

// CreatedBy derives the createdby tag value from a caller identity.
//
// Preference order:
//  1. the session issuer ARN — the real principal behind an assumed role
//     (a human user, or an upstream role in a role chain);
//  2. the principal ARN, with STS assumed-role ARNs normalized to the
//     underlying IAM role (session names are dropped so the value is stable);
//  3. the access key ID, then the account ID, as last resorts.
func CreatedBy(c model.Caller) string {
	if c.SessionIssuerARN != "" {
		return NormalizePrincipalARN(c.SessionIssuerARN)
	}
	if c.PrincipalARN != "" {
		return NormalizePrincipalARN(c.PrincipalARN)
	}
	if c.AccessKeyID != "" {
		return "accesskey:" + c.AccessKeyID
	}
	if c.AccountID != "" {
		return "account:" + c.AccountID
	}
	return UnknownPrincipal
}

// NormalizePrincipalARN rewrites STS assumed-role ARNs of the form
//
//	arn:partition:sts:region:account:assumed-role/RoleName/SessionName
//
// into the underlying role ARN
//
//	arn:partition:iam::account:role/RoleName
//
// Any other input is returned unchanged.
func NormalizePrincipalARN(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 || parts[2] != "sts" {
		return arn
	}
	resource := parts[5]
	if !strings.HasPrefix(resource, "assumed-role/") {
		return arn
	}
	rest := strings.TrimPrefix(resource, "assumed-role/")
	role := rest
	if i := strings.Index(rest, "/"); i >= 0 {
		role = rest[:i]
	}
	if role == "" {
		return arn
	}
	parts[2] = "iam"
	parts[5] = "role/" + role
	return strings.Join(parts, ":")
}

// ParseAccount returns the account ID component of an ARN, or "" if the ARN
// is malformed.
func ParseAccount(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 5 || parts[4] == "" {
		return ""
	}
	return parts[4]
}

// SanitizeTagValue makes v safe to use as an AWS tag value: characters
// outside the EC2/RDS allowed set (+- = . _ : / @, letters, digits, space)
// are replaced with "_", and the result is truncated to 256 characters.
func SanitizeTagValue(v string) string {
	var b strings.Builder
	b.Grow(len(v))
	written := 0
	for _, r := range v {
		if written >= MaxTagValueLength {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case strings.ContainsRune(" +-.=:_/@", r):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
		written++
	}
	return b.String()
}
