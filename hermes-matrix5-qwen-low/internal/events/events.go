// Package events parses EventBridge-wrapped CloudTrail API call events and
// extracts the resources a tag enforcement run must act on.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ResourceKind identifies the type of AWS resource being tagged.
type ResourceKind string

const (
	KindEC2Instance ResourceKind = "ec2-instance"
	KindEBSVolume   ResourceKind = "ebs-volume"
	KindRDSDB       ResourceKind = "rds-db"
)

// ErrUnsupportedEvent is returned when the CloudTrail event names an API the
// pipeline does not manage. It is permanent: redelivery will not help.
var ErrUnsupportedEvent = errors.New("unsupported event")

// ErrMalformedEvent is returned when a message body cannot be parsed.
var ErrMalformedEvent = errors.New("malformed event")

// Envelope is the EventBridge delivery wrapper around a CloudTrail event.
type Envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Region     string          `json:"region"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Detail     json.RawMessage `json:"detail"`
}

// SessionIssuer describes the issuer of temporary credentials.
type SessionIssuer struct {
	Type string `json:"type"`
	Arn  string `json:"arn"`
}

// SessionContext carries assumed-role metadata.
type SessionContext struct {
	SessionIssuer SessionIssuer `json:"sessionIssuer"`
}

// UserIDentity is the CloudTrail caller identity block.
type UserIDentity struct {
	Type           string          `json:"type"`
	Arn            string          `json:"arn"`
	AccountID      string          `json:"accountId"`
	PrincipalID    string          `json:"principalId"`
	UserName       string          `json:"userName"`
	SessionContext *SessionContext `json:"sessionContext"`
}

// CloudTrailEvent is the decoded CloudTrail API call event.
type CloudTrailEvent struct {
	EventName          string          `json:"eventName"`
	EventSource        string          `json:"eventSource"`
	ErrorCode          string          `json:"errorCode"`
	AwsRegion          string          `json:"awsRegion"`
	RequestParameters  json.RawMessage `json:"requestParameters"`
	ResponseElements   map[string]any  `json:"responseElements"`
	UserIdentity       UserIDentity    `json:"userIdentity"`
	RecipientAccountID string          `json:"recipientAccountId"`
}

// Parsed is the result of parsing one SQS message body.
type Parsed struct {
	Envelope   *Envelope
	CloudTrail *CloudTrailEvent
}

// Parse decodes an SQS message body containing an EventBridge event wrapping
// a CloudTrail API call.
func Parse(body []byte) (*Parsed, error) {
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: envelope: %v", ErrMalformedEvent, err)
	}
	if len(env.Detail) == 0 {
		return nil, fmt.Errorf("%w: missing detail", ErrMalformedEvent)
	}
	var ct CloudTrailEvent
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		return nil, fmt.Errorf("%w: detail: %v", ErrMalformedEvent, err)
	}
	if ct.EventName == "" {
		return nil, fmt.Errorf("%w: missing eventName", ErrMalformedEvent)
	}
	return &Parsed{Envelope: &env, CloudTrail: &ct}, nil
}

// Resource is a single created resource extracted from an event.
type Resource struct {
	Kind ResourceKind
	ID   string
}

// ExtractResources returns the resources created by the event. RunInstances
// may create many instances; CreateVolume and CreateDBInstance create one.
func ExtractResources(ct *CloudTrailEvent) ([]Resource, error) {
	switch ct.EventName {
	case "RunInstances":
		return extractRunInstances(ct)
	case "CreateVolume":
		if id, ok := ct.ResponseElements["volumeId"].(string); ok && id != "" {
			return []Resource{{Kind: KindEBSVolume, ID: id}}, nil
		}
		return nil, fmt.Errorf("%w: CreateVolume without volumeId", ErrMalformedEvent)
	case "CreateDBInstance":
		for _, key := range []string{"dBInstanceIdentifier", "dbInstanceIdentifier", "DBInstanceIdentifier"} {
			if id, ok := ct.ResponseElements[key].(string); ok && id != "" {
				return []Resource{{Kind: KindRDSDB, ID: id}}, nil
			}
		}
		return nil, fmt.Errorf("%w: CreateDBInstance without identifier", ErrMalformedEvent)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedEvent, ct.EventName)
	}
}

func extractRunInstances(ct *CloudTrailEvent) ([]Resource, error) {
	raw, ok := ct.ResponseElements["instancesSet"]
	if !ok {
		return nil, fmt.Errorf("%w: RunInstances without instancesSet", ErrMalformedEvent)
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: instancesSet is not a list", ErrMalformedEvent)
	}
	var out []Resource
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := m["instanceId"].(string); ok && id != "" {
			out = append(out, Resource{Kind: KindEC2Instance, ID: id})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: RunInstances without instance ids", ErrMalformedEvent)
	}
	return out, nil
}

// SourceAccount resolves the account the API call was made in (where the
// created resources live). Preference: recipientAccountId, then the account
// embedded in the caller ARN, then the EventBridge delivery account.
func SourceAccount(ct *CloudTrailEvent, env *Envelope) string {
	if ct.RecipientAccountID != "" {
		return ct.RecipientAccountID
	}
	if acct := accountFromArn(ct.UserIdentity.Arn); acct != "" {
		return acct
	}
	if env != nil {
		return env.Account
	}
	return ""
}

// Region resolves the region of the event, preferring the EventBridge
// delivery region and falling back to the CloudTrail awsRegion field.
func Region(env *Envelope, ct *CloudTrailEvent) string {
	if env != nil && env.Region != "" {
		return env.Region
	}
	return ct.AwsRegion
}

// CreatedBy derives the "createdby" tag value from the caller identity,
// handling assumed roles, IAM users, federated sessions, root and services.
func CreatedBy(ct *CloudTrailEvent) string {
	ui := ct.UserIdentity
	// For AssumedRole identities the top-level arn is the STS
	// assumed-role ARN (arn:aws:sts::acct:assumed-role/Role/session); the
	// sessionIssuer arn is only the IAM role ARN. Prefer the assumed-role
	// form, falling back to session context.
	for _, arn := range []string{ui.Arn, sessionIssuerArn(ui)} {
		if role, session, ok := parseAssumedRole(arn); ok {
			if session != "" {
				return "assumed-role/" + role + "/" + session
			}
			return "assumed-role/" + role
		}
	}
	switch {
	case ui.Type == "AssumedRole":
		// ARN shape was unexpected; fall back to principal id.
		if ui.PrincipalID != "" {
			return ui.PrincipalID
		}
	case (ui.Type == "IAMUser" || ui.Type == "IAM User") && ui.UserName != "":
		return "user/" + ui.UserName
	case ui.Type == "AWS" && (ui.Arn == "" || strings.Contains(ui.Arn, ":root")):
		return "root"
	case ui.Type == "AmazonWebServicesAccount" || ui.Type == "Root":
		return "root"
	}
	if ui.PrincipalID != "" {
		return ui.PrincipalID
	}
	if ui.Arn != "" {
		return ui.Arn
	}
	return "unknown"
}

func sessionIssuerArn(ui UserIDentity) string {
	if ui.SessionContext != nil {
		return ui.SessionContext.SessionIssuer.Arn
	}
	return ""
}

// parseAssumedRole extracts role name and session from an assumed-role ARN
// of the form arn:aws:sts::123456789012:assumed-role/RoleName/SessionName.
func parseAssumedRole(arn string) (role, session string, ok bool) {
	idx := strings.Index(arn, ":assumed-role/")
	if idx < 0 {
		return "", "", false
	}
	rest := arn[idx+len(":assumed-role/"):]
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		return "", "", false
	}
	role = parts[0]
	session = ""
	if len(parts) == 2 {
		session = parts[1]
	}
	return role, session, true
}

// accountFromArn pulls the 12-digit account id out of an ARN, if present.
func accountFromArn(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) >= 5 && len(parts[4]) == 12 {
		return parts[4]
	}
	return ""
}

// RequestHasASGTag reports whether RunInstances request parameters carry the
// Auto Scaling group tag, which means the instances are ASG-managed and must
// be skipped by the pipeline.
func RequestHasASGTag(ct *CloudTrailEvent) bool {
	if len(ct.RequestParameters) == 0 {
		return false
	}
	var req struct {
		TagSpecifications []struct {
			Tags []struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"tags"`
		} `json:"tagSpecifications"`
	}
	if err := json.Unmarshal(ct.RequestParameters, &req); err != nil {
		return false
	}
	for _, spec := range req.TagSpecifications {
		for _, t := range spec.Tags {
			if t.Key == "aws:autoscaling:groupName" {
				return true
			}
		}
	}
	return false
}

// ASGTagKey is the tag Auto Scaling applies to managed instances. Resources
// carrying it at describe time are also skipped.
const ASGTagKey = "aws:autoscaling:groupName"
