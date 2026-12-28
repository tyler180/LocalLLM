package handler

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SQSEvent mirrors the subset of events.SQSEvent used here (avoiding a
// hard dependency in tests for the full lambda event types).
type SQSEvent struct {
	Records []SQSRecord `json:"Records"`
}
type SQSRecord struct {
	MessageID     string `json:"messageId"`
	ReceiptHandle string `json:"receiptHandle"`
	Body          string `json:"body"`
}

// eventBridgeEnvelope: EventBridge -> SQS body.
type eventBridgeEnvelope struct {
	Source     string          `json:"source"`
	DetailType string          `json:"detail-type"`
	Region     string          `json:"region"`
	Account    string          `json:"account"`
	Detail     json.RawMessage `json:"detail"`
}

type cloudTrailDetail struct {
	EventName         string          `json:"eventName"`
	EventID           string          `json:"eventID"`
	EventTime         string          `json:"eventTime"`
	AWSRegion         string          `json:"awsRegion"`
	UserIdentity      json.RawMessage `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
	Resources         []struct {
		Type      string `json:"type"`
		ARN       string `json:"ARN"`
		AccountID string `json:"accountId"`
	} `json:"resources"`
}

type userIdentity struct {
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	AccountID      string `json:"accountId"`
	UserName       string `json:"userName"`
	SessionContext *struct {
		SessionIssuer *struct {
			Type        string `json:"type"`
			PrincipalID string `json:"principalId"`
			AccountID   string `json:"accountId"`
			Arn         string `json:"arn"`
			UserName    string `json:"userName"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

type parsedEvent struct {
	EventName     string
	EventID       string
	SourceAccount string
	Region        string
	CreatedBy     string
	Targets       []targetSpec
	SkipASG       bool
	RoleARN       string // assumed-role ARN, when present
}

type targetSpec struct {
	Kind       string
	ResourceID string
}

// ParseEventBridgeMessage decodes one SQS body. Returns error for malformed input.
func ParseEventBridgeMessage(body string) (*parsedEvent, error) {
	var env eventBridgeEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, fmt.Errorf("malformed EventBridge envelope: %w", err)
	}
	if env.Source != "aws.cloudtrail" {
		return nil, fmt.Errorf("unexpected source %q", env.Source)
	}
	var d cloudTrailDetail
	if err := json.Unmarshal(env.Detail, &d); err != nil {
		return nil, fmt.Errorf("malformed CloudTrail detail: %w", err)
	}
	var ui userIdentity
	if len(d.UserIdentity) > 0 {
		if err := json.Unmarshal(d.UserIdentity, &ui); err != nil {
			return nil, fmt.Errorf("malformed userIdentity: %w", err)
		}
	}
	pe := &parsedEvent{
		EventName: d.EventName, EventID: d.EventID,
		SourceAccount: firstNonEmpty(ui.AccountID, env.Account),
		Region:        firstNonEmpty(d.AWSRegion, env.Region),
		CreatedBy:     deriveCreatedBy(ui),
	}
	if ui.SessionContext != nil && ui.SessionContext.SessionIssuer != nil {
		pe.RoleARN = ui.SessionContext.SessionIssuer.Arn
	}
	// Auto Scaling launches RunInstances via an AWSService identity.
	if ui.Type == "AWSService" && strings.Contains(strings.ToLower(ui.PrincipalID), "autoscaling") {
		pe.SkipASG = true
	}
	var targets []targetSpec
	switch d.EventName {
	case "RunInstances":
		targets = extractRunInstances(d)
	case "CreateVolume":
		if id := extractStringField(d.RequestParameters, "volumeId"); id != "" {
			targets = []targetSpec{{Kind: "ec2", ResourceID: id}}
		}
	case "CreateDBInstance":
		if id := extractStringField(d.RequestParameters, "dbInstanceIdentifier"); id != "" {
			targets = []targetSpec{{Kind: "rds", ResourceID: id}}
		}
	default:
		return nil, fmt.Errorf("unsupported eventName %q", d.EventName)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no target resource IDs for %s", d.EventName)
	}
	pe.Targets = targets
	return pe, nil
}

func extractRunInstances(d cloudTrailDetail) []targetSpec {
	for _, raw := range []json.RawMessage{d.RequestParameters, d.ResponseElements} {
		if len(raw) == 0 {
			continue
		}
		var v struct {
			InstancesSet *struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(raw, &v); err != nil || v.InstancesSet == nil {
			continue
		}
		var out []targetSpec
		for _, it := range v.InstancesSet.Items {
			if it.InstanceID != "" {
				out = append(out, targetSpec{Kind: "ec2", ResourceID: it.InstanceID})
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func extractStringField(raw json.RawMessage, field string) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	var s string
	if err := json.Unmarshal(m[field], &s); err == nil {
		return s
	}
	return ""
}

func deriveCreatedBy(ui userIdentity) string {
	// Assumed role: prefer sessionIssuer userName (the role's identity as
	// recorded by CloudTrail), else the issuer ARN, else principalId.
	if ui.SessionContext != nil && ui.SessionContext.SessionIssuer != nil {
		iss := ui.SessionContext.SessionIssuer
		if iss.UserName != "" {
			return iss.UserName
		}
		if iss.Arn != "" {
			return iss.Arn
		}
		if iss.PrincipalID != "" {
			return iss.PrincipalID
		}
	}
	if ui.UserName != "" {
		return ui.UserName
	}
	if ui.PrincipalID != "" {
		return ui.PrincipalID
	}
	return "unknown"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
