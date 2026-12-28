package event

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ResourceType identifies the AWS resource kind a CloudTrail event created.
type ResourceType string

const (
	ResourceEC2Instance ResourceType = "instance"
	ResourceEBSVolume   ResourceType = "volume"
	ResourceRDSInstance ResourceType = "db"
)

// Target is one resource to tag, derived from a CloudTrail event.
type Target struct {
	Type      ResourceType
	ID        string
	Region    string
	AccountID string
}

// ParsedEvent is a normalized CloudTrail API event.
type ParsedEvent struct {
	EventID   string
	EventName string
	Source    string // e.g. "ec2.RunInstances"
	Region    string
	AccountID string
	Caller    string // derived createdby value
	Targets   []Target
	Raw       json.RawMessage
}

// envelope mirrors the EventBridge -> SQS delivery of a CloudTrail event.
type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Detail     json.RawMessage `json:"detail"`
}

// detail is the CloudTrail record embedded in the EventBridge event.
type detail struct {
	EventID           string          `json:"eventID"`
	EventName         string          `json:"eventName"`
	EventSource       string          `json:"eventSource"`
	AWSRegion         string          `json:"awsRegion"`
	UserIdentity      json.RawMessage `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
	Resources         []struct {
		Type string `json:"type"`
		ID   string `json:"ID"`
	} `json:"resources"`
}

// Parse decodes an SQS message body. The body may be an EventBridge
// envelope ({"detail": {...}}) or a bare CloudTrail record.
func Parse(body string) (ParsedEvent, error) {
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err == nil && len(env.Detail) > 0 {
		return parseDetail(env.Detail)
	}
	var d detail
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		return ParsedEvent{}, fmt.Errorf("malformed message: %w", err)
	}
	return parseDetailStruct(d)
}

func parseDetail(raw json.RawMessage) (ParsedEvent, error) {
	var d detail
	if err := json.Unmarshal(raw, &d); err != nil {
		return ParsedEvent{}, fmt.Errorf("malformed detail: %w", err)
	}
	return parseDetailStruct(d)
}

func parseDetailStruct(d detail) (ParsedEvent, error) {
	if d.EventName == "" {
		return ParsedEvent{}, fmt.Errorf("malformed message: missing eventName")
	}
	if d.AWSRegion == "" {
		return ParsedEvent{}, fmt.Errorf("malformed message: missing awsRegion")
	}
	// Account comes from userIdentity.accountId; fall back to resources[0].
	acct := accountFromIdentity(d.UserIdentity)
	if acct == "" {
		return ParsedEvent{}, fmt.Errorf("malformed message: missing userIdentity.accountId")
	}
	caller := callerFromIdentity(d.UserIdentity)
	if caller == "" {
		return ParsedEvent{}, fmt.Errorf("malformed message: no identifiable caller")
	}
	var targets []Target
	switch d.EventName {
	case "RunInstances":
		targets = runInstancesTargets(d.ResponseElements)
	case "CreateVolume":
		if id := volumeID(d.ResponseElements); id != "" {
			targets = []Target{{Type: ResourceEBSVolume, ID: id, Region: d.AWSRegion, AccountID: acct}}
		}
	case "CreateDBInstance":
		if id := dbInstanceID(d.ResponseElements); id != "" {
			targets = []Target{{Type: ResourceRDSInstance, ID: id, Region: d.AWSRegion, AccountID: acct}}
		}
	default:
		return ParsedEvent{}, fmt.Errorf("unsupported eventName %q", d.EventName)
	}
	if len(targets) == 0 {
		return ParsedEvent{}, fmt.Errorf("event %s produced no resource identifiers", d.EventName)
	}
	return ParsedEvent{
		EventID:   d.EventID,
		EventName: d.EventName,
		Source:    d.EventSource,
		Region:    d.AWSRegion,
		AccountID: acct,
		Caller:    caller,
		Targets:   targets,
	}, nil
}

func accountFromIdentity(raw json.RawMessage) string {
	var ui struct {
		AccountID string `json:"accountId"`
	}
	_ = json.Unmarshal(raw, &ui)
	return ui.AccountID
}

// callerFromIdentity derives createdby. For assumed roles the session name
// (the part after the final '/') is used; for IAM users the userName;
// otherwise the principalId. Falls back to the ARN.
func callerFromIdentity(raw json.RawMessage) string {
	var ui struct {
		Type        string `json:"type"`
		PrincipalID string `json:"principalId"`
		UserName    string `json:"userName"`
		ARN         string `json:"arn"`
	}
	if err := json.Unmarshal(raw, &ui); err != nil {
		return ""
	}
	switch ui.Type {
	case "AssumedRole":
		if idx := strings.LastIndex(ui.ARN, "/"); idx >= 0 && idx+1 < len(ui.ARN) {
			return ui.ARN[idx+1:]
		}
		if ui.PrincipalID != "" {
			if idx := strings.LastIndex(ui.PrincipalID, "/"); idx >= 0 {
				return ui.PrincipalID[idx+1:]
			}
			return ui.PrincipalID
		}
	case "IAMUser":
		if ui.UserName != "" {
			return ui.UserName
		}
	}
	if ui.PrincipalID != "" {
		return ui.PrincipalID
	}
	return ui.ARN
}

func runInstancesTargets(resp json.RawMessage) []Target {
	var r struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return nil
	}
	var out []Target
	for _, it := range r.InstancesSet.Items {
		if it.InstanceID != "" {
			out = append(out, Target{Type: ResourceEC2Instance, ID: it.InstanceID})
		}
	}
	return out
}

func volumeID(resp json.RawMessage) string {
	var r struct {
		VolumeID string `json:"volumeId"`
	}
	_ = json.Unmarshal(resp, &r)
	return r.VolumeID
}

func dbInstanceID(resp json.RawMessage) string {
	var r struct {
		DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
	}
	_ = json.Unmarshal(resp, &r)
	return r.DBInstanceIdentifier
}
