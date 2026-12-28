// Package events parses CloudTrail management events delivered through
// EventBridge into SQS. It supports EC2 RunInstances (single and multi
// instance), EC2 CreateVolume and RDS CreateDBInstance.
package events

import (
	"encoding/json"
	"fmt"
	"strings"
)

// EventType is the normalized kind of creation event we act on.
type EventType string

const (
	EventRunInstances     EventType = "ec2-runinstances"
	EventCreateVolume     EventType = "ec2-createvolume"
	EventCreateDBInstance EventType = "rds-createdbinstance"
)

// Event is the normalized subset of a CloudTrail event we act on.
type Event struct {
	EventID   string
	EventName string
	EventTime string
	Region    string
	AccountID string
	EventType EventType
	// ResourceIDs holds created resource IDs, e.g. ["i-1","i-2"].
	ResourceIDs []string
	// Caller identity derived from userIdentity.
	CallerArn     string
	CallerType    string // AssumeRole, IAMUser, AssumedRole, Root, ...
	CallerAccount string
	PrincipalArn  string
}

type cloudTrailEvent struct {
	EventID      string `json:"eventID"`
	EventName    string `json:"eventName"`
	EventTime    string `json:"eventTime"`
	AWSRegion    string `json:"awsRegion"`
	UserIdentity struct {
		Type         string `json:"type"`
		ARN          string `json:"arn"`
		AccountID    string `json:"accountId"`
		PrincipalArn string `json:"principalId"`
	} `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
}

// Parse decodes an EventBridge envelope whose `detail` is a CloudTrail event.
// It returns (nil, nil) when the event is not one we manage.
func Parse(body string) (*Event, error) {
	var env struct {
		ID         string          `json:"id"`
		Source     string          `json:"source"`
		Detail     json.RawMessage `json:"detail"`
		DetailType string          `json:"detail-type"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, fmt.Errorf("parse eventbridge envelope: %w", err)
	}
	if env.Source != "aws.cloudtrail" {
		return nil, nil // not ours
	}
	var ct cloudTrailEvent
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		return nil, fmt.Errorf("parse cloudtrail detail: %w", err)
	}

	switch ct.EventName {
	case "RunInstances":
		ids, err := runInstanceIDs(ct.ResponseElements)
		if err != nil {
			return nil, fmt.Errorf("RunInstances: %w", err)
		}
		return build(&ct, EventRunInstances, ids), nil
	case "CreateVolume":
		id := nestedString(ct.ResponseElements, "volumeSet", "items", "0", "volumeId")
		if id == "" {
			return nil, nil // not actionable
		}
		return build(&ct, EventCreateVolume, []string{id}), nil
	case "CreateDBInstance":
		id := nestedString(ct.ResponseElements, "dBInstanceIdentifier", "dBInstanceIdentifier")
		if id == "" {
			return nil, nil
		}
		return build(&ct, EventCreateDBInstance, []string{id}), nil
	default:
		return nil, nil
	}
}

func build(ct *cloudTrailEvent, et EventType, ids []string) *Event {
	return &Event{
		EventID:       ct.EventID,
		EventName:     ct.EventName,
		EventTime:     ct.EventTime,
		Region:        ct.AWSRegion,
		AccountID:     ct.UserIdentity.AccountID,
		EventType:     et,
		ResourceIDs:   ids,
		CallerArn:     ct.UserIdentity.ARN,
		CallerType:    ct.UserIdentity.Type,
		CallerAccount: ct.UserIdentity.AccountID,
		PrincipalArn:  ct.UserIdentity.PrincipalArn,
	}
}

// runInstanceIDs extracts instanceIds from responseElements.instancesSet.items[*].instanceId.
// Handles the multi-instance case: one RunInstances call with count=N returns N entries.
func runInstanceIDs(responseElements json.RawMessage) ([]string, error) {
	var re struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(responseElements, &re); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(re.InstancesSet.Items))
	for _, it := range re.InstancesSet.Items {
		if it.InstanceID != "" {
			ids = append(ids, it.InstanceID)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no instanceIds in responseElements")
	}
	return ids, nil
}

// nestedString walks a JSON value by map keys and numeric array indices.
func nestedString(raw json.RawMessage, path ...string) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	for _, p := range path {
		switch cur := v.(type) {
		case map[string]any:
			var ok bool
			v, ok = cur[p]
			if !ok {
				return ""
			}
		case []any:
			idx := 0
			if _, err := fmt.Sscanf(p, "%d", &idx); err != nil || idx < 0 || idx >= len(cur) {
				return ""
			}
			v = cur[idx]
		default:
			return ""
		}
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// DerivedCreatedFrom returns a normalized createdby value derived from the
// caller identity, including assumed-role sessions.
//
//   - AssumeRole (temporary credentials from STS):
//     assumed-role/<roleName>/<sessionName>
//   - IAMUser: user/<userName>
//   - Fallback: last path segment of the ARN.
func DerivedCreatedFrom(e *Event) string {
	arn := e.CallerArn
	if arn == "" {
		return "unknown"
	}
	// STS assumed-role ARNs: arn:aws:sts::acct:assumed-role/RoleName/session
	if e.CallerType == "AssumeRole" || e.CallerType == "AssumedRole" {
		if idx := strings.LastIndex(arn, ":"); idx >= 0 {
			parts := strings.Split(arn[idx+1:], "/")
			if len(parts) >= 3 && parts[0] == "assumed-role" {
				return fmt.Sprintf("assumed-role/%s/%s", parts[1], parts[2])
			}
		}
	}
	if e.CallerType == "IAMUser" {
		parts := strings.Split(arn, "/")
		return "user/" + parts[len(parts)-1]
	}
	parts := strings.Split(arn, "/")
	return parts[len(parts)-1]
}
