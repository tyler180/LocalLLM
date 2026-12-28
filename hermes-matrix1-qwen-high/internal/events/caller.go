package events

import (
	"fmt"
	"strings"
)

// DeriveCaller resolves the effective caller identity of an event to a
// canonical ARN used for the createdby tag. For assumed-role sessions the
// role ARN is preferred over the STS session ARN so that createdby is stable
// across sessions.
//
// Precedence:
//  1. sessionContext.sessionIssuer.arn (assumed role, e.g. via STS)
//  2. userIdentity.arn, normalised: sts assumed-role ARNs are rewritten to
//     the underlying IAM role ARN
//  3. userIdentity.principalArn (service principals)
func DeriveCaller(ui UserIdentity) string {
	if ui.SessionContext != nil && ui.SessionContext.SessionIssuer.Arn != "" {
		return ui.SessionContext.SessionIssuer.Arn
	}
	if ui.Arn != "" {
		return NormalizePrincipalARN(ui.Arn)
	}
	return ui.PrincipalArn
}

// NormalizePrincipalARN rewrites STS assumed-role session ARNs of the form
// arn:aws:sts::{acct}:assumed-role/{RoleName}/{SessionName} into the stable
// role ARN arn:aws:iam::{acct}:role/{RoleName}. All other ARNs pass through.
func NormalizePrincipalARN(arn string) string {
	const prefix = "assumed-role/"
	idx := strings.Index(arn, prefix)
	if idx < 0 {
		return arn
	}
	rest := arn[idx+len(prefix):]
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		return arn
	}
	// arn format: arn:<partition>:sts:<region>:<account>:assumed-role/...
	arnParts := strings.SplitN(arn, ":", 6)
	if len(arnParts) != 6 {
		return arn
	}
	return fmt.Sprintf("arn:%s:iam::%s:role/%s", arnParts[1], arnParts[4], parts[0])
}

// RoleName extracts the role name from an IAM role ARN or assumed-role ARN.
func RoleName(arn string) string {
	if idx := strings.Index(arn, "assumed-role/"); idx >= 0 {
		rest := arn[idx+len("assumed-role/"):]
		if slash := strings.Index(rest, "/"); slash >= 0 {
			return rest[:slash]
		}
		return rest
	}
	if idx := strings.LastIndex(arn, ":role/"); idx >= 0 {
		return arn[idx+len(":role/"):]
	}
	return ""
}
