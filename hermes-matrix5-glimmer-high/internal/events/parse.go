// Package events parses CloudTrail API events as delivered by EventBridge
// (the SQS message body is the EventBridge event JSON) and extracts the
// resource IDs and caller identity needed for tag compliance.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrMalformed marks a message that can never be processed successfully
// (bad JSON, no detail, no account/region, no caller identity). The
// handler deletes such messages instead of returning them for retry.
var ErrMalformed = errors.New("malformed event")

// Service identifiers used throughout the handler.
const (
	ServiceEC2 = "ec2"
	ServiceEBS = "ebs"
	ServiceRDS = "rds"
)

// ParsedEvent is the normalised view of an EventBridge/CloudTrail event.
type ParsedEvent struct {
	EventID     string
	DetailType  string
	Source      string // e.g. "aws.ec2"
	Account     string // source (resource-owning) account
	Region      string
	EventName   string // e.g. "RunInstances"
	EventSource string // e.g. "ec2.amazonaws.com"
	Timestamp   string

	// Service is one of ServiceEC2/ServiceEBS/ServiceRDS, or "" for
	// unsupported event names.
	Service string
	// ResourceIDs are the created resource IDs, in event order.
	ResourceIDs []string
	// CreatedBy is derived from userIdentity (see DeriveCreatedBy).
	CreatedBy string
	// UserIdentityType is the raw userIdentity.type, kept for logging.
	UserIdentityType string
}

// Supported reports whether this event names a creation API the pipeline
// tags. Everything else is skipped, not retried.
func (p *ParsedEvent) Supported() bool { return p.Service != "" }

// rawEnvelope mirrors the EventBridge event shape.
type rawEnvelope struct {
	ID         string `json:"id"`
	DetailType string `json:"detail-type"`
	Source     string `json:"source"`
	Account    string `json:"account"`
	Region     string `json:"region"`
	Time       string `json:"time"`
	Detail     struct {
		EventSource       string          `json:"eventSource"`
		EventName         string          `json:"eventName"`
		AWSRegion         string          `json:"awsRegion"`
		UserIdentity      json.RawMessage `json:"userIdentity"`
		RequestParameters json.RawMessage `json:"requestParameters"`
		ResponseElements  json.RawMessage `json:"responseElements"`
	} `json:"detail"`
}

// Parse decodes one SQS message body. A non-JSON body, a missing detail
// object, or a missing account/region is ErrMalformed (wrapped).
func Parse(body []byte) (*ParsedEvent, error) {
	var env rawEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: invalid JSON: %v", ErrMalformed, err)
	}
	if len(env.Detail.ResponseElements) == 0 && len(env.Detail.UserIdentity) == 0 && env.Detail.EventName == "" {
		return nil, fmt.Errorf("%w: missing detail", ErrMalformed)
	}
	account := env.Account
	if account == "" {
		// Fall back to userIdentity.accountId.
		if id := userIdentityField(env.Detail.UserIdentity, "accountId"); id != "" {
			account = id
		}
	}
	region := env.Region
	if region == "" {
		region = env.Detail.AWSRegion
	}
	if account == "" || region == "" {
		return nil, fmt.Errorf("%w: missing account or region", ErrMalformed)
	}
	p := &ParsedEvent{
		EventID:     env.ID,
		DetailType:  env.DetailType,
		Source:      env.Source,
		Account:     account,
		Region:      region,
		EventName:   env.Detail.EventName,
		EventSource: env.Detail.EventSource,
		Timestamp:   env.Time,
	}
	if len(env.Detail.UserIdentity) > 0 {
		p.UserIdentityType = userIdentityField(env.Detail.UserIdentity, "type")
		p.CreatedBy = DeriveCreatedBy(env.Detail.UserIdentity)
	}
	p.Service, p.ResourceIDs = extractResources(p.EventName, env.Detail.ResponseElements)
	return p, nil
}

func extractResources(eventName string, responseElements json.RawMessage) (string, []string) {
	if len(responseElements) == 0 {
		return "", nil
	}
	var resp map[string]any
	if err := json.Unmarshal(responseElements, &resp); err != nil {
		return "", nil
	}
	switch eventName {
	case "RunInstances":
		var ids []string
		// Canonical shape: instancesSet.items[].instanceId
		if items, ok := nestedSlice(resp, "instancesSet", "items"); ok {
			for _, item := range items {
				if m, ok := item.(map[string]any); ok {
					if id, _ := m["instanceId"].(string); id != "" {
						ids = append(ids, id)
					}
				}
			}
		}
		// Flattened shape: instancesSet[].instanceId
		if len(ids) == 0 {
			if items, ok := resp["instancesSet"].([]any); ok {
				for _, item := range items {
					if m, ok := item.(map[string]any); ok {
						if id, _ := m["instanceId"].(string); id != "" {
							ids = append(ids, id)
						}
					}
				}
			}
		}
		return ServiceEC2, ids
	case "CreateVolume":
		if id := nestedString(resp, "volumeId"); id != "" {
			return ServiceEBS, []string{id}
		}
		if id := nestedString(resp, "volume", "volumeId"); id != "" {
			return ServiceEBS, []string{id}
		}
		return ServiceEBS, nil
	case "CreateDBInstance":
		if id := nestedString(resp, "DBInstance", "DBInstanceIdentifier"); id != "" {
			return ServiceRDS, []string{id}
		}
		if id := nestedString(resp, "DBInstanceIdentifier"); id != "" {
			return ServiceRDS, []string{id}
		}
		return ServiceRDS, nil
	default:
		return "", nil
	}
}

func nestedString(m map[string]any, path ...string) string {
	var cur any = m
	for _, key := range path {
		next, ok := cur.(map[string]any)[key]
		if !ok {
			return ""
		}
		cur = next
	}
	s, _ := cur.(string)
	return s
}

func nestedSlice(m map[string]any, path ...string) ([]any, bool) {
	var cur any = m
	for _, key := range path {
		next, ok := cur.(map[string]any)[key]
		if !ok {
			return nil, false
		}
		cur = next
	}
	sl, ok := cur.([]any)
	return sl, ok
}

func userIdentityField(raw json.RawMessage, key string) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// DeriveCreatedBy derives a stable "who created this" string from a
// CloudTrail userIdentity object:
//
//   - IAMUser: userName
//   - AssumedRole: the session name from sessionContext.sessionName, or
//     the session segment of the ARN (assumed-role/<role>/<session>),
//     falling back to the role name
//   - AWSService: serviceName
//   - Root: "root"
//   - anything else: userName, sessionName, principalId last segment,
//     or the last ARN segment
//
// Returns "" when no usable identity is present.
func DeriveCreatedBy(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var ui map[string]any
	if err := json.Unmarshal(raw, &ui); err != nil {
		return ""
	}
	typ, _ := ui["type"].(string)
	arn, _ := ui["arn"].(string)
	switch typ {
	case "IAMUser":
		if v, _ := ui["userName"].(string); v != "" {
			return v
		}
	case "AssumedRole":
		if v, ok := nestedMapString(ui, "sessionContext", "sessionName"); ok && v != "" {
			return v
		}
		if v, ok := nestedMapString(ui, "sessionContext", "sessionIssuer", "userName"); ok && v != "" {
			return v
		}
		if name, ok := assumedRoleSession(arn); ok {
			return name
		}
		if name, ok := assumedRoleName(arn); ok {
			return name
		}
		if v, _ := ui["principalId"].(string); v != "" {
			return v
		}
	case "AWSService":
		if v, _ := ui["serviceName"].(string); v != "" {
			return v
		}
	case "Root":
		return "root"
	}
	// Generic fallbacks.
	if v, _ := ui["userName"].(string); v != "" {
		return v
	}
	if v, ok := nestedMapString(ui, "sessionContext", "sessionName"); ok && v != "" {
		return v
	}
	if v, _ := ui["principalId"].(string); v != "" {
		if i := strings.LastIndex(v, ":"); i >= 0 {
			return v[i+1:]
		}
		return v
	}
	if arn != "" {
		if i := strings.LastIndex(arn, "/"); i >= 0 {
			return arn[i+1:]
		}
		return arn
	}
	return ""
}

func nestedMapString(m map[string]any, path ...string) (string, bool) {
	var cur any = m
	for _, key := range path {
		next, ok := cur.(map[string]any)[key]
		if !ok {
			return "", false
		}
		cur = next
	}
	s, ok := cur.(string)
	return s, ok
}

// assumedRoleSession extracts the session name from
// arn:aws:sts::<acct>:assumed-role/<role>/<session>.
func assumedRoleSession(arn string) (string, bool) {
	const marker = ":assumed-role/"
	i := strings.Index(arn, marker)
	if i < 0 {
		return "", false
	}
	rest := arn[i+len(marker):]
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 2 && parts[1] != "" {
		return parts[1], true
	}
	return "", false
}

// assumedRoleName extracts the role name from an assumed-role ARN.
func assumedRoleName(arn string) (string, bool) {
	const marker = ":assumed-role/"
	i := strings.Index(arn, marker)
	if i < 0 {
		return "", false
	}
	rest := arn[i+len(marker):]
	if j := strings.Index(rest, "/"); j >= 0 {
		rest = rest[:j]
	}
	if rest == "" {
		return "", false
	}
	return rest, true
}
