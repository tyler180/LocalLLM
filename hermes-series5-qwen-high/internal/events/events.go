// Package events parses CloudTrail API-call events delivered through
// EventBridge to SQS. It understands the three creation events in scope:
//
//   - ec2.amazonaws.com RunInstances   (one call may create many instances)
//   - ec2.amazonaws.com CreateVolume   (EBS volume)
//   - rds.amazonaws.com CreateDBInstance
//
// Parsing is strict about structure but tolerant of field ordering, and it
// never panics on malformed input: callers receive a typed error instead.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Error classes returned by Parse. Callers branch on these with errors.Is.
var (
	// ErrMalformed indicates the envelope is not a usable CloudTrail
	// EventBridge event (bad JSON, missing detail, unsupported shape).
	// Malformed messages are not retried; they are logged and sent to the
	// DLQ path so operators can inspect them.
	ErrMalformed = errors.New("malformed cloudtrail event")

	// ErrUnsupported indicates a well-formed event for an event name or
	// service this pipeline does not handle. Unsupported events are
	// ignored (acknowledged), not retried.
	ErrUnsupported = errors.New("unsupported event")
)

// ResourceType identifies the kind of AWS resource created.
type ResourceType string

const (
	ResourceInstance ResourceType = "instance"
	ResourceVolume   ResourceType = "volume"
	ResourceDBInst   ResourceType = "dbinstance"
)

// Event is a normalized creation event: one EventBridge message expanded
// into the individual resources it created.
type Event struct {
	EventName   string       // e.g. "RunInstances"
	EventSource string       // e.g. "ec2.amazonaws.com"
	EventTime   string       // CloudTrail eventTime (RFC3339)
	EventID     string       // CloudTrail eventId
	AwsRegion   string       // awsRegion
	AccountID   string       // source account that owns the resources
	CallerARN   string       // full caller identity ARN
	CallerType  string       // AssumedRole | IAMUser | Root | AWSAccount
	RoleName    string       // for AssumedRole: the role name assumed
	SessionName string       // for AssumedRole: session name
	Resources   []ResourceID // resources created by this call
}

// ResourceID is a single created resource.
type ResourceID struct {
	Type ResourceType
	ID   string // instance id, volume id, or DB instance ARN
	ARN  string // best-effort ARN for cross-service tagging
}

// envelope is the EventBridge wrapper around a CloudTrail event.
type envelope struct {
	ID         string          `json:"id"`
	Source     string          `json:"source"`
	DetailType string          `json:"detail-type"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Detail     json.RawMessage `json:"detail"`
}

// cloudTrailEvent is the CloudTrail record inside detail.
type cloudTrailEvent struct {
	EventVersion     string          `json:"eventVersion"`
	EventID          string          `json:"eventId"`
	EventName        string          `json:"eventName"`
	EventSource      string          `json:"eventSource"`
	AwsRegion        string          `json:"awsRegion"`
	EventTime        string          `json:"eventTime"`
	UserIdentity     userIdentity    `json:"userIdentity"`
	ResponseElements json.RawMessage `json:"responseElements"`
	ErrorCode        string          `json:"errorCode"`
}

type userIdentity struct {
	Type           string `json:"type"`
	ARN            string `json:"arn"`
	AccountID      string `json:"accountId"`
	AccessKeyID    string `json:"accessKeyId"`
	SessionContext struct {
		SessionIssuer struct {
			Type string `json:"type"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

// Parse decodes one SQS message body (an EventBridge envelope) into zero or
// more normalized Events. A single RunInstances call can yield one Event
// with multiple Resources.
func Parse(body []byte) ([]Event, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: envelope: %v", ErrMalformed, err)
	}
	if env.DetailType != "" && env.DetailType != "AWS API Call via CloudTrail" {
		return nil, fmt.Errorf("%w: unexpected detail-type %q", ErrMalformed, env.DetailType)
	}
	if len(env.Detail) == 0 || string(env.Detail) == "null" {
		return nil, fmt.Errorf("%w: missing detail", ErrMalformed)
	}
	var ct cloudTrailEvent
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		return nil, fmt.Errorf("%w: detail: %v", ErrMalformed, err)
	}
	if ct.EventName == "" {
		return nil, fmt.Errorf("%w: detail missing eventName", ErrMalformed)
	}
	// Failed API calls carry errorCode and no resources; nothing to tag.
	if ct.ErrorCode != "" {
		return nil, nil
	}

	switch ct.EventSource + "/" + ct.EventName {
	case "ec2.amazonaws.com/RunInstances":
		return parseRunInstances(env, ct)
	case "ec2.amazonaws.com/CreateVolume":
		return parseCreateVolume(env, ct)
	case "rds.amazonaws.com/CreateDBInstance":
		return parseCreateDBInstance(env, ct)
	default:
		return nil, fmt.Errorf("%w: %s/%s", ErrUnsupported, ct.EventSource, ct.EventName)
	}
}

func baseEvent(env envelope, ct cloudTrailEvent) Event {
	region := ct.AwsRegion
	if region == "" {
		region = env.Region
	}
	account := env.Account
	if account == "" {
		account = ct.UserIdentity.AccountID
	}
	ev := Event{
		EventName:   ct.EventName,
		EventSource: ct.EventSource,
		EventTime:   ct.EventTime,
		EventID:     ct.EventID,
		AwsRegion:   region,
		AccountID:   account,
		CallerARN:   ct.UserIdentity.ARN,
		CallerType:  ct.UserIdentity.Type,
	}
	if ct.UserIdentity.Type == "AssumedRole" && ct.UserIdentity.ARN != "" {
		// ARN form: arn:aws:sts::<acct>:assumed-role/<role>/<session>
		parts := strings.SplitN(ct.UserIdentity.ARN, ":", 6)
		if len(parts) == 6 {
			rest := strings.SplitN(parts[5], "/", 3)
			if len(rest) == 3 {
				ev.RoleName = rest[1]
				ev.SessionName = rest[2]
			}
		}
	}
	return ev
}

// instanceTag mirrors the tagSpecification shape inside requestParameters.
type tagSpec struct {
	ResourceType string `json:"resourceType"`
	Tags         []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"tags"`
}

type runInstancesParams struct {
	TagSpecifications []tagSpec `json:"tagSpecifications"`
}

type runInstancesResponse struct {
	InstancesSet struct {
		Items []struct {
			InstanceID string `json:"instanceId"`
		} `json:"items"`
	} `json:"instancesSet"`
}

func parseRunInstances(env envelope, ct cloudTrailEvent) ([]Event, error) {
	var resp runInstancesResponse
	if len(ct.ResponseElements) > 0 {
		if err := json.Unmarshal(ct.ResponseElements, &resp); err != nil {
			return nil, fmt.Errorf("%w: RunInstances responseElements: %v", ErrMalformed, err)
		}
	}
	ev := baseEvent(env, ct)
	for _, item := range resp.InstancesSet.Items {
		if item.InstanceID == "" {
			continue
		}
		ev.Resources = append(ev.Resources, ResourceID{
			Type: ResourceInstance,
			ID:   item.InstanceID,
			ARN:  instanceARN(item.InstanceID, ct.AwsRegion, ev.AccountID),
		})
	}
	if len(ev.Resources) == 0 {
		// Successful call shape but no instances enumerated: treat as
		// malformed rather than silently dropping a creation.
		return nil, fmt.Errorf("%w: RunInstances with no instance IDs in responseElements", ErrMalformed)
	}
	return []Event{ev}, nil
}

type createVolumeResponse struct {
	VolumeID string `json:"volumeId"`
	Size     int    `json:"size"`
}

func parseCreateVolume(env envelope, ct cloudTrailEvent) ([]Event, error) {
	var resp createVolumeResponse
	if err := json.Unmarshal(ct.ResponseElements, &resp); err != nil {
		return nil, fmt.Errorf("%w: CreateVolume responseElements: %v", ErrMalformed, err)
	}
	if resp.VolumeID == "" {
		return nil, fmt.Errorf("%w: CreateVolume missing volumeId", ErrMalformed)
	}
	ev := baseEvent(env, ct)
	ev.Resources = []ResourceID{{
		Type: ResourceVolume,
		ID:   resp.VolumeID,
		ARN:  volumeARN(resp.VolumeID, ct.AwsRegion, ev.AccountID),
	}}
	return []Event{ev}, nil
}

type createDBInstanceResponse struct {
	DBInstanceARN        string `json:"dBInstanceARN"`
	DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
}

func parseCreateDBInstance(env envelope, ct cloudTrailEvent) ([]Event, error) {
	var resp createDBInstanceResponse
	if len(ct.ResponseElements) == 0 {
		return nil, fmt.Errorf("%w: CreateDBInstance missing responseElements", ErrMalformed)
	}
	if err := json.Unmarshal(ct.ResponseElements, &resp); err != nil {
		return nil, fmt.Errorf("%w: CreateDBInstance responseElements: %v", ErrMalformed, err)
	}
	if resp.DBInstanceARN == "" && resp.DBInstanceIdentifier == "" {
		return nil, fmt.Errorf("%w: CreateDBInstance missing ARN and identifier", ErrMalformed)
	}
	ev := baseEvent(env, ct)
	arn := resp.DBInstanceARN
	if arn == "" {
		arn = fmt.Sprintf("arn:aws:rds:%s:%s:db:%s", ct.AwsRegion, ev.AccountID, resp.DBInstanceIdentifier)
	}
	ev.Resources = []ResourceID{{Type: ResourceDBInst, ID: resp.DBInstanceIdentifier, ARN: arn}}
	return []Event{ev}, nil
}

func instanceARN(id, region, account string) string {
	return fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", region, account, id)
}

func volumeARN(id, region, account string) string {
	return fmt.Sprintf("arn:aws:ec2:%s:%s:volume/%s", region, account, id)
}
