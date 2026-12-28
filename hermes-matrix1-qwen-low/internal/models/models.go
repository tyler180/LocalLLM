// Package models contains the shared wire types for the tag compliance
// pipeline: the EventBridge/SQS envelope, the CloudTrail event detail, and
// the per-item decision results returned by the pipeline.
package models

import "encoding/json"

// SQSRecord is a single SQS message as delivered to Lambda.
type SQSRecord struct {
	MessageID     string
	ReceiptHandle string
	Body          string
	Attributes    map[string]string
}

// Envelope is the EventBridge -> SQS wrapper. The interesting payload lives
// in Detail, which is itself the raw CloudTrail event JSON.
type Envelope struct {
	ID      string          `json:"id"`
	Source  string          `json:"source"`
	Detail  json.RawMessage `json:"detail"`
	Time    string          `json:"time"`
	Region  string          `json:"region"`
	Account string          `json:"account"`
}

// CloudTrailEvent is the CloudTrail management event carried inside the
// envelope's Detail field. Only the fields this pipeline needs are typed.
type CloudTrailEvent struct {
	EventName         string         `json:"eventName"`
	EventID           string         `json:"eventID"`
	EventTime         string         `json:"eventTime"`
	EventSource       string         `json:"eventSource"`
	AWSRegion         string         `json:"awsRegion"`
	SourceIPAddress   string         `json:"sourceIPAddress"`
	UserAgent         string         `json:"userAgent"`
	RecipientAccount  string         `json:"recipientAccountId"`
	ErrorCode         string         `json:"errorCode"`
	ErrorMessage      string         `json:"errorMessage"`
	RequestParameters map[string]any `json:"requestParameters"`
	ResponseElements  map[string]any `json:"responseElements"`
	UserIdentity      UserIdentity   `json:"userIdentity"`
	Additional        map[string]any `json:"additionalEventData"`
}

// UserIdentity describes the CloudTrail caller identity.
type UserIdentity struct {
	Type        string `json:"type"`
	PrincipalID string `json:"principalId"`
	ARN         string `json:"arn"`
	AccountID   string `json:"accountId"`
	AccessKeyID string `json:"accessKeyId"`
}

// ItemType classifies the event so the pipeline can apply the right policy.
type ItemType string

const (
	ItemUnknown     ItemType = "Unknown"
	ItemEC2Run      ItemType = "EC2RunInstances"
	ItemEBSVol      ItemType = "EBSCreateVolume"
	ItemRDSDB       ItemType = "RDSCreateDBInstance"
	ItemMalformed   ItemType = "Malformed"
	ItemUnsupported ItemType = "UnsupportedEvent"
)

// ItemTarget is one concrete resource the pipeline wants to tag.
type ItemTarget struct {
	// ResourceID is the CloudTrail-level identifier (e.g. instance id,
	// volume id, DB identifier). May be empty when the API response did not
	// return it (missing-resource case).
	ResourceID string `json:"resourceId"`
	// Kind is EC2Instance, EBSVolume or RDSDBInstance.
	Kind string `json:"kind"`
	// Region the resource lives in.
	Region string `json:"region"`
	// Account the resource was created in.
	Account string `json:"account"`
}

// Decision is the per-item outcome emitted by the pipeline. Decisions are
// always logged (structured) and, for retryable failures, also written to
// the configured observability sink.
type Decision struct {
	ItemType  ItemType          `json:"itemType"`
	EventID   string            `json:"eventId"`
	EventName string            `json:"eventName"`
	AccountID string            `json:"accountId"`
	Region    string            `json:"region"`
	Caller    string            `json:"caller"`
	DryRun    bool              `json:"dryRun"`
	Status    string            `json:"status"` // applied, skipped, conflict, error
	Reason    string            `json:"reason,omitempty"`
	Retryable bool              `json:"retryable"`
	Targets   []ItemTarget      `json:"targets,omitempty"`
	Tags      map[string]string `json:"tags,omitempty"`
	Conflicts []string          `json:"conflicts,omitempty"`
	Roles     []string          `json:"assumedRoles,omitempty"`
}

// Classify determines the item type and extracts every concrete resource
// from a CloudTrail event. RunInstances can create many instances in one
// call, so a single event can yield many targets.
func Classify(e CloudTrailEvent) (ItemType, []ItemTarget) {
	switch {
	case e.EventName == "RunInstances":
		return ItemEC2Run, extractRunInstances(e)
	case e.EventName == "CreateVolume":
		return ItemEBSVol, []ItemTarget{{
			ResourceID: stringAt(e.ResponseElements, "volumeId"),
			Kind:       "EBSVolume",
			Region:     e.AWSRegion,
			Account:    e.RecipientAccount,
		}}
	case e.EventName == "CreateDBInstance":
		return ItemRDSDB, []ItemTarget{{
			ResourceID: stringAt(e.ResponseElements, "dBInstanceIdentifier"),
			Kind:       "RDSDBInstance",
			Region:     e.AWSRegion,
			Account:    e.RecipientAccount,
		}}
	default:
		return ItemUnsupported, nil
	}
}

// extractRunInstances pulls every instance id out of the responseElements.
// The shape is {"instancesSet": {"items": [{"instanceId": "i-...", ...}]}}.
func extractRunInstances(e CloudTrailEvent) []ItemTarget {
	set, ok := e.ResponseElements["instancesSet"].(map[string]any)
	if !ok {
		return nil
	}
	items, ok := set["items"].([]any)
	if !ok {
		return nil
	}
	out := make([]ItemTarget, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["instanceId"].(string)
		out = append(out, ItemTarget{
			ResourceID: id,
			Kind:       "EC2Instance",
			Region:     e.AWSRegion,
			Account:    e.RecipientAccount,
		})
	}
	return out
}

func stringAt(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}
