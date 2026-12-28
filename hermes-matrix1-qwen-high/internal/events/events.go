// Package events parses CloudTrail events delivered through EventBridge to SQS
// and extracts the resources that need tag compliance evaluation.
package events

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ResourceType identifies the kind of AWS resource a target maps to.
type ResourceType string

const (
	ResourceEC2Instance ResourceType = "ec2-instance"
	ResourceEBSVolume   ResourceType = "ebs-volume"
	ResourceRDSInstance ResourceType = "rds-instance"
)

// UserIdentity mirrors the CloudTrail userIdentity block.
type UserIdentity struct {
	Type           string          `json:"type"`
	AccountID      string          `json:"accountId"`
	Arn            string          `json:"arn"`
	PrincipalArn   string          `json:"principalArn"`
	AccessKeyID    string          `json:"accessKeyId"`
	SessionContext *SessionContext `json:"sessionContext,omitempty"`
}

// SessionContext is present when the call was made with temporary credentials.
type SessionContext struct {
	SessionIssuer SessionIssuer `json:"sessionIssuer"`
}

// SessionIssuer describes the role used to obtain temporary credentials.
type SessionIssuer struct {
	Type string `json:"type"`
	Name string `json:"userName"`
	Arn  string `json:"arn"`
}

// CloudTrailEvent is the subset of a CloudTrail event this pipeline consumes.
type CloudTrailEvent struct {
	EventName         string          `json:"eventName"`
	EventSource       string          `json:"eventSource"`
	AWSRegion         string          `json:"awsRegion"`
	EventID           string          `json:"eventID"`
	EventTime         string          `json:"eventTime"`
	ErrorCode         string          `json:"errorCode,omitempty"`
	UserIdentity      UserIdentity    `json:"userIdentity"`
	ResponseElements  json.RawMessage `json:"responseElements,omitempty"`
	RequestParameters json.RawMessage `json:"requestParameters,omitempty"`
}

// Target is a single resource extracted from an event.
type Target struct {
	Type         ResourceType
	ID           string
	Region       string
	AccountID    string
	EventID      string
	EventName    string
	CallerARN    string // derived caller (role ARN for assumed roles)
	RequestTags  map[string]string
	ASGManaged   bool
	EventHasTags bool
}

// ParseMessage parses an SQS message body. Supported shapes:
//  1. a single CloudTrail event JSON object
//  2. {"detail": <cloudtrail event>} (EventBridge-wrapped)
//  3. {"Entries": [<cloudtrail event>, ...]} (batched events)
func ParseMessage(body []byte) ([]CloudTrailEvent, error) {
	body = trimNullBytes(body)
	if len(body) == 0 {
		return nil, fmt.Errorf("empty message body")
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("message is not valid JSON: %w", err)
	}

	if raw, ok := probe["Entries"]; ok {
		var events []CloudTrailEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			return nil, fmt.Errorf("decoding Entries: %w", err)
		}
		return events, nil
	}
	if raw, ok := probe["detail"]; ok {
		var ev CloudTrailEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, fmt.Errorf("decoding detail: %w", err)
		}
		return []CloudTrailEvent{ev}, nil
	}

	var ev CloudTrailEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("decoding event: %w", err)
	}
	return []CloudTrailEvent{ev}, nil
}

func trimNullBytes(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c != 0 {
			out = append(out, c)
		}
	}
	return out
}

// Supported reports whether the event names an action this pipeline handles.
func (e CloudTrailEvent) Supported() bool {
	switch {
	case e.EventSource == "ec2.amazonaws.com" && e.EventName == "RunInstances":
		return true
	case e.EventSource == "ec2.amazonaws.com" && e.EventName == "CreateVolume":
		return true
	case strings.HasPrefix(e.EventSource, "rds.") && e.EventName == "CreateDBInstance":
		return true
	default:
		return false
	}
}

// ExtractTargets pulls the resources created by an event out of its
// responseElements/requestParameters. RunInstances may yield several targets.
func ExtractTargets(e CloudTrailEvent) ([]Target, error) {
	if !e.Supported() {
		return nil, nil
	}
	base := Target{
		Region:    e.AWSRegion,
		AccountID: e.UserIdentity.AccountID,
		EventID:   e.EventID,
		EventName: e.EventName,
		CallerARN: DeriveCaller(e.UserIdentity),
	}

	switch {
	case e.EventName == "RunInstances":
		return extractRunInstances(e, base)
	case e.EventName == "CreateVolume":
		return extractCreateVolume(e, base)
	default:
		return extractCreateDBInstance(e, base)
	}
}

type instancesSet struct {
	Items []struct {
		InstanceID string `json:"instanceId"`
	} `json:"items"`
}

type responseElements struct {
	InstancesSet         instancesSet `json:"instancesSet"`
	VolumeID             string       `json:"volumeId"`
	DBInstanceIdentifier string       `json:"dBInstanceIdentifier"`
	DBInstanceArn        string       `json:"dBInstanceArn"`
}

func extractRunInstances(e CloudTrailEvent, base Target) ([]Target, error) {
	var resp responseElements
	if len(e.ResponseElements) > 0 {
		if err := json.Unmarshal(e.ResponseElements, &resp); err != nil {
			return nil, fmt.Errorf("decoding RunInstances responseElements: %w", err)
		}
	}
	reqTags := parseTagSpecifications(e.RequestParameters)
	base.RequestTags = reqTags
	base.ASGManaged = hasASGTag(reqTags)

	targets := make([]Target, 0, len(resp.InstancesSet.Items))
	for _, item := range resp.InstancesSet.Items {
		if item.InstanceID == "" {
			continue
		}
		t := base
		t.Type = ResourceEC2Instance
		t.ID = item.InstanceID
		targets = append(targets, t)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("RunInstances event %s contains no instance IDs", e.EventID)
	}
	return targets, nil
}

func extractCreateVolume(e CloudTrailEvent, base Target) ([]Target, error) {
	var resp responseElements
	if len(e.ResponseElements) > 0 {
		if err := json.Unmarshal(e.ResponseElements, &resp); err != nil {
			return nil, fmt.Errorf("decoding CreateVolume responseElements: %w", err)
		}
	}
	if resp.VolumeID == "" {
		return nil, fmt.Errorf("CreateVolume event %s has no volumeId", e.EventID)
	}
	base.RequestTags = parseTagSpecifications(e.RequestParameters)
	base.Type = ResourceEBSVolume
	base.ID = resp.VolumeID
	return []Target{base}, nil
}

func extractCreateDBInstance(e CloudTrailEvent, base Target) ([]Target, error) {
	var resp responseElements
	if len(e.ResponseElements) > 0 {
		if err := json.Unmarshal(e.ResponseElements, &resp); err != nil {
			return nil, fmt.Errorf("decoding CreateDBInstance responseElements: %w", err)
		}
	}
	id := resp.DBInstanceIdentifier
	if id == "" && resp.DBInstanceArn != "" {
		// ARN form: arn:aws:rds:region:acct:db:name
		parts := strings.Split(resp.DBInstanceArn, ":")
		if len(parts) > 1 {
			id = parts[len(parts)-1]
		}
	}
	if id == "" {
		return nil, fmt.Errorf("CreateDBInstance event %s has no identifier", e.EventID)
	}
	base.Type = ResourceRDSInstance
	base.ID = id
	return []Target{base}, nil
}

// parseTagSpecifications reads requestParameters tag payloads. CloudTrail
// nests tags differently per action, so three shapes are accepted:
//
//	tagSpecifications: [{ "items": [...] }]           (RunInstances)
//	tagSpecifications: [{ "tagSet": { "items": [...] } }] (some EC2 shapes)
//	tagSet: { "items": [...] }                        (CreateVolume)
func parseTagSpecifications(raw json.RawMessage) map[string]string {
	tags := map[string]string{}
	if len(raw) == 0 {
		return tags
	}
	var req struct {
		TagSpecifications []json.RawMessage `json:"tagSpecifications"`
		TagSet            *tagSet           `json:"tagSet"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return tags
	}
	for _, specRaw := range req.TagSpecifications {
		var spec struct {
			Items  []tagItem `json:"items"`
			TagSet *tagSet   `json:"tagSet"`
		}
		if err := json.Unmarshal(specRaw, &spec); err != nil {
			continue
		}
		mergeTagItems(tags, spec.Items)
		if spec.TagSet != nil {
			mergeTagItems(tags, spec.TagSet.Items)
		}
	}
	if req.TagSet != nil {
		mergeTagItems(tags, req.TagSet.Items)
	}
	return tags
}

type tagItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type tagSet struct {
	Items []tagItem `json:"items"`
}

func mergeTagItems(tags map[string]string, items []tagItem) {
	for _, item := range items {
		if item.Key != "" {
			tags[item.Key] = item.Value
		}
	}
}

const asgTagKey = "aws:autoscaling:groupName"

func hasASGTag(tags map[string]string) bool {
	_, ok := tags[asgTagKey]
	return ok
}

// ASGTagKey is the tag Auto Scaling attaches to instances it manages.
const ASGTagKey = asgTagKey
