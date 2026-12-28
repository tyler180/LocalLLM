// Package identity derives the "createdby" tag value from a CloudTrail
// userIdentity block, including assumed roles and role chaining.
package identity

import (
	"strings"
)

// UserIdentity mirrors the CloudTrail userIdentity structure carried inside an
// EventBridge "AWS API Call via CloudTrail" detail.
type UserIdentity struct {
	Type           string          `json:"type"`
	ARN            string          `json:"arn"`
	AccountID      string          `json:"accountId"`
	AccessKeyID    string          `json:"accessKeyId"`
	PrincipalID    string          `json:"principalId"`
	SessionContext *SessionContext `json:"sessionContext,omitempty"`
}

// SessionContext describes the session under which an assumed role operated.
type SessionContext struct {
	SessionIssuer *SessionIssuer `json:"sessionIssuer,omitempty"`
	Attributes    map[string]any `json:"attributes,omitempty"`
}

// SessionIssuer identifies the role (or chain member) that issued the session.
type SessionIssuer struct {
	Type        string `json:"type"`
	ARN         string `json:"arn"`
	AccountID   string `json:"accountId"`
	UserID      string `json:"principalId"`
	SessionName string `json:"sessionName,omitempty"`
}

// Caller is the normalized caller identity of the event.
type Caller struct {
	Type      string
	ARN       string
	AccountID string
}

// Parse converts a raw UserIdentity into a Caller.
func Parse(u UserIdentity) Caller {
	return Caller{Type: u.Type, ARN: u.ARN, AccountID: u.AccountID}
}

// CreatedBy derives the createdby tag value from the caller identity.
//
// Derivation rules (documented in the README):
//
//   - AssumedRole (direct or chained): "assumed-role/<RoleName>/<SessionName>"
//     taken from the STS assumed-role ARN, e.g.
//     arn:aws:sts::111122223333:assumed-role/OrgAccess/session-abc becomes
//     assumed-role/OrgAccess/session-abc. Role chaining (a role assumed by
//     another role) produces the same shape using the effective session ARN,
//     which is the identity that actually made the call.
//   - IAM user: "iam-user/<userName>".
//   - Direct role session without STS ARN: "role/<roleName>".
//   - Service principal / unknown: "service/<principal or type>".
func (c Caller) CreatedBy() string {
	arn := c.ARN
	switch {
	case strings.Contains(arn, ":assumed-role/"):
		// arn:aws:sts::<acct>:assumed-role/<role>/<session>
		rest := arn[strings.Index(arn, ":assumed-role/")+len(":assumed-role/"):]
		parts := strings.SplitN(rest, "/", 2)
		role := parts[0]
		session := ""
		if len(parts) == 2 {
			session = parts[1]
		}
		if role == "" {
			break
		}
		if session == "" {
			return "assumed-role/" + role
		}
		return "assumed-role/" + role + "/" + session
	case strings.Contains(arn, ":user/"):
		// IAM user names may contain path slashes (user/admin/alice); keep
		// the full path after ":user/".
		name := arn[strings.Index(arn, ":user/")+len(":user/"):]
		if name != "" {
			return "iam-user/" + name
		}
	case strings.Contains(arn, ":role/"):
		name := arn[strings.Index(arn, ":role/")+len(":role/"):]
		if name != "" {
			return "role/" + name
		}
	}
	if c.Type != "" {
		return "service/" + c.Type
	}
	return "unknown"
}
