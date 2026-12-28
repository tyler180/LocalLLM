// Package events parses CloudTrail API events as delivered by EventBridge
// (and therefore by SQS) and normalises them into the small set of facts
// the tagging processor needs. It has no AWS dependency: all input is JSON
// already in hand, so it is fully unit-testable offline.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ResourceType identifies the kind of resource a CloudTrail event created.
type ResourceType string

const (
	ResourceEC2Instance ResourceType = "ec2-instance"
	ResourceEBSVolume   ResourceType = "ebs-volume"
	ResourceRDSInstance ResourceType = "rds-instance"
)

// Event is a normalised, validated view of one EventBridge-wrapped
// CloudTrail event.
type Event struct {
	ID              string // EventBridge envelope id (dedup key), or CloudTrail eventID fallback
	EventName       string
	EventSource     string // e.g. "ec2.amazonaws.com"
	AccountID       string // source (recipient) account
	Region          string
	ResourceType    ResourceType
	ResourceIDs     []string // one or more; RunInstances yields several
	CreatedBy       string   // derived from userIdentity (see DeriveCreatedBy)
	CallerAccount   string   // account that made the API call, when known
	RawUserIdentity json.RawMessage
}

// envelope mirrors the EventBridge event shape. Detail is kept raw so the
// CloudTrail-specific extraction can be done explicitly and tested.
type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Region     string          `json:"region"`
	Time       string          `json:"time"`
	Detail     json.RawMessage `json:"detail"`
}

// cloudTrailDetail mirrors the CloudTrail record inside detail.
type cloudTrailDetail struct {
	EventVersion        string          `json:"eventVersion"`
	EventTime           string          `json:"eventTime"`
	EventSource         string          `json:"eventSource"`
	EventName           string          `json:"eventName"`
	AWSRegion           string          `json:"awsRegion"`
	ErrorCode           string          `json:"errorCode"`
	UserIdentity        json.RawMessage `json:"userIdentity"`
	RequestParameters   json.RawMessage `json:"requestParameters"`
	ResponseElements    json.RawMessage `json:"responseElements"`
	RecipientAccountID  string          `json:"recipientAccountId"`
	EventID             string          `json:"eventID"`
	ReadOnly            bool            `json:"readOnly"`
	Resources           json.RawMessage `json:"resources"`
	AdditionalEventData json.RawMessage `json:"additionalEventData"`
	ServiceEventDetails json.RawMessage `json:"serviceEventDetails"`
}

// ErrMalformed is returned when a message cannot be understood as a
// supported CloudTrail event. Callers must treat it as a per-record
// (BatchItemFailures) failure, not a batch failure, so the record is
// redriven and eventually lands in the DLQ for inspection.
var ErrMalformed = errors.New("malformed event")

func malformedf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, args...))
}

// Parse decodes one SQS message body (an EventBridge event as JSON) into an
// Event. Only RunInstances, CreateVolume and CreateDBInstance are accepted;
// anything else is malformed for this pipeline's purposes.
func Parse(body string) (*Event, error) {
	if strings.TrimSpace(body) == "" {
		return nil, malformedf("empty message body")
	}
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, malformedf("invalid JSON: %v", err)
	}
	if len(env.Detail) == 0 {
		return nil, malformedf("missing detail")
	}
	var d cloudTrailDetail
	if err := json.Unmarshal(env.Detail, &d); err != nil {
		return nil, malformedf("invalid detail JSON: %v", err)
	}
	if d.EventName == "" {
		return nil, malformedf("missing detail.eventName")
	}
	if d.ErrorCode != "" {
		// The API call itself failed; the resource was not created.
		// Treat as malformed for this pipeline (nothing to tag) and let
		// it go to the DLQ rather than silently dropping it.
		return nil, malformedf("event has errorCode %q", d.ErrorCode)
	}

	account := firstNonEmpty(d.RecipientAccountID, env.Account)
	region := firstNonEmpty(d.AWSRegion, env.Region)
	if account == "" {
		return nil, malformedf("missing source account")
	}
	if region == "" {
		return nil, malformedf("missing region")
	}

	ev := &Event{
		ID:              firstNonEmpty(env.ID, d.EventID),
		EventName:       d.EventName,
		EventSource:     d.EventSource,
		AccountID:       account,
		Region:          region,
		RawUserIdentity: d.UserIdentity,
	}

	ids, rtype, err := extractResourceIDs(d.EventName, d.EventSource, d.RequestParameters, d.ResponseElements)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, malformedf("event %s: no resource identifiers", d.EventName)
	}
	ev.ResourceType = rtype
	ev.ResourceIDs = ids

	createdBy, callerAccount, err := DeriveCreatedBy(d.UserIdentity)
	if err != nil {
		return nil, malformedf("cannot derive createdby: %v", err)
	}
	ev.CreatedBy = createdBy
	ev.CallerAccount = callerAccount
	return ev, nil
}

// extractResourceIDs pulls identifiers from requestParameters first and
// falls back to responseElements. CloudTrail populates both for the
// supported calls, but which is populated can vary by API version, so both
// are consulted.
func extractResourceIDs(eventName, eventSource string, request, response json.RawMessage) ([]string, ResourceType, error) {
	switch eventName {
	case "RunInstances":
		ids := instanceIDs(request)
		if len(ids) == 0 {
			ids = instanceIDs(response)
		}
		if len(ids) == 0 {
			// Some deliveries only carry the first instance in resources[].
			// That is still a usable, if incomplete, signal; prefer it to
			// dropping the event. Note it in the caller's log via IDs.
			return nil, "", malformedf("RunInstances: no instance identifiers in request or response")
		}
		return ids, ResourceEC2Instance, nil
	case "CreateVolume":
		if id := stringField(request, "volumeId"); id != "" {
			return []string{id}, ResourceEBSVolume, nil
		}
		if id := stringField(response, "volumeId"); id != "" {
			return []string{id}, ResourceEBSVolume, nil
		}
		return nil, "", malformedf("CreateVolume: no volumeId")
	case "CreateDBInstance":
		if id := stringField(request, "dbInstanceIdentifier"); id != "" {
			return []string{id}, ResourceRDSInstance, nil
		}
		if id := stringField(response, "dbInstanceIdentifier"); id != "" {
			return []string{id}, ResourceRDSInstance, nil
		}
		return nil, "", malformedf("CreateDBInstance: no dbInstanceIdentifier")
	default:
		return nil, "", malformedf("unsupported eventName %q (source %q)", eventName, eventSource)
	}
}

// instanceIDs reads instancesSet.items[].instanceId from either a request
// or response payload.
func instanceIDs(payload json.RawMessage) []string {
	if len(payload) == 0 {
		return nil
	}
	var v struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(payload, &v); err != nil {
		return nil
	}
	var ids []string
	for _, it := range v.InstancesSet.Items {
		if it.InstanceID != "" {
			ids = append(ids, it.InstanceID)
		}
	}
	return ids
}

func stringField(payload json.RawMessage, key string) string {
	if len(payload) == 0 {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return ""
	}
	raw, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// userIdentity mirrors the CloudTrail userIdentity object. Fields vary by
// caller type (AWSAccount, AssumedRole, IAMUser, AWSService, ...).
type userIdentity struct {
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	ARN            string `json:"arn"`
	AccountID      string `json:"accountId"`
	AccessKeyID    string `json:"accessKeyId"`
	SessionContext *struct {
		SessionIssuer struct {
			Type        string `json:"type"`
			PrincipalID string `json:"principalId"`
			AccountID   string `json:"accountId"`
			ARN         string `json:"arn"`
		} `json:"sessionIssuer"`
		Attributes struct {
			CreationDate string `json:"creationDate"`
		} `json:"attributes"`
	} `json:"sessionContext"`
}

// DeriveCreatedBy extracts a stable, human-meaningful createdby value.
//
//   - AssumedRole: the sessionIssuer role ARN is preferred (e.g.
//     arn:aws:iam::123456789012:role/deploy-role). That identifies the
//     identity that assumed the role, which is what operators audit.
//     Fall back to userIdentity.arn, then principalId, then accountId.
//   - Other types: userIdentity.arn when present, else principalId,
//     else accountId.
//   - Missing/empty userIdentity: error (createdby is required).
func DeriveCreatedBy(raw json.RawMessage) (createdBy, callerAccount string, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", "", fmt.Errorf("missing userIdentity")
	}
	var ui userIdentity
	if err := json.Unmarshal(raw, &ui); err != nil {
		return "", "", fmt.Errorf("invalid userIdentity: %w", err)
	}
	callerAccount = ui.AccountID
	if ui.SessionContext != nil {
		callerAccount = firstNonEmpty(ui.SessionContext.SessionIssuer.AccountID, callerAccount)
	}

	switch ui.Type {
	case "AssumedRole":
		if ui.SessionContext != nil && ui.SessionContext.SessionIssuer.ARN != "" {
			return ui.SessionContext.SessionIssuer.ARN, callerAccount, nil
		}
		if ui.ARN != "" {
			return ui.ARN, callerAccount, nil
		}
		if ui.PrincipalID != "" {
			return ui.PrincipalID, callerAccount, nil
		}
		if ui.AccountID != "" {
			return ui.AccountID, callerAccount, nil
		}
		return "", "", fmt.Errorf("assumed role without arn/principalId/accountId")
	case "AWSAccount":
		if ui.AccountID != "" {
			return ui.AccountID, callerAccount, nil
		}
		if ui.ARN != "" {
			return ui.ARN, callerAccount, nil
		}
		return "", "", fmt.Errorf("AWSAccount without accountId")
	default:
		// IAMUser, AWSService, federated users, etc.
		if ui.ARN != "" {
			return ui.ARN, callerAccount, nil
		}
		if ui.PrincipalID != "" {
			return ui.PrincipalID, callerAccount, nil
		}
		if ui.AccountID != "" {
			return ui.AccountID, callerAccount, nil
		}
		return "", "", fmt.Errorf("userIdentity type %q without arn/principalId/accountId", ui.Type)
	}
}
