package pipeline

import (
	"fmt"
	"strings"
)

// DeriveCreatedby derives the createdby tag value from the CloudTrail caller
// identity, including assumed-role sessions. The derivation is deterministic:
//
//	AssumedRole -> "assumed-role/<RoleName>/<SessionName>"
//	IAMUser     -> "iam-user/<userName>"
//	Root        -> "root"
//
// Anything else (AWSService, Federated, unknown types) is an error: the
// pipeline refuses to guess an owner and reports the message as a failure.
func DeriveCreatedby(u UserIdentity) (string, error) {
	switch strings.ToLower(u.Type) {
	case "assumedrole":
		role, session, err := parseAssumedRoleARN(u.ARN)
		if err != nil {
			return "", err
		}
		return "assumed-role/" + role + "/" + session, nil
	case "iamuser":
		name, err := lastARNSegment(u.ARN)
		if err != nil {
			return "", err
		}
		return "iam-user/" + name, nil
	case "root":
		return "root", nil
	default:
		return "", fmt.Errorf("unsupported userIdentity type %q for createdby derivation", u.Type)
	}
}

// DeriveActorARN returns the ARN of the principal that assumed the role (for
// AssumedRole identities), or an empty string when unavailable. It is used
// for structured logging, not for tagging.
func DeriveActorARN(u UserIdentity) string {
	if u.SessionContext != nil && u.SessionContext.Issuer != nil {
		return u.SessionContext.Issuer.ARN
	}
	return ""
}

// parseAssumedRoleARN extracts the role name and session name from an STS
// assumed-role ARN of the form
// arn:aws:sts::<account>:assumed-role/<RoleName>/<SessionName>.
func parseAssumedRoleARN(arn string) (role, session string, err error) {
	const marker = ":assumed-role/"
	idx := strings.Index(arn, marker)
	if idx < 0 {
		return "", "", fmt.Errorf("assumed-role ARN %q does not contain %q", arn, marker)
	}
	rest := arn[idx+len(marker):]
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("assumed-role ARN %q is missing role or session name", arn)
	}
	return parts[0], parts[1], nil
}

// lastARNSegment returns the segment after the final "/" in an ARN.
func lastARNSegment(arn string) (string, error) {
	idx := strings.LastIndex(arn, "/")
	if idx < 0 || idx == len(arn)-1 {
		return "", fmt.Errorf("ARN %q has no trailing name segment", arn)
	}
	return arn[idx+1:], nil
}
