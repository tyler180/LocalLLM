package event

import (
	"encoding/json"
	"fmt"
	"strings"
)

type ResourceRef struct {
	Service string // ec2-instance, ec2-volume, rds
	ID      string
	ARN     string
}

type Parsed struct {
	EventID       string
	EventName     string
	EventSource   string
	EventTime     string
	SourceAccount string
	Region        string
	Caller        string // derived createdby
	Resources     []ResourceRef
	Raw           string
	IsAutoScaling bool
}

type rawEvent struct {
	EventID            string          `json:"eventID"`
	EventName          string          `json:"eventName"`
	EventSource        string          `json:"eventSource"`
	EventTime          string          `json:"eventTime"`
	AWSRegion          string          `json:"awsRegion"`
	UserIdentity       json.RawMessage `json:"userIdentity"`
	RequestParameters  json.RawMessage `json:"requestParameters"`
	ResponseElements   json.RawMessage `json:"responseElements"`
	SourceIdentity     json.RawMessage `json:"sourceIdentity"`
	RecipientAccountID string          `json:"recipientAccountId"`
}

// Parse CloudTrail JSON (EventBridge detail). Returns error on malformed.
func Parse(body string) (Parsed, error) {
	var r rawEvent
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return Parsed{}, fmt.Errorf("malformed CloudTrail event: %w", err)
	}
	if r.EventName == "" || r.EventSource == "" {
		return Parsed{}, fmt.Errorf("malformed CloudTrail event: missing eventName/eventSource")
	}
	p := Parsed{EventID: r.EventID, EventName: r.EventName, EventSource: r.EventSource, EventTime: r.EventTime, Region: r.AWSRegion, Raw: body}
	// source account: prefer recipientAccountId, fallback userIdentity.accountId
	p.SourceAccount = r.RecipientAccountID
	var ui struct {
		AccountID      string `json:"accountId"`
		Type           string `json:"type"`
		PrincipalID    string `json:"principalId"`
		SessionContext struct {
			SessionIssuer struct {
				UserName  string `json:"userName"`
				AccountID string `json:"accountId"`
				Arn       string `json:"arn"`
				Type      string `json:"type"`
			} `json:"sessionIssuer"`
			WebIDFederationData struct {
				FederatedProvider string `json:"FederatedProvider"`
			} `json:"webIdFederationData"`
		} `json:"sessionContext"`
		Arn      string `json:"arn"`
		UserName string `json:"userName"`
	}
	if len(r.UserIdentity) > 0 {
		_ = json.Unmarshal(r.UserIdentity, &ui)
		if p.SourceAccount == "" {
			p.SourceAccount = ui.AccountID
		}
		// createdby derivation
		switch {
		case ui.SessionContext.SessionIssuer.UserName != "":
			p.Caller = ui.SessionContext.SessionIssuer.UserName
		case ui.UserName != "":
			p.Caller = ui.UserName
		case ui.SessionContext.SessionIssuer.Arn != "":
			p.Caller = lastSegment(ui.SessionContext.SessionIssuer.Arn)
		case ui.Arn != "":
			p.Caller = lastSegment(ui.Arn)
		case ui.PrincipalID != "":
			// principalId like "123456789012:iam-user" or assumed-role name:role
			p.Caller = strings.TrimPrefix(ui.PrincipalID, "assumed-role/")
		}
		if strings.Contains(ui.PrincipalID, "AutoScaling") || strings.Contains(ui.SessionContext.SessionIssuer.Arn, "AutoScaling") {
			p.IsAutoScaling = true
		}
	}
	// Fallback: scan raw for AutoScaling markers (ASG service-linked role)
	if strings.Contains(body, "AutoScaling") && strings.Contains(body, "service-role") {
		p.IsAutoScaling = true
	}
	// Extract resources
	switch {
	case r.EventSource == "aws.ec2" && r.EventName == "RunInstances":
		var resp struct {
			Instances []struct {
				InstanceID string `json:"instanceId"`
			} `json:"instancesSet"`
		}
		_ = json.Unmarshal(r.ResponseElements, &resp)
		for _, in := range resp.Instances {
			if in.InstanceID != "" {
				p.Resources = append(p.Resources, ResourceRef{Service: "ec2-instance", ID: in.InstanceID})
			}
		}
	case r.EventSource == "aws.ec2" && r.EventName == "CreateVolume":
		var resp struct {
			VolumeID string `json:"volumeId"`
		}
		_ = json.Unmarshal(r.ResponseElements, &resp)
		if resp.VolumeID != "" {
			p.Resources = append(p.Resources, ResourceRef{Service: "ec2-volume", ID: resp.VolumeID})
		}
	case r.EventSource == "aws.rds" && r.EventName == "CreateDBInstance":
		var resp struct {
			DBInstance struct {
				DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
				DBInstanceArn        string `json:"dBInstanceArn"`
			} `json:"dBInstance"`
		}
		_ = json.Unmarshal(r.ResponseElements, &resp)
		if resp.DBInstance.DBInstanceIdentifier != "" {
			p.Resources = append(p.Resources, ResourceRef{Service: "rds", ID: resp.DBInstance.DBInstanceIdentifier, ARN: resp.DBInstance.DBInstanceArn})
		}
	default:
		return Parsed{}, fmt.Errorf("unsupported event %s.%s", r.EventSource, r.EventName)
	}
	if len(p.Resources) == 0 {
		return Parsed{}, fmt.Errorf("no resource identifiers in %s.%s response", r.EventSource, r.EventName)
	}
	return p, nil
}

func lastSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}
