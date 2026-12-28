// Package events parses EventBridge-wrapped CloudTrail API events that are
// delivered to the pipeline through SQS.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// DetailTypeAPICall is the EventBridge detail-type for CloudTrail events.
const DetailTypeAPICall = "AWS API Call via CloudTrail"

// Supported creation events handled by the pipeline.
const (
	EventRunInstances     = "RunInstances"
	EventCreateVolume     = "CreateVolume"
	EventCreateDBInstance = "CreateDBInstance"
)

// Envelope is the top-level EventBridge event structure.
type Envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Region     string          `json:"region"`
	Time       string          `json:"time"`
	Detail     json.RawMessage `json:"detail"`
}

// Detail is the CloudTrail event payload carried in the envelope.
type Detail struct {
	EventName          string          `json:"eventName"`
	EventSource        string          `json:"eventSource"`
	AWSRegion          string          `json:"awsRegion"`
	ErrorCode          string          `json:"errorCode"`
	ErrorMessage       string          `json:"errorMessage"`
	EventID            string          `json:"eventID"`
	UserIdentity       UserIdentity    `json:"userIdentity"`
	RequestParameters  json.RawMessage `json:"requestParameters"`
	ResponseElements   json.RawMessage `json:"responseElements"`
	RecipientAccountID string          `json:"recipientAccountId"`
}

// UserIdentity describes the caller that made the API call.
type UserIdentity struct {
	Type           string          `json:"type"`
	PrincipalID    string          `json:"principalId"`
	ARN            string          `json:"arn"`
	AccountID      string          `json:"accountId"`
	AccessKeyID    string          `json:"accessKeyId"`
	InvokedBy      string          `json:"invokedBy"`
	SessionContext *SessionContext `json:"sessionContext"`
}

// SessionContext carries assumed-role session information.
type SessionContext struct {
	SessionIssuer *Issuer `json:"sessionIssuer"`
}

// Issuer is the entity that issued an assumed-role session (supports role
// chaining: the issuer of a chained role is itself an assumed role).
type Issuer struct {
	Type        string `json:"type"`
	PrincipalID string `json:"principalId"`
	ARN         string `json:"arn"`
	AccountID   string `json:"accountId"`
}

// Parse validates the envelope and decodes the CloudTrail detail.
func Parse(body []byte) (*Envelope, *Detail, error) {
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, nil, fmt.Errorf("invalid event envelope: %w", err)
	}
	if env.DetailType != "" && env.DetailType != DetailTypeAPICall {
		return nil, nil, fmt.Errorf("unsupported detail-type %q", env.DetailType)
	}
	if len(env.Detail) == 0 {
		return nil, nil, errors.New("missing detail")
	}
	var d Detail
	if err := json.Unmarshal(env.Detail, &d); err != nil {
		return nil, nil, fmt.Errorf("invalid detail: %w", err)
	}
	if strings.TrimSpace(d.EventName) == "" {
		return nil, nil, errors.New("detail.eventName is required")
	}
	return &env, &d, nil
}

// Region resolves the region of the event: detail.awsRegion first, then the
// envelope region.
func Region(env *Envelope, d *Detail) string {
	if d.AWSRegion != "" {
		return d.AWSRegion
	}
	return env.Region
}

// ResolveAccount resolves the account that owns the event and its resources.
// Priority: detail.recipientAccountId, detail.userIdentity.accountId, the
// account parsed from the identity ARN, then the envelope account.
func ResolveAccount(env *Envelope, d *Detail) string {
	if d.RecipientAccountID != "" {
		return d.RecipientAccountID
	}
	if d.UserIdentity.AccountID != "" {
		return d.UserIdentity.AccountID
	}
	if acct := AccountFromARN(d.UserIdentity.ARN); acct != "" {
		return acct
	}
	if acct := AccountFromARN(d.UserIdentity.SessionContextARN()); acct != "" {
		return acct
	}
	return env.Account
}

// EventID returns the dedup key for the event: detail.eventID falling back to
// the envelope id.
func EventID(env *Envelope, d *Detail) string {
	if d.EventID != "" {
		return d.EventID
	}
	return env.ID
}

// AccountFromARN extracts the account ID from an ARN (position 5 in the
// six-part ARN structure), or "" when the ARN is malformed.
func AccountFromARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) < 6 {
		return ""
	}
	return parts[4]
}

// SessionContextARN returns the issuer ARN of the session context, if present.
func (u UserIdentity) SessionContextARN() string {
	if u.SessionContext != nil && u.SessionContext.SessionIssuer != nil {
		return u.SessionContext.SessionIssuer.ARN
	}
	return ""
}
