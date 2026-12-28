// Package identity derives the "createdby" tag value from the CloudTrail
// caller identity, including assumed-role and role-chaining scenarios.
package identity

import (
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/events"
)

// CreatedBy derives a stable createdby value from a caller identity.
//
// Rules, in priority order:
//
//  1. invokedBy set (an AWS service assumed the role or invoked on the
//     caller's behalf) -> "service/<invokedBy>"
//  2. AssumedRole -> "assumed-role/<RoleName>" using the role from the
//     identity ARN, falling back to the session issuer ARN (role chaining)
//  3. IAMUser -> "iam-user/<UserName>"
//  4. AWSAccount (root) -> "root-account/<AccountId>"
//  5. Service / AWSService -> "service/<PrincipalID or service from ARN>"
//  6. Federated -> "federated/<PrincipalID>"
//  7. anything else -> "unknown/<type>" (or "unknown/missing-identity")
func CreatedBy(u events.UserIdentity) string {
	if u.InvokedBy != "" {
		return "service/" + u.InvokedBy
	}
	switch u.Type {
	case "AssumedRole":
		if role := roleNameFromARN(u.ARN); role != "" {
			return "assumed-role/" + role
		}
		if issuer := u.SessionContextARN(); issuer != "" {
			if role := roleNameFromARN(issuer); role != "" {
				return "assumed-role/" + role
			}
		}
		return "assumed-role/unknown"
	case "IAMUser":
		if user := userNameFromARN(u.ARN); user != "" {
			return "iam-user/" + user
		}
		if u.PrincipalID != "" {
			return "iam-user/" + u.PrincipalID
		}
		return "iam-user/unknown"
	case "AWSAccount":
		if acct := events.AccountFromARN(u.ARN); acct != "" {
			return "root-account/" + acct
		}
		if u.AccountID != "" {
			return "root-account/" + u.AccountID
		}
		return "root-account/unknown"
	case "Service", "AWSService":
		if u.PrincipalID != "" {
			return "service/" + u.PrincipalID
		}
		if svc := serviceFromARN(u.ARN); svc != "" {
			return "service/" + svc
		}
		return "service/unknown"
	case "Federated":
		if u.PrincipalID != "" {
			return "federated/" + u.PrincipalID
		}
		return "federated/unknown"
	default:
		if u.Type == "" {
			return "unknown/missing-identity"
		}
		return "unknown/" + u.Type
	}
}

// Chain describes the assumed-role chain for structured logging.
type Chain struct {
	CreatedBy  string `json:"createdby"`
	RoleARN    string `json:"role_arn,omitempty"`
	IssuerARN  string `json:"issuer_arn,omitempty"`
	IssuerType string `json:"issuer_type,omitempty"`
}

// ChainOf returns the createdby value plus chain metadata for logs.
func ChainOf(u events.UserIdentity) Chain {
	c := Chain{CreatedBy: CreatedBy(u), RoleARN: u.ARN}
	if u.SessionContext != nil && u.SessionContext.SessionIssuer != nil {
		c.IssuerARN = u.SessionContext.SessionIssuer.ARN
		c.IssuerType = u.SessionContext.SessionIssuer.Type
	}
	return c
}

// roleNameFromARN extracts the role name from an assumed-role or IAM role ARN.
// For "assumed-role/RoleName/session-name" ARNs only the role name is
// returned; the session component is dropped so createdby stays stable
// across sessions of the same role.
func roleNameFromARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) < 6 {
		return ""
	}
	seg := strings.SplitN(parts[5], "/", 3)
	if len(seg) < 2 || seg[1] == "" {
		return ""
	}
	switch seg[0] {
	case "assumed-role", "role":
		return seg[1]
	}
	return ""
}

// userNameFromARN extracts the user name from an IAM user ARN.
func userNameFromARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) < 6 {
		return ""
	}
	seg := strings.SplitN(parts[5], "/", 2)
	if len(seg) < 2 || seg[1] == "" {
		return ""
	}
	if seg[0] == "user" {
		return seg[1]
	}
	return ""
}

// serviceFromARN extracts the owning AWS service from an ARN. Service-linked
// role ARNs have the shape
// "arn:aws:iam::<account>:role/aws-service-role/<service>/<role-name>"; for
// those the service segment is returned. Otherwise the service portion of the
// ARN (position 2, e.g. "s3") is returned.
func serviceFromARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) < 6 {
		return ""
	}
	seg := strings.SplitN(parts[5], "/", 3)
	if len(seg) == 3 && seg[0] == "role" && seg[1] == "aws-service-role" {
		// seg[2] is "<service>/<role-name>"; the service owns the role.
		service, _, _ := strings.Cut(seg[2], "/")
		return service
	}
	if len(parts) < 3 {
		return ""
	}
	return parts[2]
}
