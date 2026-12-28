// Package events parses EventBridge/SQS-wrapped CloudTrail API-call events
// for the resource-creation actions this pipeline governs:
// EC2 RunInstances (multi-instance capable), EBS CreateVolume, and
// RDS CreateDBInstance.
package events

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Service identifies the AWS service that produced the event.
type Service string

const (
	ServiceEC2 Service = "ec2"
	ServiceRDS Service = "rds"
)

// Event is the normalized view of one CloudTrail API-call record.
type Event struct {
	EventName string // e.g. "RunInstances"
	AWSRegion string
	EventTime string
	EventID   string

	// SourceAccount is the account that owns the event/rule that delivered
	// this message (from the EventBridge envelope or the record itself).
	SourceAccount string

	// Caller identity, resolved through assumed-role chains when present.
	Caller Caller

	// Resources created by this call. RunInstances yields one entry per
	// instance in the response.
	Resources []Resource

	// Tags supplied inline at creation time (tagSpecifications / tags params).
	CreationTags []Tag

	// AutoScaling indicates the call was made by the Auto Scaling service
	// principal (or carries the autoscaling:CreatedBy tag); such instances
	// are managed elsewhere and must be skipped.
	AutoScaling bool
}

// Caller is the resolved caller identity including assumed-role ancestry.
type Caller struct {
	// Principal is the effective principal: the session ARN for assumed
	// roles (arn:aws:sts::acct:assumed-role/RoleName/SessionName), or the
	// user/role ARN otherwise.
	Principal string
	// PrincipalType is one of: IAMUser, AssumedRole, AWS service, etc.
	PrincipalType string
	// AccountID is the account the caller session belongs to.
	AccountID string
	// AssumedRole is the role name if the caller was an assumed role.
	AssumedRole string
	// SessionName is the session name for assumed-role callers.
	SessionName string
	// InvokedBy is set when an AWS service invoked the caller.
	InvokedBy string
	// CreatedBy is the derived value for the createdby tag: the most
	// specific human/role identity in the chain, formatted as
	// "assumed-role/<role>/<session>" or "<principal-id>".
	CreatedBy string
}

// Resource is one created resource extracted from an event.
type Resource struct {
	ID         string
	ARNAccount string // owning account if known from the event
	Region     string
}

// Tag is a key/value pair.
type Tag struct {
	Key   string
	Value string
}

// envelope matches the EventBridge -> SQS delivery wrapper.
type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Account    string          `json:"account"`
	Detail     json.RawMessage `json:"detail"`
}

// rawRecord is the CloudTrail record shape (eventCategory/api call).
type rawRecord struct {
	EventID       string          `json:"eventID"`
	EventName     string          `json:"eventName"`
	AWSRegion     string          `json:"awsRegion"`
	EventTime     string          `json:"eventTime"`
	SourceIPAddr  string          `json:"sourceIPAddress"`
	RecipientAcct string          `json:"recipientAccountId"`
	UserIdentity  userIdentity    `json:"userIdentity"`
	RequestParams map[string]any  `json:"requestParameters"`
	ResponseElems map[string]any  `json:"responseElements"`
	ErrorCode     string          `json:"errorCode"`
	ReadOnly      json.RawMessage `json:"readOnly"` // boolean or string in the wild
}

// readOnlyBool tolerates both true/false and "true"/"false".
func (r rawRecord) readOnlyBool() bool {
	if len(r.ReadOnly) == 0 {
		return false
	}
	var b bool
	if err := json.Unmarshal(r.ReadOnly, &b); err == nil {
		return b
	}
	var s string
	if err := json.Unmarshal(r.ReadOnly, &s); err == nil {
		return strings.EqualFold(s, "true")
	}
	return false
}

type userIdentity struct {
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	ARN            string `json:"arn"`
	AccountID      string `json:"accountId"`
	AccessKeyID    string `json:"accessKeyId"`
	InvokedBy      string `json:"invokedBy"`
	SessionContext struct {
		SessionIssuer struct {
			Type        string `json:"type"`
			PrincipalID string `json:"principalId"`
			ARN         string `json:"arn"`
			AccountID   string `json:"accountId"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

// Parse decodes a single SQS message body into Events. It tolerates three
// shapes: an EventBridge envelope wrapping one CloudTrail record, a bare
// CloudTrail record, and an EventBridge envelope whose detail contains a
// "requestParameters/responseElements" style record.
func Parse(body string) ([]Event, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return nil, fmt.Errorf("empty message body")
	}

	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return nil, fmt.Errorf("message is not valid JSON: %w", err)
	}

	// Shape 1: EventBridge envelope.
	if _, ok := probe["detail"]; ok {
		var env envelope
		if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
			return nil, fmt.Errorf("invalid EventBridge envelope: %w", err)
		}
		return parseDetail(env.Account, env.Detail)
	}

	// Shape 2: bare CloudTrail record (has eventName at top level).
	if _, ok := probe["eventName"]; ok {
		var rec rawRecord
		if err := json.Unmarshal([]byte(trimmed), &rec); err != nil {
			return nil, fmt.Errorf("invalid CloudTrail record: %w", err)
		}
		ev, err := recordToEvent(rec, "")
		if err != nil {
			return nil, err
		}
		return []Event{ev}, nil
	}

	// Shape 3: wrapper with a "Records" array (CloudTrail -> Lambda style,
	// occasionally re-delivered through EventBridge).
	if _, ok := probe["Records"]; ok {
		var recs struct {
			Records []rawRecord `json:"Records"`
		}
		if err := json.Unmarshal([]byte(trimmed), &recs); err != nil {
			return nil, fmt.Errorf("invalid Records wrapper: %w", err)
		}
		out := make([]Event, 0, len(recs.Records))
		for _, r := range recs.Records {
			ev, err := recordToEvent(r, "")
			if err != nil {
				return nil, err
			}
			out = append(out, ev)
		}
		return out, nil
	}

	return nil, fmt.Errorf("unrecognized message shape: no 'detail', 'eventName', or 'Records' key")
}

func parseDetail(account string, detail json.RawMessage) ([]Event, error) {
	var d map[string]json.RawMessage
	if err := json.Unmarshal(detail, &d); err != nil {
		return nil, fmt.Errorf("invalid event detail: %w", err)
	}

	// Nested CloudTrail array inside detail.
	if raw, ok := d["Records"]; ok {
		var recs struct {
			Records []rawRecord `json:"Records"`
		}
		if err := json.Unmarshal(raw, &recs); err != nil {
			return nil, fmt.Errorf("invalid detail.Records: %w", err)
		}
		out := make([]Event, 0, len(recs.Records))
		for _, r := range recs.Records {
			ev, err := recordToEvent(r, account)
			if err != nil {
				return nil, err
			}
			out = append(out, ev)
		}
		return out, nil
	}

	// Single record fields spread across detail.
	var rec rawRecord
	if err := json.Unmarshal(detail, &rec); err != nil {
		return nil, fmt.Errorf("invalid detail record: %w", err)
	}
	ev, err := recordToEvent(rec, account)
	if err != nil {
		return nil, err
	}
	return []Event{ev}, nil
}

func recordToEvent(rec rawRecord, fallbackAccount string) (Event, error) {
	if rec.ErrorCode != "" {
		return Event{}, fmt.Errorf("failed API call %q (errorCode=%s) produces no resources", rec.EventName, rec.ErrorCode)
	}
	if rec.ReadOnly != nil && rec.readOnlyBool() {
		// Not a creation call.
		return Event{}, fmt.Errorf("readOnly call %q is not a creation event", rec.EventName)
	}

	switch rec.EventName {
	case "RunInstances", "CreateVolume", "CreateDBInstance":
	default:
		return Event{}, fmt.Errorf("unsupported eventName %q", rec.EventName)
	}

	ev := Event{
		EventName:     rec.EventName,
		AWSRegion:     rec.AWSRegion,
		EventTime:     rec.EventTime,
		EventID:       rec.EventID,
		SourceAccount: firstNonEmpty(rec.RecipientAcct, fallbackAccount),
		Caller:        resolveCaller(rec.UserIdentity),
	}

	switch rec.EventName {
	case "RunInstances":
		ev.CreationTags = extractTagSpecifications(rec.RequestParams)
		ev.Resources = extractRunInstancesResources(rec.ResponseElems)
		ev.AutoScaling = detectAutoScaling(rec, ev.CreationTags)
	case "CreateVolume":
		ev.CreationTags = extractTagSet(rec.RequestParams)
		ev.Resources = extractCreateVolumeResources(rec.ResponseElems)
	case "CreateDBInstance":
		ev.CreationTags = extractRDSDBTags(rec.RequestParams)
		ev.Resources = extractCreateDBInstanceResources(rec.ResponseElems)
	}

	if len(ev.Resources) == 0 {
		return Event{}, fmt.Errorf("%s event %s contains no resource IDs", rec.EventName, rec.EventID)
	}
	return ev, nil
}

// resolveCaller walks the userIdentity, preferring the session issuer when
// the caller is an assumed role, so createdby reflects the real origin.
func resolveCaller(id userIdentity) Caller {
	c := Caller{
		PrincipalType: id.Type,
		AccountID:     id.AccountID,
		InvokedBy:     id.InvokedBy,
	}

	// The role session itself is id.ARN (arn:aws:sts::acct:assumed-role/Role/Session).
	roleName, sessionName := parseAssumedRoleARN(id.ARN)
	if roleName != "" {
		c.PrincipalType = "AssumedRole"
		c.AssumedRole = roleName
		c.SessionName = sessionName
	}

	// createdby names the assumed role/session when present, otherwise the
	// most specific principal available in the chain.
	switch {
	case roleName != "" && sessionName != "":
		c.CreatedBy = "assumed-role/" + roleName + "/" + sessionName
	case roleName != "":
		c.CreatedBy = "assumed-role/" + roleName
	case id.InvokedBy != "":
		c.CreatedBy = id.InvokedBy
	case id.ARN != "":
		c.CreatedBy = id.ARN
	case id.PrincipalID != "":
		c.CreatedBy = id.PrincipalID
	default:
		c.CreatedBy = "unknown"
	}

	c.Principal = firstNonEmpty(id.ARN, id.PrincipalID)
	return c
}

// parseAssumedRoleARN extracts role name and session from an STS assumed-role
// ARN of the form arn:aws:sts::<acct>:assumed-role/<Role>/<Session>.
func parseAssumedRoleARN(arn string) (roleName, sessionName string) {
	if !strings.Contains(arn, ":assumed-role/") {
		return "", ""
	}
	tail := arn[strings.Index(arn, ":assumed-role/")+len(":assumed-role/"):]
	parts := strings.SplitN(tail, "/", 2)
	roleName = parts[0]
	if len(parts) == 2 {
		sessionName = parts[1]
	}
	return roleName, sessionName
}

func extractRunInstancesResources(resp map[string]any) []Resource {
	set, ok := resp["instancesSet"].(map[string]any)
	if !ok {
		return nil
	}
	items, ok := set["items"].([]any)
	if !ok {
		return nil
	}
	out := make([]Resource, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := m["instanceId"].(string); ok && id != "" {
			out = append(out, Resource{ID: id})
		}
	}
	return out
}

func extractCreateVolumeResources(resp map[string]any) []Resource {
	id, _ := resp["volumeId"].(string)
	if id == "" {
		return nil
	}
	return []Resource{{ID: id}}
}

func extractCreateDBInstanceResources(resp map[string]any) []Resource {
	db, ok := resp["dBInstance"].(map[string]any)
	if !ok {
		// Some shapes nest under "dBInstanceDBInstance" or place the ID
		// directly; be liberal.
		if id, ok := resp["dBInstanceIdentifier"].(string); ok && id != "" {
			return []Resource{{ID: id}}
		}
		return nil
	}
	id, _ := db["dBInstanceIdentifier"].(string)
	if id == "" {
		return nil
	}
	return []Resource{{ID: id}}
}

// extractTagSpecifications pulls tags from RunInstances tagSpecifications.
func extractTagSpecifications(params map[string]any) []Tag {
	specs, ok := params["tagSpecifications"].([]any)
	if !ok {
		return nil
	}
	var out []Tag
	for _, s := range specs {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		tags, ok := sm["tags"].([]any)
		if !ok {
			continue
		}
		for _, t := range tags {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			k, _ := tm["key"].(string)
			v, _ := tm["value"].(string)
			if k != "" {
				out = append(out, Tag{Key: k, Value: v})
			}
		}
	}
	return out
}

// extractTagSet pulls tags from the classic tagSet parameter shape. CloudTrail
// renders tagSet either as {"items":[...]} or as a bare list.
func extractTagSet(params map[string]any) []Tag {
	raw, ok := params["tagSet"]
	if !ok {
		return nil
	}
	var items []any
	switch v := raw.(type) {
	case map[string]any:
		items, _ = v["items"].([]any)
	case []any:
		items = v
	default:
		return nil
	}
	var out []Tag
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		k, _ := m["key"].(string)
		val, _ := m["value"].(string)
		if k != "" {
			out = append(out, Tag{Key: k, Value: val})
		}
	}
	return out
}

// extractRDSDBTags pulls tags from CreateDBInstance request tags param.
func extractRDSDBTags(params map[string]any) []Tag {
	items, ok := params["tags"].([]any)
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
		v, _ := m["Value"].(string)
		if k == "" {
			k, _ = m["key"].(string)
			v, _ = m["value"].(string)
		}
		if k != "" {
			out = append(out, Tag{Key: k, Value: v})
		}
	}
	return out
}

// detectAutoScaling reports whether the event is Auto Scaling managed.
// Signals: invokedBy autoscaling.amazonaws.com, the autoscaling:CreatedBy
// creation tag, or an assumed role named aws-autoscaling-*.
func detectAutoScaling(rec rawRecord, creationTags []Tag) bool {
	if rec.UserIdentity.InvokedBy == "autoscaling.amazonaws.com" {
		return true
	}
	for _, t := range creationTags {
		if t.Key == "autoscaling:CreatedBy" || strings.HasPrefix(t.Key, "aws:autoscaling:") {
			return true
		}
	}
	role, _ := parseAssumedRoleARN(rec.UserIdentity.ARN)
	if strings.HasPrefix(role, "aws-autoscaling-") {
		return true
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
