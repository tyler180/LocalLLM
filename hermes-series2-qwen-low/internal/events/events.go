// Package events parses EventBridge-wrapped CloudTrail API call events
// delivered to SQS, and extracts the fields the tag-compliance pipeline
// needs: event kind, resource IDs, caller identity, account and region.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Errors returned by Parse.
var (
	// ErrMalformed indicates the payload could not be parsed at all.
	ErrMalformed = errors.New("malformed event payload")
	// ErrUnsupported indicates the event is well-formed but not one of the
	// resource-creating API calls this pipeline handles.
	ErrUnsupported = errors.New("unsupported event")
)

// Kind identifies the CloudTrail API call being handled.
type Kind int

const (
	// KindUnknown is a non-resource-creating event.
	KindUnknown Kind = iota
	// KindRunInstances is ec2:RunInstances (may create many instances).
	KindRunInstances
	// KindCreateVolume is ec2:CreateVolume.
	KindCreateVolume
	// KindCreateDBInstance is rds:CreateDBInstance.
	KindCreateDBInstance
)

// String returns a stable name for the kind (used in logs).
func (k Kind) String() string {
	switch k {
	case KindRunInstances:
		return "RunInstances"
	case KindCreateVolume:
		return "CreateVolume"
	case KindCreateDBInstance:
		return "CreateDBInstance"
	default:
		return "Unknown"
	}
}

// Envelope is the EventBridge event wrapper as delivered to SQS.
type Envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Detail     json.RawMessage `json:"detail"`
}

// UserIdentity is the CloudTrail caller identity block.
type UserIdentity struct {
	Type           string          `json:"type"`
	PrincipalID    string          `json:"principalId"`
	ARN            string          `json:"arn"`
	AccountID      string          `json:"accountId"`
	AccessKeyID    string          `json:"accessKeyId"`
	SessionContext *SessionContext `json:"sessionContext"`
	InvokedBy      *InvokedBy      `json:"invokedBy"`
}

// SessionContext carries assumed-role session metadata.
type SessionContext struct {
	Attributes    map[string]any `json:"attributes"`
	SessionIssuer *Issuer        `json:"sessionIssuer"`
}

// Issuer describes the identity that assumed the role.
type Issuer struct {
	Type        string `json:"type"`
	PrincipalID string `json:"principalId"`
	ARN         string `json:"arn"`
	AccountID   string `json:"accountId"`
}

// InvokedBy is set when an AWS service invoked the caller.
type InvokedBy struct {
	PrincipalID string `json:"principalId"`
}

// CloudTrailEvent is the decoded detail of an "AWS API Call via CloudTrail"
// EventBridge event.
type CloudTrailEvent struct {
	EventName         string         `json:"eventName"`
	EventTime         string         `json:"eventTime"`
	EventSource       string         `json:"eventSource"`
	AWSRegion         string         `json:"awsRegion"`
	SourceIPAddress   string         `json:"sourceIPAddress"`
	ErrorCode         string         `json:"errorCode"`
	ErrorMessage      string         `json:"errorMessage"`
	RequestID         string         `json:"requestID"`
	UserIdentity      UserIdentity   `json:"userIdentity"`
	RequestParameters map[string]any `json:"requestParameters"`
	ResponseElements  map[string]any `json:"responseElements"`
}

// Event is a fully parsed, classified event ready for processing.
type Event struct {
	// EventID is the dedupe key (CloudTrail eventID, falling back to the
	// EventBridge envelope id, falling back to requestID).
	EventID string
	// EnvelopeID is the EventBridge event id.
	EnvelopeID string
	// AccountID is the account that emitted the event and owns the created
	// resource.
	AccountID string
	// Region is the region the resource was created in.
	Region string
	// Kind is the classified API call.
	Kind Kind
	// ResourceIDs are the IDs of resources created by the call.
	ResourceIDs []string
	// Caller is the human-readable createdby value derived from the caller.
	Caller string
	// CallerType is the CloudTrail userIdentity.type.
	CallerType string
	// ASGManaged reports whether the event shows Auto Scaling management.
	ASGManaged bool
	// Failed reports that the API call itself errored (errorCode set).
	Failed bool
	// Raw is the decoded CloudTrail event for tag extraction.
	Raw *CloudTrailEvent
}

// Parse decodes an SQS message body into an Event. It returns
// ErrMalformed for unparseable payloads and ErrUnsupported for well-formed
// events outside the pipeline's scope.
func Parse(body []byte) (*Event, error) {
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: envelope: %v", ErrMalformed, err)
	}
	ct, err := decodeDetail(env.Detail)
	if err != nil {
		return nil, err
	}

	evt := &Event{
		EnvelopeID: env.ID,
		AccountID:  env.Account,
		Region:     ct.AWSRegion,
		Caller:     DeriveCaller(ct.UserIdentity),
		CallerType: ct.UserIdentity.Type,
		Failed:     ct.ErrorCode != "",
		Raw:        ct,
	}
	if evt.EventID == "" {
		evt.EventID = ct.RequestID
	}
	if evt.EventID == "" {
		evt.EventID = env.ID
	}
	if evt.AccountID == "" {
		evt.AccountID = ct.UserIdentity.AccountID
	}
	if evt.Region == "" {
		evt.Region = ""
	}

	kind, ok := Classify(ct)
	if !ok {
		return nil, fmt.Errorf("%w: %s/%s", ErrUnsupported, ct.EventSource, ct.EventName)
	}
	evt.Kind = kind
	evt.ResourceIDs = ExtractResourceIDs(ct)
	evt.ASGManaged = DetectASGManaged(ct)
	return evt, nil
}

// decodeDetail handles both delivery shapes: detail as a JSON object (the
// common case for EventBridge rules) and detail as a JSON-encoded string.
func decodeDetail(raw json.RawMessage) (*CloudTrailEvent, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, fmt.Errorf("%w: missing detail", ErrMalformed)
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("%w: detail is not a string: %v", ErrMalformed, err)
		}
		raw = json.RawMessage(s)
	}
	var ct CloudTrailEvent
	if err := json.Unmarshal(raw, &ct); err != nil {
		return nil, fmt.Errorf("%w: detail: %v", ErrMalformed, err)
	}
	if ct.EventName == "" {
		return nil, fmt.Errorf("%w: detail has no eventName", ErrMalformed)
	}
	return &ct, nil
}

// Classify maps a CloudTrail event to a supported Kind.
func Classify(ct *CloudTrailEvent) (Kind, bool) {
	switch {
	case ct.EventSource == "ec2.amazonaws.com" && ct.EventName == "RunInstances":
		return KindRunInstances, true
	case ct.EventSource == "ec2.amazonaws.com" && ct.EventName == "CreateVolume":
		return KindCreateVolume, true
	case ct.EventSource == "rds.amazonaws.com" && ct.EventName == "CreateDBInstance":
		return KindCreateDBInstance, true
	default:
		return KindUnknown, false
	}
}

// ExtractResourceIDs pulls created resource IDs out of responseElements.
// RunInstances may create any number of instances.
func ExtractResourceIDs(ct *CloudTrailEvent) []string {
	switch ClassifyName(ct) {
	case KindRunInstances:
		return instanceIDs(ct)
	case KindCreateVolume:
		if id, ok := ct.ResponseElements["volumeId"].(string); ok && id != "" {
			return []string{id}
		}
		return nil
	case KindCreateDBInstance:
		if db, ok := ct.ResponseElements["dbInstance"].(map[string]any); ok {
			if id, ok := db["dbInstanceIdentifier"].(string); ok && id != "" {
				return []string{id}
			}
		}
		return nil
	default:
		return nil
	}
}

func ClassifyName(ct *CloudTrailEvent) Kind {
	k, _ := Classify(ct)
	return k
}

func instanceIDs(ct *CloudTrailEvent) []string {
	set, ok := ct.ResponseElements["instancesSet"].(map[string]any)
	if !ok {
		return nil
	}
	items, ok := set["items"].([]any)
	if !ok {
		return nil
	}
	var ids []string
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := m["instanceId"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// DetectASGManaged reports whether the request shows the instance is being
// launched under Auto Scaling management (aws:autoscaling:groupName tag in
// tagSpecifications), in which case the pipeline must not touch it.
func DetectASGManaged(ct *CloudTrailEvent) bool {
	if ClassifyName(ct) != KindRunInstances {
		return false
	}
	specs, ok := ct.RequestParameters["tagSpecifications"].(map[string]any)
	if !ok {
		return false
	}
	items, ok := specs["items"].([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range tagKeys(m) {
			if strings.EqualFold(key, "aws:autoscaling:groupName") {
				return true
			}
		}
	}
	return false
}

// RequestTags extracts user-supplied tags from the request parameters.
// RunInstances uses tagSpecifications; CreateDBInstance uses tags.
// Keys are normalized to lowercase for comparison; the first value wins.
func RequestTags(ct *CloudTrailEvent) map[string]string {
	out := map[string]string{}
	switch ClassifyName(ct) {
	case KindRunInstances:
		specs, ok := ct.RequestParameters["tagSpecifications"].(map[string]any)
		if !ok {
			return out
		}
		items, _ := specs["items"].([]any)
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			for k, v := range tagKeyValuePairs(m) {
				if _, exists := out[k]; !exists {
					out[k] = v
				}
			}
		}
	case KindCreateDBInstance:
		tags, ok := ct.RequestParameters["tags"].([]any)
		if !ok {
			return out
		}
		for _, item := range tags {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			k, _ := m["Key"].(string)
			v, _ := m["Value"].(string)
			if k != "" {
				lk := strings.ToLower(k)
				if _, exists := out[lk]; !exists {
					out[lk] = v
				}
			}
		}
	}
	return out
}

// tagKeys returns tag keys from a tagSpecifications item. CloudTrail uses
// both "tags":[{"Key":...}] and "Tag":[{"Key":...}] shapes depending on API
// version; handle both.
func tagKeys(m map[string]any) []string {
	var keys []string
	for _, field := range []string{"tags", "Tag"} {
		list, ok := m[field].([]any)
		if !ok {
			continue
		}
		for _, t := range list {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			if k, ok := tm["Key"].(string); ok {
				keys = append(keys, strings.ToLower(k))
			}
		}
	}
	return keys
}

func tagKeyValuePairs(m map[string]any) map[string]string {
	out := map[string]string{}
	for _, field := range []string{"tags", "Tag"} {
		list, ok := m[field].([]any)
		if !ok {
			continue
		}
		for _, t := range list {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			k, _ := tm["Key"].(string)
			v, _ := tm["Value"].(string)
			if k != "" {
				lk := strings.ToLower(k)
				if _, exists := out[lk]; !exists {
					out[lk] = v
				}
			}
		}
	}
	return out
}

// DeriveCaller produces the createdby value for a caller identity. Assumed
// roles are rendered as "assumed-role:<RoleName>/<SessionName>" so the
// originating role and session are visible; plain users and roots render
// from their ARNs.
func DeriveCaller(ui UserIdentity) string {
	if ui.Type == "AssumedRole" && ui.ARN != "" {
		// arn:aws:sts::<account>:assumed-role/<role>/<session>
		parts := strings.SplitN(ui.ARN, ":assumed-role/", 2)
		if len(parts) == 2 {
			rest := parts[1]
			role, session, _ := strings.Cut(rest, "/")
			if role != "" {
				if session != "" {
					return "assumed-role:" + role + "/" + session
				}
				return "assumed-role:" + role
			}
		}
		return ui.ARN
	}
	if ui.Type == "AWS" && ui.ARN != "" {
		// Root account: arn:aws:iam::<account>:root
		if strings.HasSuffix(ui.ARN, ":root") {
			parts := strings.SplitN(ui.ARN, ":", 6)
			if len(parts) >= 6 && parts[4] != "" {
				return "root-account:" + parts[4]
			}
		}
		return ui.ARN
	}
	if ui.Type == "IAMUser" && ui.ARN != "" {
		parts := strings.SplitN(ui.ARN, ":user/", 2)
		if len(parts) == 2 && parts[1] != "" {
			return "iam-user:" + parts[1]
		}
		return ui.ARN
	}
	if ui.ARN != "" {
		return ui.ARN
	}
	if ui.PrincipalID != "" {
		return ui.PrincipalID
	}
	return "unknown"
}
