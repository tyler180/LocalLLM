// Package event parses EventBridge-wrapped CloudTrail API-call events that
// were delivered to SQS. It is intentionally SDK-free so it can be unit
// tested offline.
package event

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Event is a normalized, SDK-free view of a CloudTrail management event.
type Event struct {
	EventID     string
	EventName   string
	EventSource string // e.g. "ec2.amazonaws.com"
	AccountID   string
	Region      string

	// Caller information, derived from userIdentity.
	CallerType    string // "AssumedRole", "IAMUser", "Root", "AWSService", ...
	CallerARN     string
	CallerAccount string
	SessionIssuer string // assumed-role session ARN when present
	CallerName    string // normalized caller name used in createdby

	RawTags []Tag

	ResourceType string // "instance", "volume", "db"
	ResourceIDs  []string
}

// Tag is a key/value pair as it appears in the event request.
type Tag struct {
	Key   string
	Value string
}

type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Detail     json.RawMessage `json:"detail"`
}

type cloudTrailEvent struct {
	EventVersion      string       `json:"eventVersion"`
	EventID           string       `json:"eventID"`
	EventName         string       `json:"eventName"`
	EventSource       string       `json:"eventSource"`
	AWSRegion         string       `json:"awsRegion"`
	UserIdentity      userIdentity `json:"userIdentity"`
	RequestParameters mapjson      `json:"requestParameters"`
	ResponseElements  mapjson      `json:"responseElements"`
}

type mapjson map[string]any

type userIdentity struct {
	Type          string        `json:"type"`
	ARN           string        `json:"arn"`
	AccountID     string        `json:"accountId"`
	AccessKeyID   string        `json:"accessKeyId"`
	SessionIssuer sessionIssuer `json:"sessionIssuer"`
	PrincipalID   string        `json:"principalId"`
}

type sessionIssuer struct {
	Type        string `json:"type"`
	ARN         string `json:"arn"`
	AccountID   string `json:"accountId"`
	PrincipalID string `json:"principalId"`
}

// Parse accepts either an EventBridge envelope
// ({"detail-type": ..., "detail": {<cloudtrail event>}}) or a raw CloudTrail
// event JSON body. It returns an error for malformed input.
func Parse(body []byte) (*Event, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("event: malformed JSON: %w", err)
	}

	detailBytes := env.Detail
	if len(detailBytes) == 0 || !json.Valid(detailBytes) {
		// Not an EventBridge envelope: treat the whole body as CloudTrail.
		detailBytes = body
	}

	var ct cloudTrailEvent
	if err := json.Unmarshal(detailBytes, &ct); err != nil {
		return nil, fmt.Errorf("event: malformed cloudtrail detail: %w", err)
	}
	if ct.EventName == "" {
		return nil, fmt.Errorf("event: missing eventName (id=%q)", env.ID)
	}

	ev := &Event{
		EventID:     firstNonEmpty(ct.EventID, env.ID),
		EventName:   ct.EventName,
		EventSource: ct.EventSource,
		Region:      ct.AWSRegion,
	}

	// Caller resolution, including assumed roles.
	ui := ct.UserIdentity
	switch {
	case strings.EqualFold(ui.Type, "AssumedRole") && ui.SessionIssuer.ARN != "":
		ev.CallerType = "AssumedRole"
		ev.CallerARN = ui.ARN
		ev.SessionIssuer = ui.SessionIssuer.ARN
		ev.CallerAccount = firstNonEmpty(ui.SessionIssuer.AccountID, ui.AccountID)
		// Prefer the STS assumed-role ARN (arn:aws:sts::...:assumed-role/Role/Session);
		// fall back to the IAM role ARN from sessionIssuer.
		ev.CallerName = normalizeAssumedRole(ui.ARN)
		if !strings.Contains(ev.CallerName, "/") || ev.CallerName == "assumed-role/unknown" {
			ev.CallerName = normalizeAssumedRole(ui.SessionIssuer.ARN)
		}
	case strings.EqualFold(ui.Type, "IAMUser"):
		ev.CallerType = "IAMUser"
		ev.CallerARN = ui.ARN
		ev.CallerAccount = ui.AccountID
		ev.CallerName = "user/" + lastSegment(ui.ARN)
	case strings.EqualFold(ui.Type, "Root"):
		ev.CallerType = "Root"
		ev.CallerARN = ui.ARN
		ev.CallerAccount = ui.AccountID
		ev.CallerName = "root-account"
	default:
		// AWSService or unknown: no principal ARN of the usual shape.
		ev.CallerType = ui.Type
		ev.CallerARN = ui.ARN
		ev.CallerAccount = ui.AccountID
	}
	if ev.CallerName == "" && ev.CallerARN != "" {
		ev.CallerName = "principal/" + lastSegment(ev.CallerARN)
	}

	ev.AccountID = firstNonEmpty(ct.UserIdentity.AccountID, ct.UserIdentity.SessionIssuer.AccountID)

	// Requested tags + resource ids from request/response parameters.
	rp := map[string]any(ct.RequestParameters)
	rsp := map[string]any(ct.ResponseElements)
	ev.RawTags = extractTags(rp)
	ev.ResourceType, ev.ResourceIDs = extractResources(ct.EventName, rp, rsp)
	return ev, nil
}

// normalizeAssumedRole turns
// arn:aws:sts::123456789012:assumed-role/TagWriter/abc123 into
// "assumed-role/TagWriter". The session portion is intentionally dropped so
// createdby is stable across role re-assumption. IAM role ARNs
// (arn:aws:iam::123:role/TagWriter) yield "assumed-role/TagWriter" too.
func normalizeAssumedRole(arn string) string {
	// arn:partition:service:region:account:resource
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return "assumed-role/unknown"
	}
	segments := strings.Split(parts[5], "/")
	switch {
	case len(segments) >= 2 && segments[0] == "assumed-role":
		return "assumed-role/" + segments[1]
	case len(segments) >= 2 && segments[0] == "role":
		return "assumed-role/" + segments[1]
	default:
		return "assumed-role/" + strings.Join(segments, "/")
	}
}

func lastSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	if i := strings.LastIndex(s, ":"); i >= 0 {
		return s[i+1:]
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

func mapAny(m mapjson) map[string]any {
	if m == nil {
		return nil
	}
	return map[string]any(m)
}

// extractTags pulls tags from requestParameters. EC2 uses tagSpecifications,
// RDS uses a flat tags member. Duplicate keys are resolved first-wins and the
// caller (pipeline) logs a warning when duplicates are detected via
// DuplicateTagKeys.
func extractTags(rp map[string]any) []Tag {
	var out []Tag
	if specs, ok := rp["tagSpecifications"].([]any); ok {
		for _, s := range specs {
			sm, ok := s.(map[string]any)
			if !ok {
				continue
			}
			// CloudTrail serializes this member as lowercase "tags".
			out = append(out, tagList(sm["tags"])...)
			out = append(out, tagList(sm["Tags"])...)
		}
	}
	out = append(out, tagList(rp["tags"])...)
	return out
}

func tagList(v any) []Tag {
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []Tag
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		k, _ := m["Key"].(string)
		val, _ := m["Value"].(string)
		if k == "" {
			continue
		}
		out = append(out, Tag{Key: k, Value: val})
	}
	return out
}

// DuplicateTagKeys reports keys that appear more than once in a tag list.
func DuplicateTagKeys(tags []Tag) []string {
	seen := map[string]bool{}
	var dups []string
	for _, t := range tags {
		if seen[t.Key] {
			if !contains(dups, t.Key) {
				dups = append(dups, t.Key)
			}
			continue
		}
		seen[t.Key] = true
	}
	return dups
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// extractResources maps the supported API calls to their created resource ids.
func extractResources(eventName string, rp, rsp map[string]any) (string, []string) {
	switch eventName {
	case "RunInstances":
		ids := []string{}
		if items, ok := pathGet(rsp, "instancesSet", "items").([]any); ok {
			for _, it := range items {
				m, _ := it.(map[string]any)
				if id, _ := m["instanceId"].(string); id != "" {
					ids = append(ids, id)
				}
			}
		}
		return "instance", ids
	case "CreateVolume":
		if id, _ := rsp["volumeId"].(string); id != "" {
			return "volume", []string{id}
		}
		return "volume", nil
	case "CreateDBInstance":
		db := pathGetMap(rsp, "dBInstance")
		if id, _ := db["dBInstanceArn"].(string); id != "" {
			return "db", []string{id}
		}
		if id, _ := db["dBInstanceIdentifier"].(string); id != "" {
			return "db", []string{id}
		}
		return "db", nil
	default:
		return "", nil
	}
}

func pathGet(m map[string]any, keys ...string) any {
	cur := any(m)
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

func pathGetMap(m map[string]any, key string) map[string]any {
	mm, _ := pathGet(m, key).(map[string]any)
	return mm
}
