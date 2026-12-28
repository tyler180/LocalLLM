// Package cloudtrail parses CloudTrail management events that the pipeline
// receives through EventBridge -> SQS. Only the events relevant to tag
// compliance are handled: EC2 RunInstances, EBS CreateVolume and
// RDS CreateDBInstance.
package cloudtrail

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Supported event names.
const (
	EventRunInstances     = "RunInstances"
	EventCreateVolume     = "CreateVolume"
	EventCreateDBInstance = "CreateDBInstance"
)

// Sentinel errors returned by Parse.
var (
	// ErrUnsupportedEvent means the event parsed fine but is not one the
	// pipeline tags for. Callers should skip it (acknowledge, no retry).
	ErrUnsupportedEvent = errors.New("unsupported cloudtrail event")
	// ErrFailedEvent means the API call itself failed (errorMessage set),
	// so no resource exists to tag. Callers should skip it.
	ErrFailedEvent = errors.New("cloudtrail event reports a failed API call")
)

// Tag is a generic key/value tag.
type Tag struct {
	Key   string
	Value string
}

// Issuer is the sessionContext.sessionIssuer block of a userIdentity.
type Issuer struct {
	Type        string `json:"type"`
	ARN         string `json:"arn"`
	AccountID   string `json:"accountId"`
	PrincipalID string `json:"principalId"`
}

// SessionContext holds the issuer information for assumed-role sessions.
type SessionContext struct {
	SessionIssuer *Issuer `json:"sessionIssuer,omitempty"`
}

// UserIdentity describes who made the API call.
type UserIdentity struct {
	Type           string          `json:"type"`
	ARN            string          `json:"arn"`
	AccountID      string          `json:"accountId"`
	PrincipalID    string          `json:"principalId"`
	SessionContext *SessionContext `json:"sessionContext,omitempty"`
}

// Event is a parsed CloudTrail management event.
type Event struct {
	EventVersion       string                 `json:"eventVersion"`
	EventID            string                 `json:"eventID"`
	EventName          string                 `json:"eventName"`
	EventTime          string                 `json:"eventTime"`
	EventSource        string                 `json:"eventSource"`
	UserAgent          string                 `json:"userAgent"`
	AWSRegion          string                 `json:"awsRegion"`
	ErrorMessage       string                 `json:"errorMessage,omitempty"`
	RecipientAccountID string                 `json:"recipientAccountId"`
	UserIdentity       UserIdentity           `json:"userIdentity"`
	RequestParameters  map[string]interface{} `json:"requestParameters"`
	ResponseElements   map[string]interface{} `json:"responseElements"`
}

// Parse decodes a raw SQS message body into an Event. It accepts both the
// bare CloudTrail JSON document and an EventBridge envelope
// ({"detail": {...cloudtrail event...}}).
func Parse(raw []byte) (*Event, error) {
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("decode cloudtrail event: %w", err)
	}
	if ev.EventName == "" {
		// Possibly an EventBridge envelope; retry against detail.
		var envelope struct {
			Detail json.RawMessage `json:"detail"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Detail) == 0 {
			return nil, fmt.Errorf("decode cloudtrail event: missing eventName")
		}
		ev = Event{}
		if err := json.Unmarshal(envelope.Detail, &ev); err != nil {
			return nil, fmt.Errorf("decode cloudtrail event detail: %w", err)
		}
	}

	if strings.TrimSpace(ev.EventName) == "" {
		return nil, errors.New("decode cloudtrail event: missing eventName")
	}
	switch ev.EventName {
	case EventRunInstances, EventCreateVolume, EventCreateDBInstance:
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedEvent, ev.EventName)
	}
	if strings.TrimSpace(ev.ErrorMessage) != "" {
		return nil, fmt.Errorf("%w: %s", ErrFailedEvent, ev.ErrorMessage)
	}
	if strings.TrimSpace(ev.EventID) == "" {
		return nil, errors.New("decode cloudtrail event: missing eventID")
	}
	return &ev, nil
}

// ResourceIDs returns the IDs of the resources created by the event.
// RunInstances can create multiple instances; all of them are returned.
func (e *Event) ResourceIDs() []string {
	switch e.EventName {
	case EventRunInstances:
		var resp struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(mustJSON(e.ResponseElements), &resp); err != nil {
			return nil
		}
		ids := make([]string, 0, len(resp.InstancesSet.Items))
		for _, item := range resp.InstancesSet.Items {
			if strings.TrimSpace(item.InstanceID) != "" {
				ids = append(ids, item.InstanceID)
			}
		}
		return ids
	case EventCreateVolume:
		var resp struct {
			VolumeID string `json:"volumeId"`
		}
		if err := json.Unmarshal(mustJSON(e.ResponseElements), &resp); err != nil {
			return nil
		}
		if strings.TrimSpace(resp.VolumeID) == "" {
			return nil
		}
		return []string{resp.VolumeID}
	case EventCreateDBInstance:
		var resp struct {
			DBInstance struct {
				Identifier string `json:"dBInstanceIdentifier"`
				ARN        string `json:"dBInstanceArn"`
			} `json:"dBInstance"`
		}
		if err := json.Unmarshal(mustJSON(e.ResponseElements), &resp); err != nil {
			return nil
		}
		if strings.TrimSpace(resp.DBInstance.Identifier) == "" {
			return nil
		}
		return []string{resp.DBInstance.Identifier}
	}
	return nil
}

// DBInstanceARN returns the ARN of the created RDS instance, if present.
func (e *Event) DBInstanceARN() string {
	if e.EventName != EventCreateDBInstance {
		return ""
	}
	var resp struct {
		DBInstance struct {
			ARN string `json:"dBInstanceArn"`
		} `json:"dBInstance"`
	}
	if err := json.Unmarshal(mustJSON(e.ResponseElements), &resp); err != nil {
		return ""
	}
	return resp.DBInstance.ARN
}

// AccountID resolves the account that owns the created resource. For RDS the
// resource ARN is authoritative; otherwise the account recorded in the
// caller's identity (the account the API call executed in) is used.
func (e *Event) AccountID() string {
	if arn := e.DBInstanceARN(); arn != "" {
		parts := strings.Split(arn, ":")
		if len(parts) >= 5 && parts[4] != "" {
			return parts[4]
		}
	}
	if e.UserIdentity.AccountID != "" {
		return e.UserIdentity.AccountID
	}
	// Last resort: account embedded in the caller ARN.
	parts := strings.Split(e.UserIdentity.ARN, ":")
	if len(parts) >= 5 && parts[4] != "" {
		return parts[4]
	}
	return ""
}

// CreationTags returns tags supplied at creation time via
// requestParameters.tagSpecifications (EC2) or requestParameters.tags (RDS).
func (e *Event) CreationTags() []Tag {
	if e.RequestParameters == nil {
		return nil
	}
	var out []Tag
	seen := map[string]bool{}
	add := func(tags []Tag) {
		for _, t := range tags {
			key := strings.TrimSpace(t.Key)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Tag{Key: key, Value: t.Value})
		}
	}

	if raw, ok := e.RequestParameters["tags"]; ok {
		add(parseTagList(raw))
	}
	if raw, ok := e.RequestParameters["tagSpecifications"]; ok {
		var specs []struct {
			ResourceType string `json:"resourceType"`
			Tags         []Tag  `json:"tags"`
		}
		if b, err := json.Marshal(raw); err == nil {
			if err := json.Unmarshal(b, &specs); err == nil {
				for _, spec := range specs {
					add(spec.Tags)
				}
			}
		}
	}
	return out
}

// ASGManaged reports whether the event looks like an Auto Scaling group
// launch: either the auto-scaling user agent or the reserved
// aws:autoscaling:groupName tag at creation time.
func ASGManaged(e *Event) bool {
	if strings.Contains(strings.ToLower(e.UserAgent), "auto-scaling") {
		return true
	}
	for _, t := range e.CreationTags() {
		if strings.EqualFold(t.Key, "aws:autoscaling:groupName") {
			return true
		}
	}
	return false
}

// parseTagList accepts both {"Key","Value"} and {"TagKey","TagValue"} shapes.
func parseTagList(raw interface{}) []Tag {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var items []struct {
		Key      string `json:"Key"`
		Value    string `json:"Value"`
		TagKey   string `json:"TagKey"`
		TagValue string `json:"TagValue"`
	}
	if err := json.Unmarshal(b, &items); err != nil {
		return nil
	}
	tags := make([]Tag, 0, len(items))
	for _, it := range items {
		key, value := it.Key, it.Value
		if key == "" {
			key, value = it.TagKey, it.TagValue
		}
		tags = append(tags, Tag{Key: key, Value: value})
	}
	return tags
}

func mustJSON(v map[string]interface{}) []byte {
	if v == nil {
		return []byte("{}")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}
