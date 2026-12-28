// Package events parses CloudTrail API-call events delivered by EventBridge
// to SQS. It supports the EventBridge envelope ({"detail": {...}}) as well as
// raw CloudTrail records, and understands the three create events this
// pipeline enforces tags on:
//
//   - ec2:RunInstances            (one or more instances per call)
//   - ec2:CreateVolume            (EBS volume)
//   - rds:CreateDBInstance        (RDS instance)
package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// EventType identifies a supported CloudTrail event.
type EventType string

const (
	EventRunInstances   EventType = "RunInstances"
	EventCreateVolume   EventType = "CreateVolume"
	EventCreateDBInstan EventType = "CreateDBInstance"
)

// Supported reports whether the event type is handled by the pipeline.
func (t EventType) Supported() bool {
	switch t {
	case EventRunInstances, EventCreateVolume, EventCreateDBInstan:
		return true
	}
	return false
}

// Service returns the AWS service surface used for tagging.
func (t EventType) Service() string {
	switch t {
	case EventCreateDBInstan:
		return "rds"
	default:
		return "ec2"
	}
}

// Tag describes a single tag on a resource.
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

// Map returns the tags as a plain map.
func (t Tag) Map() map[string]string { return map[string]string{t.Key: t.Value} }

// TagSet merges a list of tags into a map (later wins).
func TagSet(tags []Tag) map[string]string {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		if t.Key != "" {
			m[t.Key] = t.Value
		}
	}
	return m
}

// TagSpecification is an EC2 tagSpecifications entry.
type TagSpecification struct {
	ResourceType string `json:"resourceType"`
	Tags         []Tag  `json:"tags"`
}

// UserIdentity mirrors CloudTrail userIdentity.
type UserIdentity struct {
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	ARN            string `json:"arn"`
	AccountID      string `json:"accountId"`
	AccessKeyID    string `json:"accessKeyId"`
	SessionContext struct {
		SessionIssuer struct {
			Type string `json:"type"`
			ARN  string `json:"arn"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

// CloudTrailEvent is the normalized subset of a CloudTrail event this
// pipeline consumes.
type CloudTrailEvent struct {
	EventName         string
	EventTime         time.Time
	EventSource       string
	AWSRegion         string
	UserAgent         string
	ErrorCode         string
	ErrorMessage      string
	ReadOnly          bool
	AccountID         string
	RequestParameters json.RawMessage
	// Resources created by this call.
	Resources []Resource
	// Caller is the resolved principal, including assumed-role chain info.
	Caller Caller
}

// Resource is one created resource referenced by the event.
type Resource struct {
	ID       string
	Type     string // instance | volume | db
	Accounts []string
}

// Caller is the resolved identity of the API caller.
type Caller struct {
	// Principal is the effective principal: for assumed roles this is the
	// role ARN (assumed-role/<name>/<session>), for IAM users the user ARN,
	// for federated identities the issuer ARN.
	Principal string
	// RoleARN is set when the call was made via an assumed role.
	RoleARN string
	// SessionIssuer is the underlying identity that assumed the role.
	SessionIssuer string
	// AccountID is the account the caller acted in.
	AccountID string
	// ViaRole is true when the call was made through an assumed role.
	ViaRole bool
}

// DisplayName is a human-readable creator identity used for createdby.
func (c Caller) DisplayName() string {
	if c.RoleARN != "" {
		return c.RoleARN
	}
	if c.Principal != "" {
		return c.Principal
	}
	if c.SessionIssuer != "" {
		return c.SessionIssuer
	}
	return "unknown"
}

// envelope is the EventBridge wrapper around a CloudTrail event.
type envelope struct {
	Source  string          `json:"source"`
	Detail  json.RawMessage `json:"detail"`
	Time    string          `json:"time"`
	Account string          `json:"account"`
}

// record is a CloudTrail record (possibly nested under "detail" of an
// EventBridge envelope, or bare).
type record struct {
	EventName         string          `json:"eventName"`
	EventTime         time.Time       `json:"eventTime"`
	EventSource       string          `json:"eventSource"`
	AWSRegion         string          `json:"awsRegion"`
	UserAgent         string          `json:"userAgent"`
	ErrorCode         string          `json:"errorCode"`
	ErrorMessage      string          `json:"errorMessage"`
	ReadOnly          bool            `json:"readOnly"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
	UserIdentity      UserIdentity    `json:"userIdentity"`
}

// Parse decodes one SQS message body into a CloudTrailEvent.
// It accepts an EventBridge envelope with a nested "detail", or a bare
// CloudTrail record.
func Parse(body []byte) (*CloudTrailEvent, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("message is not valid JSON: %w", err)
	}

	detail := env.Detail
	if len(detail) == 0 {
		// Not an envelope; treat the whole body as a CloudTrail record.
		detail = body
	} else {
		// EventBridge may double-encode detail as a JSON string.
		var s string
		if err := json.Unmarshal(detail, &s); err == nil {
			detail = []byte(s)
		}
	}

	var rec record
	if err := json.Unmarshal(detail, &rec); err != nil {
		return nil, fmt.Errorf("detail is not a CloudTrail record: %w", err)
	}
	if rec.EventName == "" {
		return nil, fmt.Errorf("missing eventName")
	}

	evt := &CloudTrailEvent{
		EventName:         rec.EventName,
		EventTime:         rec.EventTime,
		EventSource:       rec.EventSource,
		AWSRegion:         rec.AWSRegion,
		UserAgent:         rec.UserAgent,
		ErrorCode:         rec.ErrorCode,
		ErrorMessage:      rec.ErrorMessage,
		ReadOnly:          rec.ReadOnly,
		AccountID:         rec.UserIdentity.AccountID,
		RequestParameters: rec.RequestParameters,
	}
	if evt.AccountID == "" {
		evt.AccountID = env.Account
	}
	evt.Caller = resolveCaller(rec.UserIdentity)

	if evt.ErrorCode != "" {
		// Failed API calls create nothing; nothing to tag.
		return evt, nil
	}

	resources, err := extractResources(EventType(rec.EventName), rec)
	if err != nil {
		return nil, err
	}
	evt.Resources = resources
	return evt, nil
}

func resolveCaller(u UserIdentity) Caller {
	c := Caller{AccountID: u.AccountID}
	switch u.Type {
	case "AssumedRole":
		c.ViaRole = true
		c.RoleARN = u.ARN // arn:aws:sts::acct:assumed-role/<name>/<session>
		c.Principal = u.ARN
		if u.SessionContext.SessionIssuer.ARN != "" {
			c.SessionIssuer = u.SessionContext.SessionIssuer.ARN
		}
	default:
		if u.ARN != "" {
			c.Principal = u.ARN
		} else if u.PrincipalID != "" {
			c.Principal = u.PrincipalID
		}
	}
	return c
}

// extractResources pulls created resource IDs out of the event payload.
func extractResources(t EventType, rec record) ([]Resource, error) {
	switch t {
	case EventRunInstances:
		return extractRunInstances(rec)
	case EventCreateVolume:
		return extractCreateVolume(rec)
	case EventCreateDBInstan:
		return extractCreateDBInstance(rec)
	default:
		return nil, nil
	}
}

func extractRunInstances(rec record) ([]Resource, error) {
	var rp struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
		// Some CloudTrail shapes put the launch template / request under
		// launchTemplate, but instance IDs always land in instancesSet.
	}
	if err := json.Unmarshal(rec.ResponseElements, &rp); err != nil {
		return nil, fmt.Errorf("parse RunInstances responseElements: %w", err)
	}
	var out []Resource
	for _, it := range rp.InstancesSet.Items {
		if it.InstanceID == "" {
			continue
		}
		out = append(out, Resource{ID: it.InstanceID, Type: "instance"})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("RunInstances produced no instance IDs")
	}
	return out, nil
}

func extractCreateVolume(rec record) ([]Resource, error) {
	var rp struct {
		VolumeID string `json:"volumeId"`
	}
	if err := json.Unmarshal(rec.ResponseElements, &rp); err != nil {
		return nil, fmt.Errorf("parse CreateVolume responseElements: %w", err)
	}
	if rp.VolumeID == "" {
		return nil, fmt.Errorf("CreateVolume response missing volumeId")
	}
	return []Resource{{ID: rp.VolumeID, Type: "volume"}}, nil
}

func extractCreateDBInstance(rec record) ([]Resource, error) {
	var rp struct {
		DBInstance struct {
			DBInstanceIdentifier string `json:"dbInstanceIdentifier"`
		} `json:"dBInstance"`
	}
	if err := json.Unmarshal(rec.ResponseElements, &rp); err != nil {
		return nil, fmt.Errorf("parse CreateDBInstance responseElements: %w", err)
	}
	if rp.DBInstance.DBInstanceIdentifier == "" {
		return nil, fmt.Errorf("CreateDBInstance response missing dbInstanceIdentifier")
	}
	return []Resource{{ID: rp.DBInstance.DBInstanceIdentifier, Type: "db"}}, nil
}

// ExistingTags extracts the tags supplied at creation time, if any.
// EC2 uses requestParameters.tagSpecifications; RDS uses requestParameters.tags.
func (e *CloudTrailEvent) ExistingTags() map[string]string {
	if len(e.RequestParameters) == 0 {
		return nil
	}
	var rp struct {
		TagSpecifications []TagSpecification `json:"tagSpecifications"`
		Tags              []Tag              `json:"tags"`
	}
	if err := json.Unmarshal(e.RequestParameters, &rp); err != nil {
		return nil
	}
	out := map[string]string{}
	for _, spec := range rp.TagSpecifications {
		for k, v := range TagSet(spec.Tags) {
			out[k] = v
		}
	}
	for k, v := range TagSet(rp.Tags) {
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// IsASGManaged reports whether the event looks like it was issued by an
// Auto Scaling group (ASG-launched instances must be skipped so the ASG
// tag policy owns them).
func (e *CloudTrailEvent) IsASGManaged() bool {
	ua := strings.ToLower(e.UserAgent)
	if strings.Contains(ua, "auto-scaling") || strings.Contains(ua, "autoscaling") {
		return true
	}
	// ASG passes a reserved tag on every instance it launches.
	for k := range e.ExistingTags() {
		if strings.HasPrefix(strings.ToLower(k), "aws:autoscaling:") {
			return true
		}
	}
	return false
}
