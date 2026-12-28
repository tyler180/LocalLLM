// Package eventparse unwraps SQS bodies that carry CloudTrail API events,
// either directly or inside an EventBridge envelope, and extracts the
// fields the tag-compliance processor needs.
package eventparse

import (
	"encoding/json"
	"fmt"
	"strings"
)

// UserIdentity mirrors the CloudTrail userIdentity object. Fields are
// optional in practice; the processor treats a missing caller as an error
// rather than inventing one.
type UserIdentity struct {
	Type        string `json:"type"`
	AccountID   string `json:"accountId"`
	PrincipalID string `json:"principalId"`
	ARN         string `json:"arn"`
}

// KeyValue is a CloudTrail tag entry: {"key": ..., "value": ...}.
type KeyValue struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// InstanceItem is one entry of responseElements.instancesSet.items.
type InstanceItem struct {
	InstanceID string     `json:"instanceId"`
	Tags       []KeyValue `json:"tags"`
}

// Event is the normalized CloudTrail event used by the processor.
// Request/Response are kept as raw JSON so handlers can decode only what
// they need and so unknown event shapes fail with a useful message.
type Event struct {
	EventID          string          `json:"eventID"`
	EventSource      string          `json:"eventSource"`
	EventName        string          `json:"eventName"`
	Region           string          `json:"awsRegion"`
	RecipientAccount string          `json:"recipientAccountId"`
	UserIdentity     UserIdentity    `json:"userIdentity"`
	Request          json.RawMessage `json:"requestParameters"`
	Response         json.RawMessage `json:"responseElements"`
	// EnvelopeID is the EventBridge "id" when the message arrived through
	// an EventBridge -> SQS target, else empty.
	EnvelopeID string `json:"-"`
}

// Parse unwraps an SQS message body. Accepted shapes:
//   - EventBridge envelope: {"id":..., "detail-type":"AWS API Call via
//     CloudTrail", "source":"aws.ec2", "detail": {<CloudTrail event>}}
//   - Bare CloudTrail event: {"eventSource":..., "eventName":..., ...}
//
// Malformed JSON or an envelope without a usable detail returns an error;
// the caller reports the record as a batch-item failure so SQS redelivers
// it and eventually dead-letters it instead of silently dropping it.
func Parse(body string) (*Event, error) {
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("empty SQS message body")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &probe); err != nil {
		return nil, fmt.Errorf("malformed JSON in SQS message body: %w", err)
	}
	raw := []byte(body)
	envelopeID := ""
	if detail, ok := probe["detail"]; ok {
		// EventBridge envelope.
		var env struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &env); err != nil {
			return nil, fmt.Errorf("malformed EventBridge envelope: %w", err)
		}
		envelopeID = env.ID
		raw = detail
	}
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("malformed CloudTrail event: %w", err)
	}
	if ev.EventSource == "" || ev.EventName == "" {
		return nil, fmt.Errorf("CloudTrail event missing eventSource or eventName")
	}
	ev.EnvelopeID = envelopeID
	if ev.EventID == "" {
		ev.EventID = envelopeID
	}
	return &ev, nil
}

// SourceAccount resolves the account that owns the resource. CloudTrail
// records recipientAccountId on API events; fall back to the caller's
// account. Returns "" when neither is present.
func (e *Event) SourceAccount() string {
	if e.RecipientAccount != "" {
		return e.RecipientAccount
	}
	return e.UserIdentity.AccountID
}

// DecodeRequest decodes requestParameters into v.
func (e *Event) DecodeRequest(v any) error {
	if len(e.Request) == 0 {
		return fmt.Errorf("event %s has no requestParameters", e.EventName)
	}
	return json.Unmarshal(e.Request, v)
}

// DecodeResponse decodes responseElements into v.
func (e *Event) DecodeResponse(v any) error {
	if len(e.Response) == 0 {
		return fmt.Errorf("event %s has no responseElements", e.EventName)
	}
	return json.Unmarshal(e.Response, v)
}
