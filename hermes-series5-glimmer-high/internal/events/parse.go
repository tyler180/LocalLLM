// Package events parses CloudTrail API events as delivered by EventBridge
// to SQS. The SQS message Body is the EventBridge envelope; the CloudTrail
// payload lives in envelope.detail.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Kind identifies the resource type created by a CloudTrail API call.
type Kind string

const (
	KindEC2Instance Kind = "ec2-instance"
	KindEBSVolume   Kind = "ebs-volume"
	KindRDSInstance Kind = "rds-db-instance"
)

// ResourceRef is one created resource from one CloudTrail event.
type ResourceRef struct {
	Kind Kind
	ID   string
}

// ParsedEvent is the normalized form of one CloudTrail API event.
type ParsedEvent struct {
	EventID         string
	EventName       string
	EventSource     string
	Region          string
	SourceAccount   string
	Caller          string // derived createdby value
	CallerType      string
	FromAutoScaling bool
	Resources       []ResourceRef
}

// ErrMalformed marks messages that can never succeed on retry (bad JSON,
// missing fields, unknown event). The handler treats these as consumed,
// not as batch-item failures, so they do not loop through the DLQ.
var ErrMalformed = errors.New("malformed event")

func malformedf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, args...))
}

type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Detail     json.RawMessage `json:"detail"`
}

type userIdentity struct {
	Type        string `json:"type"`
	AccountID   string `json:"accountId"`
	ARN         string `json:"arn"`
	PrincipalID string `json:"principalId"`
	UserName    string `json:"userName"`
	ServiceName string `json:"serviceName"`
}

type detail struct {
	EventID            string          `json:"eventID"`
	EventName          string          `json:"eventName"`
	EventSource        string          `json:"eventSource"`
	AWSRegion          string          `json:"awsRegion"`
	RecipientAccountID string          `json:"recipientAccountId"`
	UserIdentity       *userIdentity   `json:"userIdentity"`
	RequestParameters  json.RawMessage `json:"requestParameters"`
	ResponseElements   json.RawMessage `json:"responseElements"`
}

// Parse decodes one SQS message Body into a ParsedEvent.
func Parse(body string) (*ParsedEvent, error) {
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, malformedf("invalid JSON: %v", err)
	}
	if len(env.Detail) == 0 {
		return nil, malformedf("missing detail")
	}
	var d detail
	if err := json.Unmarshal(env.Detail, &d); err != nil {
		return nil, malformedf("invalid detail: %v", err)
	}
	if d.EventName == "" {
		return nil, malformedf("missing detail.eventName")
	}

	region := d.AWSRegion
	if region == "" {
		region = env.Region
	}
	if region == "" {
		return nil, malformedf("missing region (detail.awsRegion / envelope.region)")
	}

	account := ""
	if d.UserIdentity != nil {
		account = d.UserIdentity.AccountID
	}
	if account == "" {
		account = d.RecipientAccountID
	}
	if account == "" {
		account = env.Account
	}
	if account == "" {
		return nil, malformedf("missing source account")
	}

	caller, callerType, fromASG, err := deriveCaller(d.UserIdentity)
	if err != nil {
		return nil, err
	}

	resources, err := extractResources(d)
	if err != nil {
		return nil, err
	}
	if len(resources) == 0 {
		return nil, malformedf("no resources extracted for %s", d.EventName)
	}

	return &ParsedEvent{
		EventID:         d.EventID,
		EventName:       d.EventName,
		EventSource:     d.EventSource,
		Region:          region,
		SourceAccount:   account,
		Caller:          caller,
		CallerType:      callerType,
		FromAutoScaling: fromASG,
		Resources:       resources,
	}, nil
}

// deriveCaller builds the createdby value from userIdentity. The ARN is
// preferred because for AssumedRole it uniquely identifies role + session
// (e.g. arn:aws:sts::111122223333:assumed-role/Deployer/session-1). Falls
// back to principalId, then userName, then serviceName.
func deriveCaller(ui *userIdentity) (caller, callerType string, fromASG bool, err error) {
	if ui == nil {
		return "", "", false, malformedf("missing userIdentity (cannot derive createdby)")
	}
	callerType = ui.Type
	if ui.Type == "AWSService" {
		fromASG = ui.ServiceName == "autoscaling"
	}
	switch {
	case ui.ARN != "":
		caller = ui.ARN
	case ui.PrincipalID != "":
		caller = ui.PrincipalID
	case ui.UserName != "":
		caller = ui.UserName
	case ui.ServiceName != "":
		caller = ui.ServiceName
	default:
		return "", "", false, malformedf("userIdentity has no arn/principalId/userName/serviceName")
	}
	return caller, callerType, fromASG, nil
}

func extractResources(d detail) ([]ResourceRef, error) {
	var req, resp map[string]any
	_ = json.Unmarshal(d.RequestParameters, &req)
	_ = json.Unmarshal(d.ResponseElements, &resp)

	switch d.EventName {
	case "RunInstances":
		ids := instanceIDs(resp)
		if len(ids) == 0 {
			ids = instanceIDs(req)
		}
		if len(ids) == 0 {
			return nil, malformedf("RunInstances: no instance IDs in responseElements or requestParameters")
		}
		refs := make([]ResourceRef, 0, len(ids))
		for _, id := range ids {
			refs = append(refs, ResourceRef{Kind: KindEC2Instance, ID: id})
		}
		return refs, nil
	case "CreateVolume":
		if id := nestedString(resp, "volume", "volumeId"); id != "" {
			return []ResourceRef{{Kind: KindEBSVolume, ID: id}}, nil
		}
		if id := flatString(req, "volumeId"); id != "" {
			return []ResourceRef{{Kind: KindEBSVolume, ID: id}}, nil
		}
		return nil, malformedf("CreateVolume: no volumeId in responseElements.volume or requestParameters")
	case "CreateDBInstance":
		if id := nestedString(resp, "dbInstance", "dbInstanceIdentifier"); id != "" {
			return []ResourceRef{{Kind: KindRDSInstance, ID: id}}, nil
		}
		if id := flatString(req, "dbInstanceIdentifier"); id != "" {
			return []ResourceRef{{Kind: KindRDSInstance, ID: id}}, nil
		}
		return nil, malformedf("CreateDBInstance: no dbInstanceIdentifier in responseElements.dbInstance or requestParameters")
	default:
		return nil, malformedf("unsupported eventName %q", d.EventName)
	}
}

func instanceIDs(m map[string]any) []string {
	if m == nil {
		return nil
	}
	set, ok := m["instancesSet"].(map[string]any)
	if !ok {
		return nil
	}
	items, ok := set["items"].([]any)
	if !ok {
		return nil
	}
	var ids []string
	for _, it := range items {
		if im, ok := it.(map[string]any); ok {
			if id, ok := im["instanceId"].(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func nestedString(m map[string]any, outer, inner string) string {
	if m == nil {
		return ""
	}
	if o, ok := m[outer].(map[string]any); ok {
		if s, ok := o[inner].(string); ok {
			return s
		}
	}
	return ""
}

func flatString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// IsMalformed reports whether err is a non-retryable parse error.
func IsMalformed(err error) bool { return errors.Is(err, ErrMalformed) }

// String helpers kept for tests/debugging.
var _ = strings.TrimSpace
