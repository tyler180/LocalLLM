package tagcompliance

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Event is a parsed EventBridge-wrapped CloudTrail API event.
type Event struct {
	ID           string
	Source       string // aws.ec2 / aws.rds
	EventName    string
	AccountID    string
	Region       string
	Caller       string // derived createdby value
	ResourceIDs  []string
	ResourceKind string // "instance" | "volume" | "dbinstance"
	Raw          json.RawMessage
}

type eventBridgeEvent struct {
	ID         string          `json:"id"`
	Source     string          `json:"source"`
	DetailType string          `json:"detail-type"`
	Detail     json.RawMessage `json:"detail"`
}

type cloudTrailDetail struct {
	EventName          string          `json:"eventName"`
	AWSRegion          string          `json:"awsRegion"`
	UserIdentity       json.RawMessage `json:"userIdentity"`
	RecipientAccountID string          `json:"recipientAccountId"`
	RequestParameters  json.RawMessage `json:"requestParameters"`
	ResponseElements   json.RawMessage `json:"responseElements"`
	ErrorCode          string          `json:"errorCode"`
}

// ParseEvent decodes one SQS message body. Errors are permanent for
// malformed JSON / unknown event shapes; callers return them as batch
// item failures so SQS redrive eventually moves them to the DLQ.
func ParseEvent(body string) (Event, error) {
	var eb eventBridgeEvent
	if err := json.Unmarshal([]byte(body), &eb); err != nil {
		return Event{}, fmt.Errorf("malformed EventBridge event: %w", err)
	}
	var d cloudTrailDetail
	if err := json.Unmarshal(eb.Detail, &d); err != nil {
		return Event{}, fmt.Errorf("malformed CloudTrail detail: %w", err)
	}
	if d.ErrorCode != "" {
		return Event{}, fmt.Errorf("source API call failed (%s); nothing to tag", d.ErrorCode)
	}
	ev := Event{ID: eb.ID, Source: eb.Source, EventName: d.EventName, Region: d.AWSRegion, Raw: eb.Detail}
	ev.AccountID = accountFromIdentity(d.UserIdentity)
	if ev.AccountID == "" {
		ev.AccountID = d.RecipientAccountID
	}
	if ev.AccountID == "" {
		return Event{}, fmt.Errorf("missing source account in event %s", eb.ID)
	}
	if ev.Region == "" {
		return Event{}, fmt.Errorf("missing awsRegion in event %s", eb.ID)
	}
	ev.Caller = callerFromIdentity(d.UserIdentity)
	switch {
	case eb.Source == "aws.ec2" && d.EventName == "RunInstances":
		ev.ResourceKind = "instance"
		ids, err := extractInstanceIDs(d)
		if err != nil {
			return Event{}, err
		}
		ev.ResourceIDs = ids
	case eb.Source == "aws.ec2" && d.EventName == "CreateVolume":
		ev.ResourceKind = "volume"
		var err error
		ev.ResourceIDs, err = extractStringField(d.RequestParameters, "volumeId")
		if err != nil {
			return Event{}, err
		}
	case eb.Source == "aws.rds" && d.EventName == "CreateDBInstance":
		ev.ResourceKind = "dbinstance"
		var err error
		ev.ResourceIDs, err = extractStringField(d.RequestParameters, "dbInstanceIdentifier")
		if err != nil {
			return Event{}, err
		}
	default:
		return Event{}, fmt.Errorf("unsupported event source=%s eventName=%s", eb.Source, d.EventName)
	}
	if len(ev.ResourceIDs) == 0 {
		return Event{}, fmt.Errorf("%s %s event %s carries no resource identifiers", eb.Source, d.EventName, eb.ID)
	}
	if ev.Caller == "" {
		return Event{}, fmt.Errorf("event %s has no derivable caller for createdby", eb.ID)
	}
	return ev, nil
}

func extractInstanceIDs(d cloudTrailDetail) ([]string, error) {
	for _, raw := range []json.RawMessage{d.RequestParameters, d.ResponseElements} {
		var p struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if len(raw) == 0 || json.Unmarshal(raw, &p) != nil {
			continue
		}
		var ids []string
		for _, it := range p.InstancesSet.Items {
			if it.InstanceID != "" {
				ids = append(ids, it.InstanceID)
			}
		}
		if len(ids) > 0 {
			return ids, nil
		}
	}
	return nil, fmt.Errorf("RunInstances event carries no instancesSet items")
}

func extractStringField(raw json.RawMessage, field string) ([]string, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("unparseable requestParameters: %w", err)
	}
	v, ok := m[field]
	if !ok {
		return nil, fmt.Errorf("requestParameters missing %s", field)
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil || s == "" {
		return nil, fmt.Errorf("requestParameters.%s is not a non-empty string", field)
	}
	return []string{s}, nil
}

func accountFromIdentity(raw json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	if v, ok := m["accountId"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			return s
		}
	}
	return ""
}

// callerFromIdentity derives createdby. For assumed roles prefer the
// session issuer (role name) plus session name when available; otherwise
// the principal ID (IAM user ARN or assumed-role principal). Anonymous /
// AWS-service callers yield "" and the event is rejected.
func callerFromIdentity(raw json.RawMessage) string {
	var id struct {
		Type           string `json:"type"`
		PrincipalID    string `json:"principalId"`
		SessionContext struct {
			SessionIssuer struct {
				UserName  string `json:"userName"`
				AccountID string `json:"accountId"`
			} `json:"sessionIssuer"`
			Attributes map[string]string `json:"attributes"`
		} `json:"sessionContext"`
	}
	if json.Unmarshal(raw, &id) != nil {
		return ""
	}
	switch id.Type {
	case "AssumedRole":
		if id.SessionContext.SessionIssuer.UserName != "" {
			return id.SessionContext.SessionIssuer.UserName
		}
		return id.PrincipalID
	case "AWSAccount", "IAMUser", "FederatedUser", "Root":
		if id.PrincipalID != "" {
			return id.PrincipalID
		}
	}
	if strings.HasPrefix(id.PrincipalID, "assumed-role") {
		return id.PrincipalID
	}
	return ""
}
