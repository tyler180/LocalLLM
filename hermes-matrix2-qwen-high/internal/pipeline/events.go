package pipeline

import (
	"encoding/json"
	"fmt"
)

// Envelope is the EventBridge event wrapper. When the EventBridge rule uses
// an input transformer that extracts $.detail, the SQS body is the raw
// CloudTrail event instead; ParseCloudTrailEvent accepts both forms.
type Envelope struct {
	Version    string          `json:"version"`
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Detail     json.RawMessage `json:"detail"`
}

// CloudTrailEvent is the subset of a CloudTrail management event the pipeline
// needs. Unknown fields are ignored.
type CloudTrailEvent struct {
	EventVersion      string           `json:"eventVersion"`
	EventID           string           `json:"eventID"`
	EventTime         string           `json:"eventTime"`
	EventSource       string           `json:"eventSource"`
	EventName         string           `json:"eventName"`
	AWSRegion         string           `json:"awsRegion"`
	SourceIPAddress   string           `json:"sourceIPAddress"`
	UserIdentity      UserIdentity     `json:"userIdentity"`
	ErrorCode         string           `json:"errorCode"`
	ErrorMsg          string           `json:"errorMessage"`
	ResponseElements  ResponseElements `json:"responseElements"`
	RequestParameters json.RawMessage  `json:"requestParameters"`
}

// UserIdentity identifies the caller that produced the event.
type UserIdentity struct {
	Type           string          `json:"type"`
	ARN            string          `json:"arn"`
	AccountID      string          `json:"accountId"`
	PrincipalID    string          `json:"principalId"`
	AccessKeyID    string          `json:"accessKeyId"`
	SessionContext *SessionContext `json:"sessionContext"`
}

// SessionContext is present for assumed-role and federated identities.
type SessionContext struct {
	Issuer           *Issuer `json:"issuer"`
	MFAAuthenticated string  `json:"mfaAuthenticated"`
}

// Issuer describes who assumed the role.
type Issuer struct {
	ARN         string `json:"arn"`
	PrincipalID string `json:"principalId"`
}

// ResponseElements carries the created resource identifiers. RDS flattens
// its response into responseElements directly; the nested form is accepted
// too for robustness across event shapes.
type ResponseElements struct {
	InstancesSet             *InstancesSet             `json:"instancesSet,omitempty"`
	VolumeID                 string                    `json:"volumeId,omitempty"`
	DBInstanceIdentifier     string                    `json:"dBInstanceIdentifier,omitempty"`
	CreateDBInstanceResponse *CreateDBInstanceResponse `json:"createDBInstanceResponse,omitempty"`
}

// DBInstanceID returns the created DB instance identifier from whichever
// response shape was used.
func (r ResponseElements) DBInstanceID() string {
	if r.DBInstanceIdentifier != "" {
		return r.DBInstanceIdentifier
	}
	if r.CreateDBInstanceResponse != nil {
		return r.CreateDBInstanceResponse.DBInstanceIdentifier
	}
	return ""
}

// InstancesSet is the RunInstances response collection (multiple instances in
// one API call).
type InstancesSet struct {
	Items []InstanceIdItem `json:"items"`
}

// InstanceIdItem is one created instance.
type InstanceIdItem struct {
	InstanceID string `json:"instanceId"`
}

// CreateDBInstanceResponse is the RDS response collection.
type CreateDBInstanceResponse struct {
	DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
}

// ParseCloudTrailEvent accepts either a full EventBridge envelope (with the
// CloudTrail event under "detail") or a bare CloudTrail event, and returns the
// CloudTrail event. It returns an error for malformed input; callers treat
// that as a permanent per-message failure.
func ParseCloudTrailEvent(body []byte) (*CloudTrailEvent, error) {
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("malformed message: not valid JSON: %w", err)
	}

	raw := body
	if len(env.Detail) > 0 {
		raw = env.Detail
	}

	var ev CloudTrailEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, fmt.Errorf("malformed message: invalid CloudTrail event: %w", err)
	}
	if ev.EventName == "" {
		return nil, fmt.Errorf("malformed message: missing eventName")
	}
	return &ev, nil
}
