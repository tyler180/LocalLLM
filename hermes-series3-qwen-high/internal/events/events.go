// Package events parses EventBridge-wrapped CloudTrail API events delivered
// through SQS and extracts the resource IDs, caller identity, account and
// region needed for tag enforcement.
package events

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Envelope is the EventBridge event structure delivered inside an SQS
// message body.
type Envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Resources  []string        `json:"resources"`
	Detail     json.RawMessage `json:"detail"`
}

// CloudTrailDetail is the "detail" payload of an AWS API Call via CloudTrail
// event. Fields not relevant to tag enforcement are omitted.
type CloudTrailDetail struct {
	EventName         string          `json:"eventName"`
	EventSource       string          `json:"eventSource"`
	AWSRegion         string          `json:"awsRegion"`
	ErrorCode         string          `json:"errorCode,omitempty"`
	ErrorMessage      string          `json:"errorMessage,omitempty"`
	UserIdentity      UserID          `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters,omitempty"`
	ResponseElements  json.RawMessage `json:"responseElements,omitempty"`
}

// UserID is the CloudTrail caller identity block.
type UserID struct {
	Type           string         `json:"type"`
	PrincipalID    string         `json:"principalId"`
	ARN            string         `json:"arn"`
	AccountID      string         `json:"accountId"`
	AccessKeyID    string         `json:"accessKeyId,omitempty"`
	SessionContext SessionContext `json:"sessionContext"`
}

// SessionContext wraps the issuer of an assumed-role session.
type SessionContext struct {
	SessionIssuer *Issuer `json:"sessionIssuer,omitempty"`
}

// Issuer describes who assumed a role.
type Issuer struct {
	Type        string `json:"type"`
	PrincipalID string `json:"principalId"`
	ARN         string `json:"arn"`
	AccountID   string `json:"accountId"`
}

// Event is a normalized, validated CloudTrail event ready for processing.
type Event struct {
	EventName   string
	EventSource string
	AccountID   string
	Region      string
	CallerARN   string
	CallerType  string
	// CreatedBy is the derived createdby tag value: the effective caller
	// identity, preferring the assumed-role session issuer when the call was
	// made through an assumed role.
	CreatedBy string

	// ResourceIDs are the EC2 instance / volume IDs or RDS DB identifiers
	// created by the event.
	ResourceIDs []string

	// AutoScaling indicates the call was made by an Auto Scaling group and
	// the resource must be skipped.
	AutoScaling bool

	// APIError is non-empty when the CloudTrail event records a failed API
	// call (errorCode present). No resources were created; such events are
	// skipped, not failed.
	APIError string
}

// Parse decodes an SQS message body into an Event. It returns an error for
// malformed JSON, unsupported sources, failed API calls (errorCode present)
// and events that yield no resource IDs.
func Parse(body []byte) (*Event, error) {
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("parse envelope: %w", err)
	}
	if strings.TrimSpace(env.ID) == "" || strings.TrimSpace(env.Source) == "" {
		return nil, fmt.Errorf("envelope missing id or source")
	}
	if len(env.Detail) == 0 {
		return nil, fmt.Errorf("envelope missing detail")
	}

	var detail CloudTrailDetail
	if err := json.Unmarshal(env.Detail, &detail); err != nil {
		return nil, fmt.Errorf("parse detail: %w", err)
	}

	switch {
	case detail.EventSource == "ec2.amazonaws.com":
	case detail.EventSource == "rds.amazonaws.com":
	default:
		return nil, fmt.Errorf("unsupported eventSource %q", detail.EventSource)
	}

	if detail.ErrorCode != "" {
		// Failed API call: nothing was created, so there is nothing to tag.
		// Report as a skip rather than an error so the message is not
		// redelivered into the DLQ.
		return &Event{
			EventName:   detail.EventName,
			EventSource: detail.EventSource,
			AccountID:   accountFromARN(detail.UserIdentity.ARN),
			Region:      firstNonEmpty(detail.AWSRegion, env.Region),
			CallerARN:   detail.UserIdentity.ARN,
			CallerType:  detail.UserIdentity.Type,
			APIError:    detail.ErrorCode,
		}, nil
	}

	accountID := detail.UserIdentity.AccountID
	if accountID == "" {
		accountID = accountFromARN(detail.UserIdentity.ARN)
	}
	if accountID == "" && detail.UserIdentity.SessionContext.SessionIssuer != nil {
		accountID = accountFromARN(detail.UserIdentity.SessionContext.SessionIssuer.ARN)
	}
	if accountID == "" {
		return nil, fmt.Errorf("cannot resolve source account from userIdentity")
	}

	region := detail.AWSRegion
	if region == "" {
		region = env.Region
	}
	if region == "" {
		return nil, fmt.Errorf("cannot resolve region from event")
	}

	callerARN := detail.UserIdentity.ARN
	callerType := detail.UserIdentity.Type
	createdBy := callerARN
	// For assumed-role calls, prefer the session issuer (the entity that
	// assumed the role) so createdby reflects the true originating principal.
	if issuer := detail.UserIdentity.SessionContext.SessionIssuer; issuer != nil && issuer.ARN != "" {
		createdBy = issuer.ARN
	}
	if createdBy == "" {
		createdBy = fmt.Sprintf("unknown:%s", detail.UserIdentity.PrincipalID)
	}

	ev := &Event{
		EventName:   detail.EventName,
		EventSource: detail.EventSource,
		AccountID:   accountID,
		Region:      region,
		CallerARN:   callerARN,
		CallerType:  callerType,
		CreatedBy:   createdBy,
	}

	switch detail.EventName {
	case "RunInstances":
		if err := ev.parseRunInstances(detail); err != nil {
			return nil, err
		}
	case "CreateVolume":
		if err := ev.parseCreateVolume(detail); err != nil {
			return nil, err
		}
	case "CreateDBInstance":
		if err := ev.parseCreateDBInstance(detail); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported eventName %q", detail.EventName)
	}

	if len(ev.ResourceIDs) == 0 {
		return nil, fmt.Errorf("event %s produced no resource IDs", detail.EventName)
	}
	return ev, nil
}

func (e *Event) parseRunInstances(d CloudTrailDetail) error {
	var resp struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(d.ResponseElements, &resp); err != nil {
		return fmt.Errorf("parse RunInstances responseElements: %w", err)
	}
	for _, item := range resp.InstancesSet.Items {
		if item.InstanceID != "" {
			e.ResourceIDs = append(e.ResourceIDs, item.InstanceID)
		}
	}

	// Detect Auto Scaling Group origin: either an aws:autoscaling:groupName
	// tag in requestParameters.tagSpecifications or an ASG-sourced tag set.
	if len(d.RequestParameters) > 0 {
		var req struct {
			TagSpecifications []struct {
				Tags []struct {
					Key   string `json:"Key"`
					Value string `json:"Value"`
				} `json:"tags"`
			} `json:"tagSpecifications"`
		}
		if err := json.Unmarshal(d.RequestParameters, &req); err == nil {
			for _, spec := range req.TagSpecifications {
				for _, t := range spec.Tags {
					if t.Key == "aws:autoscaling:groupName" {
						e.AutoScaling = true
					}
				}
			}
		}
	}
	// Also check response tags for the ASG marker.
	if len(e.ResourceIDs) > 0 && strings.Contains(string(d.ResponseElements), "aws:autoscaling:groupName") {
		e.AutoScaling = true
	}
	return nil
}

func (e *Event) parseCreateVolume(d CloudTrailDetail) error {
	var resp struct {
		VolumeID string `json:"volumeId"`
	}
	if err := json.Unmarshal(d.ResponseElements, &resp); err != nil {
		return fmt.Errorf("parse CreateVolume responseElements: %w", err)
	}
	if resp.VolumeID == "" {
		return fmt.Errorf("CreateVolume response missing volumeId")
	}
	e.ResourceIDs = append(e.ResourceIDs, resp.VolumeID)
	return nil
}

func (e *Event) parseCreateDBInstance(d CloudTrailDetail) error {
	var resp struct {
		DBInstance struct {
			DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
		} `json:"dBInstance"`
	}
	if err := json.Unmarshal(d.ResponseElements, &resp); err != nil {
		return fmt.Errorf("parse CreateDBInstance responseElements: %w", err)
	}
	if resp.DBInstance.DBInstanceIdentifier == "" {
		return fmt.Errorf("CreateDBInstance response missing dBInstanceIdentifier")
	}
	e.ResourceIDs = append(e.ResourceIDs, resp.DBInstance.DBInstanceIdentifier)
	return nil
}

// accountFromARN extracts the 12-digit account ID from an ARN.
func accountFromARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) >= 5 && len(parts[4]) == 12 {
		return parts[4]
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
