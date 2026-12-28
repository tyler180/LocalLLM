// Package events parses EventBridge envelopes that wrap CloudTrail
// "AWS API Call via CloudTrail" events delivered through SQS, and extracts
// the resources created by each supported API call.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Errors returned by Parse.
var (
	// ErrMalformed is returned when the message body is not a valid
	// EventBridge envelope wrapping a CloudTrail event.
	ErrMalformed = errors.New("malformed event envelope")
	// ErrUnsupportedEvent is returned for event names the pipeline does not
	// handle (e.g. DescribeInstances, CreateTags itself).
	ErrUnsupportedEvent = errors.New("unsupported CloudTrail event")
	// ErrFailedAPICall is returned when CloudTrail records an errorCode: the
	// API call failed and no resources were created, so there is nothing to
	// tag.
	ErrFailedAPICall = errors.New("CloudTrail event records a failed API call")
)

// ResourceType identifies the kind of AWS resource created by an event.
type ResourceType string

const (
	ResourceInstance ResourceType = "ec2-instance"
	ResourceVolume   ResourceType = "ebs-volume"
	ResourceDBInst   ResourceType = "rds-instance"
)

// Resource is a single resource created by the CloudTrail event.
type Resource struct {
	Type ResourceType
	ID   string
}

// Caller carries the CloudTrail userIdentity fields used to derive the
// createdby tag, including assumed-role and role-chaining details.
type Caller struct {
	Type             string // IAMUser, AssumedRole, Root, AWS service, ...
	ARN              string
	PrincipalID      string
	UserName         string
	InvokedBy        string
	SessionIssuerARN string // set when the session was created by assuming a role
	SessionName      string
}

// Event is a normalized CloudTrail API-call event.
type Event struct {
	// EnvelopeID is the EventBridge event id; used for deduplication.
	EnvelopeID string
	EventName  string
	EventID    string
	AWSRegion  string
	AccountID  string // account that emitted the event (source account)
	Caller     Caller
	Resources  []Resource
}

// envelope is the EventBridge event structure delivered to SQS.
type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Region     string          `json:"region"`
	Time       string          `json:"time"`
	Detail     json.RawMessage `json:"detail"`
}

// detail is the CloudTrail event inside the EventBridge envelope.
type detail struct {
	EventName        string          `json:"eventName"`
	EventID          string          `json:"eventID"`
	EventSource      string          `json:"eventSource"`
	AWSRegion        string          `json:"awsRegion"`
	ErrorCode        string          `json:"errorCode"`
	ErrorMessage     string          `json:"errorMessage"`
	UserIdentity     userIdentity    `json:"userIdentity"`
	ResponseElements json.RawMessage `json:"responseElements"`
}

type userIdentity struct {
	Type           string         `json:"type"`
	ARN            string         `json:"arn"`
	PrincipalID    string         `json:"principalId"`
	UserName       string         `json:"userName"`
	InvokedBy      string         `json:"invokedBy"`
	SessionContext sessionContext `json:"sessionContext"`
}

type sessionContext struct {
	SessionIssuer issuer `json:"sessionIssuer"`
	SessionName   string `json:"-"`
}

type issuer struct {
	ARN string `json:"arn"`
}

// Parse decodes an SQS message body into an Event. The body must be an
// EventBridge envelope whose detail is a CloudTrail event.
func Parse(body []byte) (*Event, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	if len(env.Detail) == 0 || string(env.Detail) == "null" {
		return nil, fmt.Errorf("%w: missing detail", ErrMalformed)
	}
	var d detail
	if err := json.Unmarshal(env.Detail, &d); err != nil {
		return nil, fmt.Errorf("%w: invalid detail: %w", ErrMalformed, err)
	}
	if d.EventName == "" {
		return nil, fmt.Errorf("%w: detail missing eventName", ErrMalformed)
	}
	if d.ErrorCode != "" {
		return nil, fmt.Errorf("%w: %s: %s", ErrFailedAPICall, d.ErrorCode, d.ErrorMessage)
	}

	ev := &Event{
		EnvelopeID: env.ID,
		EventName:  d.EventName,
		EventID:    d.EventID,
		AWSRegion:  firstNonEmpty(d.AWSRegion, env.Region),
		AccountID:  firstNonEmpty(env.Account, accountFromARN(d.UserIdentity.ARN)),
		Caller: Caller{
			Type:             d.UserIdentity.Type,
			ARN:              d.UserIdentity.ARN,
			PrincipalID:      d.UserIdentity.PrincipalID,
			UserName:         d.UserIdentity.UserName,
			InvokedBy:        d.UserIdentity.InvokedBy,
			SessionIssuerARN: d.UserIdentity.SessionContext.SessionIssuer.ARN,
		},
	}

	switch d.EventName {
	case "RunInstances":
		ids, err := runInstanceIDs(d.ResponseElements)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			ev.Resources = append(ev.Resources, Resource{Type: ResourceInstance, ID: id})
		}
	case "CreateVolume":
		id, err := jsonString(d.ResponseElements, "volumeId")
		if err != nil {
			return nil, err
		}
		ev.Resources = append(ev.Resources, Resource{Type: ResourceVolume, ID: id})
	case "CreateDBInstance":
		id, err := nestedString(d.ResponseElements, "dBInstance", "dBInstanceIdentifier")
		if err != nil {
			return nil, err
		}
		ev.Resources = append(ev.Resources, Resource{Type: ResourceDBInst, ID: id})
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedEvent, d.EventName)
	}

	if len(ev.Resources) == 0 {
		return nil, fmt.Errorf("%w: %s produced no resource IDs", ErrMalformed, d.EventName)
	}
	return ev, nil
}

// runInstanceIDs extracts instance IDs from RunInstances responseElements,
// which may contain one or many instances.
func runInstanceIDs(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: RunInstances missing responseElements", ErrMalformed)
	}
	var resp struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("%w: RunInstances responseElements: %w", ErrMalformed, err)
	}
	var ids []string
	for _, item := range resp.InstancesSet.Items {
		if item.InstanceID != "" {
			ids = append(ids, item.InstanceID)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: RunInstances responseElements contained no instances", ErrMalformed)
	}
	return ids, nil
}

func jsonString(raw json.RawMessage, key string) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("%w: missing responseElements for %s", ErrMalformed, key)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", fmt.Errorf("%w: responseElements: %w", ErrMalformed, err)
	}
	var s string
	if err := json.Unmarshal(m[key], &s); err != nil {
		return "", fmt.Errorf("%w: responseElements.%s: %w", ErrMalformed, key, err)
	}
	if s == "" {
		return "", fmt.Errorf("%w: responseElements.%s empty", ErrMalformed, key)
	}
	return s, nil
}

func nestedString(raw json.RawMessage, outer, inner string) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("%w: missing responseElements for %s.%s", ErrMalformed, outer, inner)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", fmt.Errorf("%w: responseElements: %w", ErrMalformed, err)
	}
	var innerMap map[string]json.RawMessage
	if err := json.Unmarshal(m[outer], &innerMap); err != nil {
		return "", fmt.Errorf("%w: responseElements.%s: %w", ErrMalformed, outer, err)
	}
	var s string
	if err := json.Unmarshal(innerMap[inner], &s); err != nil {
		return "", fmt.Errorf("%w: responseElements.%s.%s: %w", ErrMalformed, outer, inner, err)
	}
	if s == "" {
		return "", fmt.Errorf("%w: responseElements.%s.%s empty", ErrMalformed, outer, inner)
	}
	return s, nil
}

// accountFromARN extracts the account ID from an ARN of the form
// arn:partition:service:region:account:resource.
func accountFromARN(arn string) string {
	parts := splitN(arn, ':', 6)
	if len(parts) == 6 {
		return parts[4]
	}
	return ""
}

func splitN(s string, sep byte, n int) []string {
	var out []string
	start := 0
	for i := 0; i < len(s) && len(out) < n-1; i++ {
		if s[i] == sep {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
