// Package events unwraps SQS -> EventBridge -> CloudTrail payloads and
// extracts the facts needed to tag resources. It performs no I/O and
// makes no AWS calls.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrMalformed is returned for messages that cannot be interpreted. Such
// messages are permanent failures: retrying them can never succeed.
var ErrMalformed = errors.New("malformed message")

// ResourceType identifies the kind of resource an event created.
type ResourceType string

const (
	ResourceEC2Instance ResourceType = "ec2-instance"
	ResourceEBSVolume   ResourceType = "ebs-volume"
	ResourceRDSInstance ResourceType = "rds-instance"
)

// Target is one resource created by a single API call.
type Target struct {
	Type ResourceType
	ID   string
}

// ParsedEvent is the normalized view of one CloudTrail event.
type ParsedEvent struct {
	EventID        string
	EventName      string
	Source         string // e.g. "aws.ec2"
	AccountID      string
	Region         string
	EventTime      string
	ErrorCode      string
	UserIdentity   map[string]any
	RequestParams  map[string]any
	ResponseElems  map[string]any
	Targets        []Target
	AutoScaling    bool
	CallerIdentity string // derived createdby value, "" if not derivable
}

// SQSMessage is the subset of an SQS record used here.
type SQSMessage struct {
	MessageID string
	ReceiptID string
	Body      string
}

// Parse unwraps one SQS body. The body may be an EventBridge envelope
// (with a "detail" object) or a bare CloudTrail event.
func Parse(body string) (*ParsedEvent, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, fmt.Errorf("%w: empty body", ErrMalformed)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		return nil, fmt.Errorf("%w: invalid JSON: %v", ErrMalformed, err)
	}

	var detail map[string]any
	account := ""
	region := ""
	eventID := ""

	if d, ok := envelope["detail"].(map[string]any); ok {
		detail = d
	} else if _, has := envelope["eventName"]; has {
		// Bare CloudTrail event.
		detail = envelope
	} else {
		return nil, fmt.Errorf("%w: no detail or eventName", ErrMalformed)
	}
	if v, ok := envelope["account"].(string); ok {
		account = v
	}
	if v, ok := envelope["region"].(string); ok {
		region = v
	}
	if v, ok := envelope["id"].(string); ok {
		eventID = v
	}

	eventName, _ := detail["eventName"].(string)
	if eventName == "" {
		return nil, fmt.Errorf("%w: missing eventName", ErrMalformed)
	}
	if account == "" {
		if ui, ok := detail["userIdentity"].(map[string]any); ok {
			if a, ok := ui["accountId"].(string); ok {
				account = a
			}
		}
	}
	if !accountIDRe.MatchString(account) {
		return nil, fmt.Errorf("%w: missing or invalid source account %q", ErrMalformed, account)
	}
	if region == "" {
		region, _ = detail["awsRegion"].(string)
	}
	if region == "" {
		return nil, fmt.Errorf("%w: missing region", ErrMalformed)
	}
	if eventID == "" {
		eventID, _ = detail["eventID"].(string)
	}
	if eventID == "" {
		// Without an event ID we cannot deduplicate reliably; treat the
		// message as malformed rather than risking repeated work.
		return nil, fmt.Errorf("%w: missing event id", ErrMalformed)
	}

	pe := &ParsedEvent{
		EventID:       eventID,
		EventName:     eventName,
		AccountID:     account,
		Region:        region,
		EventTime:     stringValue(detail["eventTime"]),
		ErrorCode:     stringValue(detail["errorCode"]),
		Source:        stringValue(detail["eventSource"]),
		UserIdentity:  asMap(detail["userIdentity"]),
		RequestParams: asMap(detail["requestParameters"]),
		ResponseElems: asMap(detail["responseElements"]),
	}
	pe.CallerIdentity = DeriveCallerIdentity(pe.UserIdentity)
	pe.AutoScaling = isAutoScaling(pe.UserIdentity, pe.RequestParams)

	targets, err := extractTargets(eventName, pe.RequestParams, pe.ResponseElems)
	if err != nil {
		return nil, err
	}
	pe.Targets = targets
	return pe, nil
}

var accountIDRe = regexp.MustCompile(`^\d{12}$`)

// extractTargets pulls created resource IDs from responseElements,
// falling back to requestParameters only where the request carries an
// identifier (RDS). RunInstances IDs only exist in the response.
func extractTargets(eventName string, req, resp map[string]any) ([]Target, error) {
	switch eventName {
	case "RunInstances":
		items := dig(resp, "instancesSet", "items")
		arr, ok := items.([]any)
		if !ok || len(arr) == 0 {
			return nil, fmt.Errorf("%w: RunInstances without instancesSet.items", ErrMalformed)
		}
		var out []Target
		for _, it := range arr {
			id := stringValue(asMap(it)["instanceId"])
			if id == "" {
				return nil, fmt.Errorf("%w: RunInstances item without instanceId", ErrMalformed)
			}
			out = append(out, Target{Type: ResourceEC2Instance, ID: id})
		}
		return out, nil
	case "CreateVolume":
		for _, candidate := range []any{
			resp["volumeId"],
			dig(resp, "volume", "volumeId"),
			dig(resp, "volume", "id"),
			dig(resp, "volume", "volumeID"),
			dig(req, "volumeId"),
		} {
			if id := stringValue(candidate); id != "" {
				return []Target{{Type: ResourceEBSVolume, ID: id}}, nil
			}
		}
		return nil, fmt.Errorf("%w: CreateVolume without volumeId", ErrMalformed)
	case "CreateDBInstance":
		for _, candidate := range []any{
			resp["dbInstanceIdentifier"],
			dig(resp, "dbInstance", "dbInstanceIdentifier"),
			dig(req, "dbInstanceIdentifier"),
		} {
			if id := stringValue(candidate); id != "" {
				return []Target{{Type: ResourceRDSInstance, ID: id}}, nil
			}
		}
		return nil, fmt.Errorf("%w: CreateDBInstance without dbInstanceIdentifier", ErrMalformed)
	default:
		return nil, fmt.Errorf("%w: unsupported eventName %q", ErrMalformed, eventName)
	}
}

// DeriveCallerIdentity builds the createdby value from CloudTrail's
// userIdentity. Assumed roles keep the role and session so the exact
// caller can be reconstructed; plain IAM users keep their user name.
func DeriveCallerIdentity(ui map[string]any) string {
	if len(ui) == 0 {
		return ""
	}
	typ := stringValue(ui["type"])
	switch typ {
	case "IAMUser":
		if n := stringValue(ui["userName"]); n != "" {
			return n
		}
	case "AssumedRole":
		if arn := stringValue(ui["arn"]); arn != "" {
			if idx := strings.Index(arn, ":assumed-role/"); idx >= 0 {
				return "assumed-role/" + strings.TrimPrefix(arn[idx+len(":assumed-role/"):], "")
			}
		}
		if pid := stringValue(ui["principalId"]); pid != "" {
			// principalId looks like "<account>:<role>" or "<account>:<role>/<session>".
			if parts := strings.SplitN(pid, ":", 2); len(parts) == 2 {
				return "assumed-role/" + parts[1]
			}
			return pid
		}
		if sc, ok := ui["sessionContext"].(map[string]any); ok {
			if issuer, ok := sc["sessionIssuer"].(map[string]any); ok {
				if n := stringValue(issuer["userName"]); n != "" {
					return "assumed-role/" + n
				}
			}
		}
	case "AWSService":
		if n := stringValue(ui["serviceName"]); n != "" {
			return "service:" + n
		}
		if arn := stringValue(ui["arn"]); arn != "" {
			return arn
		}
		if n := stringValue(ui["service"]); n != "" {
			return "service:" + n
		}
	case "Root":
		return "root"
	case "Role":
		if arn := stringValue(ui["arn"]); arn != "" {
			return arn
		}
	case "DirectoryService":
		if n := stringValue(ui["userName"]); n != "" {
			return n
		}
	}
	if n := stringValue(ui["userName"]); n != "" {
		return n
	}
	if pid := stringValue(ui["principalId"]); pid != "" {
		return pid
	}
	if arn := stringValue(ui["arn"]); arn != "" {
		return arn
	}
	return ""
}

// isAutoScaling reports whether the call was made by Auto Scaling.
// Such instances are lifecycle-managed and must be skipped.
func isAutoScaling(ui, req map[string]any) bool {
	if stringValue(ui["type"]) == "AWSService" && stringValue(ui["serviceName"]) == "autoscaling" {
		return true
	}
	if arn := stringValue(ui["arn"]); strings.Contains(arn, "autoscaling") {
		return true
	}
	if pid := stringValue(ui["principalId"]); strings.Contains(pid, "autoscaling") {
		return true
	}
	// Some ASG calls embed the service in the user agent / request.
	if ua := stringValue(ui["service"]); ua == "autoscaling" {
		return true
	}
	return false
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func dig(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

func stringValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return ""
	}
}
