// Package events parses EventBridge-wrapped CloudTrail notifications into a
// normalized CreateRequest the policy engine can evaluate.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrMalformed is returned when a message cannot be parsed or lacks the
// minimum fields needed to act on it. Malformed messages are never retried.
var ErrMalformed = errors.New("malformed event")

// Tag is a key/value pair as it appears in CloudTrail request parameters.
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

// Resource is one concrete resource extracted from a create event.
type Resource struct {
	Kind      string // "ec2-instance", "ebs-volume", "rds-instance"
	ID        string
	Name      string // best-effort Name tag from the request, may be empty
	ExtraTags map[string]string
}

// CreateEvent is a normalized, validated create event.
type CreateEvent struct {
	EventID     string
	EventName   string // RunInstances | CreateVolume | CreateDBInstance
	SourceARN   string // role ARN assumed by the caller, if any
	CallerARN   string // effective caller (assumed-role session ARN preferred)
	CallerType  string // IAMUser | AssumedRole | ...
	AccountID   string // source account from the CloudTrail event
	AWSAccount  string // EventBridge "account" field (usually same as AccountID)
	Region      string
	EventTime   time.Time
	RequestedBy map[string]string // request tags (may be nil)
	Resources   []Resource

	// Raw is retained for structured logging only.
	Raw json.RawMessage
}

// envelope is the outer EventBridge event structure.
type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Detail     json.RawMessage `json:"detail"`
}

// detail is the CloudTrail event body inside the EventBridge envelope.
type detail struct {
	EventID           string          `json:"eventID"`
	EventName         string          `json:"eventName"`
	AWSRegion         string          `json:"awsRegion"`
	EventTime         string          `json:"eventTime"`
	SourceIPAddress   string          `json:"sourceIPAddress"`
	UserIdentity      userIdentity    `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
	ErrorCode         string          `json:"errorCode"`
	ErrorMessage      string          `json:"errorMessage"`
}

type userIdentity struct {
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	ARN            string `json:"arn"`
	AccountID      string `json:"accountId"`
	SessionContext *struct {
		Issuer struct {
			ARN string `json:"arn"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

// Parse decodes one SQS message body (an EventBridge event wrapping a
// CloudTrail record) and normalizes it. It returns ErrMalformed for anything
// unparseable or missing required fields; such messages must not be retried.
func Parse(body []byte) (*CreateEvent, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: envelope: %v", ErrMalformed, err)
	}
	if env.Detail == nil || len(env.Detail) == 0 {
		return nil, fmt.Errorf("%w: missing detail", ErrMalformed)
	}
	var d detail
	if err := json.Unmarshal(env.Detail, &d); err != nil {
		return nil, fmt.Errorf("%w: detail: %v", ErrMalformed, err)
	}
	if d.EventID == "" {
		return nil, fmt.Errorf("%w: missing eventID", ErrMalformed)
	}
	// API errors (e.g. AccessDenied, ValidationException) are not creates.
	if d.ErrorCode != "" {
		return nil, fmt.Errorf("%w: CloudTrail errorCode=%s (%s)", ErrMalformed, d.ErrorCode, d.ErrorMessage)
	}

	ev := &CreateEvent{
		EventID:    d.EventID,
		EventName:  d.EventName,
		CallerARN:  d.UserIdentity.ARN,
		CallerType: d.UserIdentity.Type,
		AccountID:  d.UserIdentity.AccountID,
		AWSAccount: env.Account,
		Region:     firstNonEmpty(d.AWSRegion, env.Region),
		Raw:        env.Detail,
	}
	if ev.Region == "" {
		return nil, fmt.Errorf("%w: missing region", ErrMalformed)
	}
	if t, err := time.Parse(time.RFC3339, d.EventTime); err == nil {
		ev.EventTime = t
	} else {
		ev.EventTime = time.Now().UTC()
	}
	if d.UserIdentity.SessionContext != nil && d.UserIdentity.SessionContext.Issuer.ARN != "" {
		ev.SourceARN = d.UserIdentity.SessionContext.Issuer.ARN
	}

	switch d.EventName {
	case "RunInstances":
		return ev, ev.parseRunInstances(d)
	case "CreateVolume":
		return ev, ev.parseCreateVolume(d)
	case "CreateDBInstance":
		return ev, ev.parseCreateDBInstance(d)
	case "":
		return nil, fmt.Errorf("%w: missing eventName", ErrMalformed)
	default:
		// Not an event we manage: parse succeeds but carries no resources.
		return ev, nil
	}
}

func (ev *CreateEvent) parseRunInstances(d detail) error {
	var rp struct {
		MinCount          int `json:"minCount"`
		MaxCount          int `json:"maxCount"`
		TagSpecifications []struct {
			ResourceType string `json:"resourceType"`
			Tags         []Tag  `json:"tags"`
		} `json:"tagSpecifications"`
	}
	if err := json.Unmarshal(d.RequestParameters, &rp); err != nil {
		return fmt.Errorf("%w: RunInstances requestParameters: %v", ErrMalformed, err)
	}
	// Instance IDs are echoed back in responseElements.instancesSet.items.
	var re struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
				TagSet     []Tag  `json:"tagSet"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if len(d.ResponseElements) > 0 {
		if err := json.Unmarshal(d.ResponseElements, &re); err != nil {
			return fmt.Errorf("%w: RunInstances responseElements: %v", ErrMalformed, err)
		}
	}
	for _, spec := range rp.TagSpecifications {
		if spec.ResourceType == "instance" || spec.ResourceType == "" {
			for _, t := range spec.Tags {
				ev.addRequestedTag(t)
			}
		}
	}
	items := re.InstancesSet.Items
	count := len(items)
	if count == 0 {
		// Fall back to MinCount/MaxCount when items are not echoed back;
		// resources are created with empty IDs and retried once visible.
		count = rp.MinCount
		if count == 0 {
			count = rp.MaxCount
		}
	}
	for i := 0; i < count; i++ {
		id := ""
		name := ""
		extra := map[string]string{}
		if i < len(items) {
			id = items[i].InstanceID
			for _, t := range items[i].TagSet {
				if t.Key == "Name" {
					name = t.Value
				}
				extra[t.Key] = t.Value
			}
		}
		ev.Resources = append(ev.Resources, Resource{
			Kind: "ec2-instance", ID: id, Name: name, ExtraTags: extra,
		})
	}
	if len(ev.Resources) == 0 {
		return fmt.Errorf("%w: RunInstances produced no resources", ErrMalformed)
	}
	return nil
}

func (ev *CreateEvent) parseCreateVolume(d detail) error {
	var rp struct {
		AvailabilityZone  string `json:"availabilityZone"`
		VolumeType        string `json:"volumeType"`
		Size              int    `json:"size"`
		TagSpecifications []struct {
			ResourceType string `json:"resourceType"`
			Tags         []Tag  `json:"tags"`
		} `json:"tagSpecifications"`
	}
	if err := json.Unmarshal(d.RequestParameters, &rp); err != nil {
		return fmt.Errorf("%w: CreateVolume requestParameters: %v", ErrMalformed, err)
	}
	for _, spec := range rp.TagSpecifications {
		if spec.ResourceType == "volume" || spec.ResourceType == "" {
			for _, t := range spec.Tags {
				ev.addRequestedTag(t)
			}
		}
	}
	// The volume ID lives in responseElements.volumeId.
	var re struct {
		VolumeID string `json:"volumeId"`
	}
	_ = json.Unmarshal(d.ResponseElements, &re)
	ev.Resources = append(ev.Resources, Resource{
		Kind: "ebs-volume", ID: re.VolumeID, ExtraTags: map[string]string{},
	})
	return nil
}

func (ev *CreateEvent) parseCreateDBInstance(d detail) error {
	var rp struct {
		DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
		Tags                 []Tag  `json:"tags"`
	}
	if err := json.Unmarshal(d.RequestParameters, &rp); err != nil {
		return fmt.Errorf("%w: CreateDBInstance requestParameters: %v", ErrMalformed, err)
	}
	for _, t := range rp.Tags {
		if t.Key == "Name" {
			ev.Resources = append(ev.Resources, Resource{
				Kind: "rds-instance", ID: rp.DBInstanceIdentifier, Name: t.Value,
				ExtraTags: map[string]string{},
			})
		}
	}
	// Tags may be absent; ensure at least the identifier resource exists.
	if len(ev.Resources) == 0 {
		if rp.DBInstanceIdentifier == "" {
			return fmt.Errorf("%w: CreateDBInstance missing dBInstanceIdentifier", ErrMalformed)
		}
		ev.Resources = append(ev.Resources, Resource{
			Kind: "rds-instance", ID: rp.DBInstanceIdentifier, ExtraTags: map[string]string{},
		})
	}
	for _, t := range rp.Tags {
		ev.addRequestedTag(t)
	}
	return nil
}

func (ev *CreateEvent) addRequestedTag(t Tag) {
	if ev.RequestedBy == nil {
		ev.RequestedBy = map[string]string{}
	}
	if _, exists := ev.RequestedBy[t.Key]; !exists {
		ev.RequestedBy[t.Key] = t.Value
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// DerivedCaller returns the effective caller identity used for createdby.
// For assumed roles this is the session ARN (role/session), otherwise the
// principal ARN. The result is normalized to a compact, stable string.
func (ev *CreateEvent) DerivedCaller() string {
	arn := ev.CallerARN
	if arn == "" {
		return "unknown"
	}
	// arn:aws:sts::123:assumed-role/RoleName/session-name -> RoleName/session-name
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) == 6 && strings.HasPrefix(parts[5], "assumed-role/") {
		return strings.TrimPrefix(parts[5], "assumed-role/")
	}
	// arn:aws:iam::123:user/alice -> user/alice ; role/x -> role/x
	segments := strings.SplitN(arn, "/", 2)
	if len(segments) == 2 {
		kind := segments[0]
		if i := strings.LastIndex(kind, ":"); i >= 0 {
			kind = kind[i+1:]
		}
		return kind + "/" + segments[1]
	}
	return arn
}
