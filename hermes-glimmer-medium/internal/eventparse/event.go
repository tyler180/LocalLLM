// Package eventparse extracts the compliance-relevant facts from an
// EventBridge-delivered CloudTrail API event. Parsing is pure and offline.
package eventparse

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type ResourceKind string

const (
	KindEC2Instance ResourceKind = "ec2-instance"
	KindEBSVolume   ResourceKind = "ebs-volume"
	KindRDSInstance ResourceKind = "rds-db-instance"
)

type ResourceRef struct {
	Kind ResourceKind
	ID   string
}

type ParsedEvent struct {
	EventID       string
	EventName     string
	Source        string // e.g. "aws.ec2"
	Account       string // source account that made the API call
	Region        string
	Caller        string // derived createdby value
	Resources     []ResourceRef
	Handled       bool // false for event names this pipeline does not tag
	SkippedReason string
}

type envelope struct {
	ID     string          `json:"id"`
	Detail json.RawMessage `json:"detail"`
}

type detail struct {
	EventSource  string          `json:"eventSource"`
	EventName    string          `json:"eventName"`
	AWSRegion    string          `json:"awsRegion"`
	EventID      string          `json:"eventID"`
	AccountID    string          `json:"accountId"`
	Recipient    string          `json:"recipientAccountId"`
	UserIdentity json.RawMessage `json:"userIdentity"`
	Request      json.RawMessage `json:"requestParameters"`
	Response     json.RawMessage `json:"responseElements"`
}

type userIdentity struct {
	Type           string `json:"type"`
	ARN            string `json:"arn"`
	AccountID      string `json:"accountId"`
	PrincipalID    string `json:"principalId"`
	SessionContext struct {
		SessionIssuer struct {
			UserName string `json:"userName"`
			ARN      string `json:"arn"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

// Parse decodes one SQS message body (an EventBridge event) into a
// ParsedEvent. A syntactically valid event for an unhandled API call returns
// Handled=false rather than an error, so it is acked instead of retried.
// Truly malformed input returns an error.
func Parse(body string) (*ParsedEvent, error) {
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, fmt.Errorf("malformed EventBridge envelope: %w", err)
	}
	if len(env.Detail) == 0 {
		return nil, errors.New("malformed EventBridge event: missing detail")
	}
	var d detail
	if err := json.Unmarshal(env.Detail, &d); err != nil {
		return nil, fmt.Errorf("malformed CloudTrail detail: %w", err)
	}
	if d.EventName == "" {
		return nil, errors.New("malformed CloudTrail detail: missing eventName")
	}
	// Account resolution: the identity's account is authoritative; fall
	// back to the detail-level fields EventBridge sometimes populates.
	account := ""
	if len(d.UserIdentity) > 0 {
		var ui userIdentity
		if err := json.Unmarshal(d.UserIdentity, &ui); err == nil {
			account = ui.AccountID
		}
	}
	if account == "" {
		account = d.AccountID
	}
	if account == "" {
		account = d.Recipient
	}
	if account == "" || d.AWSRegion == "" {
		return nil, fmt.Errorf("malformed CloudTrail detail: missing account or region (account=%q region=%q)", account, d.AWSRegion)
	}

	pe := &ParsedEvent{
		EventID:   firstNonEmpty(d.EventID, env.ID),
		EventName: d.EventName,
		Source:    d.EventSource,
		Account:   account,
		Region:    d.AWSRegion,
	}
	if len(d.UserIdentity) > 0 {
		var ui userIdentity
		if err := json.Unmarshal(d.UserIdentity, &ui); err == nil {
			pe.Caller = deriveCaller(ui)
		}
	}
	if pe.Caller == "" {
		pe.SkippedReason = "no derivable caller identity"
		return pe, nil
	}
	resources, handled := extractResources(d)
	if !handled {
		pe.Handled = false
		return pe, nil
	}
	if len(resources) == 0 {
		// e.g. RunInstances succeeded but response had no instancesSet.
		// Treat as a parse-level failure worth surfacing, not a silent ack.
		return nil, fmt.Errorf("event %s (%s) carried no taggable resource IDs", d.EventName, d.EventSource)
	}
	pe.Handled = true
	pe.Resources = resources
	return pe, nil
}

// deriveCaller converts a CloudTrail userIdentity into the createdby value.
// Assumed roles use the issuing role's name (sessionIssuer.userName, e.g.
// "my-role"), falling back to the role segment of the assumed-role ARN.
// Plain IAM users use their userName. Service-linked / AWS-service
// principals have no human/role caller and yield "" (caller skipped).
func deriveCaller(ui userIdentity) string {
	switch ui.Type {
	case "AssumedRole":
		if ui.SessionContext.SessionIssuer.UserName != "" {
			return ui.SessionContext.SessionIssuer.UserName
		}
		if ui.SessionContext.SessionIssuer.ARN != "" {
			return roleNameFromARN(ui.SessionContext.SessionIssuer.ARN)
		}
		return roleNameFromARN(ui.ARN)
	case "IAMUser":
		// IAMUser identities carry the user name in the ARN's last segment.
		if ui.ARN != "" {
			if parts := strings.Split(ui.ARN, "/"); len(parts) > 0 {
				return parts[len(parts)-1]
			}
		}
		return ""
	default:
		return ""
	}
}

func roleNameFromARN(arn string) string {
	// arn:aws:sts::<acct>:assumed-role/<role>/<session>
	parts := strings.Split(arn, "/")
	if len(parts) >= 2 {
		return parts[1]
	}
	return ""
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func extractResources(d detail) ([]ResourceRef, bool) {
	switch {
	case d.EventSource == "aws.ec2" && d.EventName == "RunInstances":
		var resp struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(d.Response, &resp); err == nil {
			var out []ResourceRef
			for _, it := range resp.InstancesSet.Items {
				if it.InstanceID != "" {
					out = append(out, ResourceRef{Kind: KindEC2Instance, ID: it.InstanceID})
				}
			}
			return out, true
		}
	case d.EventSource == "aws.ec2" && d.EventName == "CreateVolume":
		var resp struct {
			VolumeID string `json:"volumeId"`
		}
		if err := json.Unmarshal(d.Response, &resp); err == nil && resp.VolumeID != "" {
			return []ResourceRef{{Kind: KindEBSVolume, ID: resp.VolumeID}}, true
		}
	case d.EventSource == "aws.rds" && d.EventName == "CreateDBInstance":
		var resp struct {
			DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
		}
		if err := json.Unmarshal(d.Response, &resp); err == nil && resp.DBInstanceIdentifier != "" {
			return []ResourceRef{{Kind: KindRDSInstance, ID: resp.DBInstanceIdentifier}}, true
		}
		// Some deliveries put the identifier only in requestParameters.
		var req struct {
			DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
		}
		if err := json.Unmarshal(d.Request, &req); err == nil && req.DBInstanceIdentifier != "" {
			return []ResourceRef{{Kind: KindRDSInstance, ID: req.DBInstanceIdentifier}}, true
		}
	}
	return nil, false
}
