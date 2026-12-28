// Package events parses the EventBridge envelope that carries a CloudTrail
// API event, and extracts the resource identifiers, source account/region,
// and caller identity from it.
//
// Input shape (EventBridge -> SQS, SQS body is this JSON as a string):
//
//	{"version":"0","id":"<eventbridge-id>","source":"aws.ec2",
//	 "detail-type":"AWS API Call via CloudTrail","detail":{...CloudTrail...}}
//
// CloudTrail detail fields used: eventSource, eventName, awsRegion,
// userIdentity, requestParameters, responseElements, errorCode.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Kind identifies which AWS service / API created the resource.
type Kind string

const (
	KindEC2Instance Kind = "ec2-instance"
	KindEBSVolume   Kind = "ebs-volume"
	KindRDSInstance Kind = "rds-instance"
	KindUnknown     Kind = "unknown"
)

// ParsedEvent is the normalized view of one CloudTrail event.
type ParsedEvent struct {
	// ID is the EventBridge event id, used for duplicate detection.
	ID string
	// EventSource / EventName as recorded by CloudTrail, e.g. "ec2.amazonaws.com" / "RunInstances".
	EventSource string
	EventName   string
	// SourceAccount and Region are resolved from the CloudTrail detail.
	SourceAccount string
	Region        string
	// Caller is the derived "createdby" value (see DeriveCreatedBy).
	Caller string
	// UserIdentityARN is the raw caller ARN, kept for logging.
	UserIdentityARN string
	// Failed is true when CloudTrail recorded an errorCode for the API call
	// (the resource was not created). Such events are skipped terminally.
	Failed bool
	// ResourceIDs are the created resource identifiers, in event order,
	// de-duplicated. For EC2 these are instance IDs; for EBS, volume IDs;
	// for RDS, DB instance identifiers (resolved to ARNs later).
	ResourceIDs []string
}

// ErrMalformed marks messages that cannot be parsed or lack the fields
// required to act. The processor treats these as batch-item failures so
// they eventually land in the DLQ instead of being silently dropped.
var ErrMalformed = errors.New("malformed event")

// Parse decodes an SQS message body into a ParsedEvent.
//
// Response elements are preferred for IDs because a successful API call
// records the authoritative created IDs there; request parameters are the
// fallback (e.g. when a test fixture or an older event only carries the
// request). RunInstances may create several instances, so all of them are
// returned.
func Parse(body string) (*ParsedEvent, error) {
	var envelope struct {
		ID     string          `json:"id"`
		Source string          `json:"source"`
		Detail json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		return nil, fmt.Errorf("%w: invalid JSON: %v", ErrMalformed, err)
	}
	if len(envelope.Detail) == 0 {
		return nil, fmt.Errorf("%w: missing detail", ErrMalformed)
	}
	var detail map[string]any
	if err := json.Unmarshal(envelope.Detail, &detail); err != nil {
		return nil, fmt.Errorf("%w: invalid detail JSON: %v", ErrMalformed, err)
	}

	pe := &ParsedEvent{ID: envelope.ID}
	pe.EventSource, _ = detail["eventSource"].(string)
	pe.EventName, _ = detail["eventName"].(string)
	pe.Region, _ = detail["awsRegion"].(string)
	if _, ok := detail["errorCode"]; ok && detail["errorCode"] != nil {
		pe.Failed = true
	}

	ui, _ := detail["userIdentity"].(map[string]any)
	if ui != nil {
		pe.UserIdentityARN, _ = ui["arn"].(string)
		pe.Caller = DeriveCreatedBy(ui)
		if acct, _ := ui["accountId"].(string); acct != "" {
			pe.SourceAccount = acct
		}
	}
	// Some CloudTrail events carry the account at the detail level.
	if pe.SourceAccount == "" {
		if acct, _ := detail["recipientAccountId"].(string); acct != "" {
			pe.SourceAccount = acct
		}
	}
	if pe.SourceAccount == "" && pe.UserIdentityARN != "" {
		// arn:aws:sts::<acct>:assumed-role/... or arn:aws:iam::<acct>:user/...
		parts := strings.Split(pe.UserIdentityARN, ":")
		if len(parts) >= 5 && len(parts[4]) == 12 {
			pe.SourceAccount = parts[4]
		}
	}

	req, _ := detail["requestParameters"].(map[string]any)
	resp, _ := detail["responseElements"].(map[string]any)

	kind := KindOf(pe.EventSource, pe.EventName)
	switch kind {
	case KindEC2Instance:
		ids := instanceIDs(resp)
		if len(ids) == 0 {
			ids = instanceIDs(req)
		}
		pe.ResourceIDs = dedupe(ids)
	case KindEBSVolume:
		if id, ok := stringField(resp, "volumeId"); ok {
			pe.ResourceIDs = []string{id}
		} else if id, ok := stringField(req, "volumeId"); ok {
			pe.ResourceIDs = []string{id}
		}
	case KindRDSInstance:
		if id, ok := stringField(resp, "dbInstanceIdentifier"); ok {
			pe.ResourceIDs = []string{id}
		} else if id, ok := stringField(req, "dbInstanceIdentifier"); ok {
			pe.ResourceIDs = []string{id}
		}
	}

	if pe.EventSource == "" || pe.EventName == "" {
		return nil, fmt.Errorf("%w: missing eventSource/eventName", ErrMalformed)
	}
	if pe.SourceAccount == "" {
		return nil, fmt.Errorf("%w: cannot resolve source account", ErrMalformed)
	}
	if pe.Region == "" {
		return nil, fmt.Errorf("%w: missing awsRegion", ErrMalformed)
	}
	// A supported event that created nothing usable (e.g. a failed call
	// whose responseElements are absent) is not malformed; the processor
	// skips it when Failed is set or when ResourceIDs is empty.
	return pe, nil
}

// KindOf maps a CloudTrail (eventSource, eventName) pair to a Kind.
func KindOf(eventSource, eventName string) Kind {
	switch {
	case eventSource == "ec2.amazonaws.com" && eventName == "RunInstances":
		return KindEC2Instance
	case eventSource == "ec2.amazonaws.com" && eventName == "CreateVolume":
		return KindEBSVolume
	case eventSource == "rds.amazonaws.com" && eventName == "CreateDBInstance":
		return KindRDSInstance
	default:
		return KindUnknown
	}
}

// DeriveCreatedBy derives the "createdby" tag value from a CloudTrail
// userIdentity object. Assumed roles use the role name (the segment after
// "assumed-role/"), IAM users use the user name, and everything else falls
// back to the caller ARN, then principalId, then the account ID.
func DeriveCreatedBy(userIdentity map[string]any) string {
	if userIdentity == nil {
		return ""
	}
	typ, _ := userIdentity["type"].(string)
	arn, _ := userIdentity["arn"].(string)
	switch typ {
	case "AssumedRole":
		// arn:aws:sts::<acct>:assumed-role/<RoleName>/<SessionName>
		if i := strings.Index(arn, ":assumed-role/"); i >= 0 {
			rest := arn[i+len(":assumed-role/"):]
			if j := strings.Index(rest, "/"); j >= 0 {
				rest = rest[:j]
			}
			if rest != "" {
				return rest
			}
		}
		// Fallback: principalId is "<acct>:<RoleName>" for assumed roles.
		if p, _ := userIdentity["principalId"].(string); p != "" {
			if j := strings.LastIndex(p, ":"); j >= 0 && j+1 < len(p) {
				return p[j+1:]
			}
			return p
		}
	case "IAMUser":
		if name, _ := userIdentity["userName"].(string); name != "" {
			return name
		}
		if arn != "" {
			return arn
		}
	}
	if arn != "" {
		return arn
	}
	if p, _ := userIdentity["principalId"].(string); p != "" {
		return p
	}
	if acct, _ := userIdentity["accountId"].(string); acct != "" {
		return acct
	}
	return ""
}

func instanceIDs(container map[string]any) []string {
	if container == nil {
		return nil
	}
	set, _ := container["instancesSet"].(map[string]any)
	if set == nil {
		return nil
	}
	items, _ := set["items"].([]any)
	var ids []string
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			if id, ok := m["instanceId"].(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func stringField(container map[string]any, key string) (string, bool) {
	if container == nil {
		return "", false
	}
	if v, ok := container[key].(string); ok && v != "" {
		return v, true
	}
	return "", false
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
