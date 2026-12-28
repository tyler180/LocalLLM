// Package eventparse decodes CloudTrail API events as delivered through
// EventBridge into SQS. The SQS message body is the EventBridge envelope;
// the CloudTrail record lives under "detail".
package eventparse

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ResourceKind identifies the tagged resource type.
type ResourceKind string

const (
	KindInstance   ResourceKind = "instance"
	KindVolume     ResourceKind = "volume"
	KindDBInstance ResourceKind = "db_instance"
)

// ResourceRef is one resource created by a CloudTrail event, in a specific
// source account and region.
type ResourceRef struct {
	Kind    ResourceKind
	ID      string
	Account string
	Region  string
}

// ParsedEvent is the normalized view of one CloudTrail record.
type ParsedEvent struct {
	EventID     string
	EventName   string
	EventSource string
	Account     string
	Region      string
	// Resources: every instance/volume/DB instance the API call created.
	Resources []ResourceRef
	// CreatedBy is derived from userIdentity (see deriveCreatedBy).
	CreatedBy string
	// SkipAutoScaling is true for instances launched by Auto Scaling.
	SkipAutoScaling bool
	// RawDetail is kept for structured logging only; it is not trusted for
	// control flow beyond the fields above.
}

// envelope is the EventBridge delivery format.
type envelope struct {
	Version    string          `json:"version"`
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Region     string          `json:"region"`
	Time       string          `json:"time"`
	Resources  json.RawMessage `json:"resources"`
	Detail     json.RawMessage `json:"detail"`
}

// cloudTrailDetail is the CloudTrail record nested under "detail".
type cloudTrailDetail struct {
	EventVersion        string          `json:"eventVersion"`
	EventTime           string          `json:"eventTime"`
	EventSource         string          `json:"eventSource"`
	EventName           string          `json:"eventName"`
	AWSRegion           string          `json:"awsRegion"`
	UserIdentity        json.RawMessage `json:"userIdentity"`
	RequestParameters   json.RawMessage `json:"requestParameters"`
	ResponseElements    json.RawMessage `json:"responseElements"`
	AdditionalEventData json.RawMessage `json:"additionalEventData"`
}

// Parse decodes one SQS message body. It returns a descriptive error for
// malformed input rather than a half-populated event.
func Parse(body []byte) (ParsedEvent, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return ParsedEvent{}, fmt.Errorf("malformed EventBridge envelope: %w", err)
	}
	if len(env.Detail) == 0 {
		return ParsedEvent{}, fmt.Errorf("malformed event: missing detail")
	}
	var detail cloudTrailDetail
	if err := json.Unmarshal(env.Detail, &detail); err != nil {
		return ParsedEvent{}, fmt.Errorf("malformed CloudTrail detail: %w", err)
	}
	if detail.EventName == "" {
		return ParsedEvent{}, fmt.Errorf("malformed event: missing eventName")
	}

	account := env.Account
	region := detail.AWSRegion
	if region == "" {
		region = env.Region
	}
	if account == "" {
		// Fall back to the caller identity's account (present on most
		// CloudTrail records). This is a fallback only; the envelope
		// account is authoritative when present.
		if varr := parseUserIdentity(detail.UserIdentity); varr != nil && varr.AccountID != "" {
			account = varr.AccountID
		}
	}
	if account == "" || region == "" {
		return ParsedEvent{}, fmt.Errorf("malformed event: missing source account or region (event %s)", detail.EventName)
	}

	ids, kind, err := extractResourceIDs(detail)
	if err != nil {
		return ParsedEvent{}, err
	}
	if len(ids) == 0 {
		return ParsedEvent{}, fmt.Errorf("event %s: no resource IDs found in request/response parameters", detail.EventName)
	}

	resources := make([]ResourceRef, 0, len(ids))
	for _, id := range ids {
		resources = append(resources, ResourceRef{Kind: kind, ID: id, Account: account, Region: region})
	}

	parsed := ParsedEvent{
		EventID:         env.ID,
		EventName:       detail.EventName,
		EventSource:     detail.EventSource,
		Account:         account,
		Region:          region,
		Resources:       resources,
		SkipAutoScaling: isAutoScalingLaunch(detail),
	}
	if ui := parseUserIdentity(detail.UserIdentity); ui != nil {
		parsed.CreatedBy = deriveCreatedBy(ui)
	}
	return parsed, nil
}

// extractResourceIDs handles the three supported API calls. RunInstances
// may create many instances; CreateVolume and CreateDBInstance create one
// resource, identified in either requestParameters or responseElements.
func extractResourceIDs(detail cloudTrailDetail) ([]string, ResourceKind, error) {
	switch detail.EventName {
	case "RunInstances":
		// Prefer responseElements.instancesSet.items[].instanceId; fall
		// back to requestParameters.instancesSet.items[].instanceId.
		if ids := instanceIDs(detail.ResponseElements); len(ids) > 0 {
			return ids, KindInstance, nil
		}
		if ids := instanceIDs(detail.RequestParameters); len(ids) > 0 {
			return ids, KindInstance, nil
		}
		return nil, "", fmt.Errorf("RunInstances: no instance IDs in request or response parameters")
	case "CreateVolume":
		if id := firstStringField(detail.ResponseElements, "volumeId"); id != "" {
			return []string{id}, KindVolume, nil
		}
		if id := firstStringField(detail.RequestParameters, "volumeId"); id != "" {
			return []string{id}, KindVolume, nil
		}
		return nil, "", fmt.Errorf("CreateVolume: no volumeId in request or response parameters")
	case "CreateDBInstance":
		// The field is spelled dBInstanceIdentifier in CloudTrail output.
		if id := firstStringField(detail.ResponseElements, "dBInstanceIdentifier"); id != "" {
			return []string{id}, KindDBInstance, nil
		}
		if id := firstStringField(detail.RequestParameters, "dBInstanceIdentifier"); id != "" {
			return []string{id}, KindDBInstance, nil
		}
		return nil, "", fmt.Errorf("CreateDBInstance: no dBInstanceIdentifier in request or response parameters")
	default:
		return nil, "", fmt.Errorf("unsupported eventName %q", detail.EventName)
	}
}

func instanceIDs(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var v struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	var ids []string
	for _, item := range v.InstancesSet.Items {
		if item.InstanceID != "" {
			ids = append(ids, item.InstanceID)
		}
	}
	return ids
}

// firstStringField extracts a top-level string field, tolerating the
// "value" wrapper CloudTrail sometimes uses and case differences.
func firstStringField(raw json.RawMessage, field string) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for key, val := range m {
		if !strings.EqualFold(key, field) {
			continue
		}
		var s string
		if err := json.Unmarshal(val, &s); err == nil {
			return s
		}
		var wrapped struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(val, &wrapped); err == nil {
			return wrapped.Value
		}
	}
	return ""
}

type userIdentity struct {
	Type        string `json:"type"`
	AccountID   string `json:"accountId"`
	ARN         string `json:"arn"`
	UserName    string `json:"userName"`
	PrincipalID string `json:"principalId"`
	InvokedBy   string `json:"invokedBy"`
	// sessionContext is present on newer CloudTrail records.
	SessionContext json.RawMessage `json:"sessionContext"`
}

func parseUserIdentity(raw json.RawMessage) *userIdentity {
	if len(raw) == 0 {
		return nil
	}
	var ui userIdentity
	if err := json.Unmarshal(raw, &ui); err != nil {
		return nil
	}
	return &ui
}

// deriveCreatedBy maps a caller identity to a stable, human-readable
// createdby value. Assumed roles resolve to the role name (not the
// per-session principal), IAM users to their user name, and everything
// else to the ARN or type. Empty when the identity is unusable.
func deriveCreatedBy(ui *userIdentity) string {
	if ui == nil {
		return ""
	}
	if ui.ARN != "" {
		if idx := strings.Index(ui.ARN, ":assumed-role/"); idx >= 0 {
			rest := ui.ARN[idx+len(":assumed-role/"):]
			if slash := strings.Index(rest, "/"); slash >= 0 {
				return rest[:slash]
			}
			return rest
		}
	}
	if ui.Type == "IAMUser" && ui.UserName != "" {
		return ui.UserName
	}
	if ui.Type == "AssumedRole" {
		// principalId looks like "123456789012:role-name" or
		// "123456789012:role-name:session".
		if idx := strings.Index(ui.PrincipalID, ":"); idx >= 0 {
			rest := ui.PrincipalID[idx+1:]
			if slash := strings.Index(rest, ":"); slash >= 0 {
				return rest[:slash]
			}
			return rest
		}
	}
	if ui.ARN != "" {
		return ui.ARN
	}
	if ui.UserName != "" {
		return ui.UserName
	}
	return ui.Type
}

// isAutoScalingLaunch detects RunInstances calls made on behalf of an
// Auto Scaling group. Those instances inherit tags from the launch
// template / ASG, and tagging them here would fight the ASG.
func isAutoScalingLaunch(detail cloudTrailDetail) bool {
	if ui := parseUserIdentity(detail.UserIdentity); ui != nil {
		if ui.InvokedBy == "autoscaling.amazonaws.com" {
			return true
		}
		if ui.Type == "AWSService" && strings.Contains(ui.ARN, "autoscaling") {
			return true
		}
	}
	return false
}
