// Package eventparse decodes EventBridge-delivered CloudTrail events
// (the JSON body of an SQS message) into the small set of facts the
// handler needs: event identity, source service, source account and
// region, the creating caller, and the created resource IDs.
package eventparse

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ResourceType identifies the kind of resource a tag operation targets.
type ResourceType string

const (
	ResourceInstance   ResourceType = "instance"
	ResourceVolume     ResourceType = "volume"
	ResourceDBInstance ResourceType = "dbinstance"
)

// ParsedEvent is the handler-facing view of one CloudTrail event.
type ParsedEvent struct {
	EventID      string
	Source       string // e.g. "aws.ec2", "aws.rds"
	EventName    string // e.g. "RunInstances"
	EventSource  string // e.g. "ec2.amazonaws.com"
	Region       string
	AccountID    string // owning account from userIdentity.accountId
	Caller       string // derived createdby value
	ResourceType ResourceType
	ResourceIDs  []string
	// Raw keeps the original body for debug logging only; never logged
	// at info level (it can contain request parameters).
	Raw string
}

type userIdentity struct {
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	AccountID      string `json:"accountId"`
	UserName       string `json:"userName"`
	SessionContext *struct {
		SessionIssuer *struct {
			Type        string `json:"type"`
			PrincipalID string `json:"principalId"`
			AccountID   string `json:"accountId"`
			UserName    string `json:"userName"`
			ARN         string `json:"arn"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

type detail struct {
	EventSource       string          `json:"eventSource"`
	EventName         string          `json:"eventName"`
	AWSRegion         string          `json:"awsRegion"`
	UserIdentity      userIdentity    `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
}

type envelope struct {
	ID         string `json:"id"`
	DetailType string `json:"detail-type"`
	Source     string `json:"source"`
	Detail     detail `json:"detail"`
}

// Parse decodes one SQS message body. A non-nil error with ErrMalformed
// means the body is not a usable CloudTrail event; callers should report
// it as a batch item failure so it is retried and eventually DLQ'd rather
// than silently dropped.
func Parse(body string) (*ParsedEvent, error) {
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if env.Detail.EventName == "" || env.Detail.EventSource == "" {
		return nil, fmt.Errorf("%w: missing detail.eventName/eventSource", ErrMalformed)
	}
	ids, rtype, err := extractResourceIDs(env.Detail)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: %s %s produced no resource IDs", ErrMalformed, env.Detail.EventSource, env.Detail.EventName)
	}
	return &ParsedEvent{
		EventID:      env.ID,
		Source:       env.Source,
		EventName:    env.Detail.EventName,
		EventSource:  env.Detail.EventSource,
		Region:       env.Detail.AWSRegion,
		AccountID:    env.Detail.UserIdentity.AccountID,
		Caller:       DeriveCaller(env.Detail.UserIdentity),
		ResourceType: rtype,
		ResourceIDs:  ids,
		Raw:          body,
	}, nil
}

// ErrMalformed marks unparsable / unusable message bodies.
var ErrMalformed = fmt.Errorf("malformed event")

// UnknownEvent is returned for well-formed CloudTrail events this handler
// does not process. Callers should acknowledge (delete) those messages.
type UnknownEvent struct{ EventSource, EventName string }

func (e UnknownEvent) Error() string {
	return fmt.Sprintf("unsupported event %s %s", e.EventSource, e.EventName)
}

func extractResourceIDs(d detail) ([]string, ResourceType, error) {
	switch {
	case d.EventSource == "ec2.amazonaws.com" && d.EventName == "RunInstances":
		var resp struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(d.ResponseElements, &resp); err != nil {
			return nil, "", fmt.Errorf("%w: RunInstances responseElements: %v", ErrMalformed, err)
		}
		var ids []string
		for _, it := range resp.InstancesSet.Items {
			if it.InstanceID != "" {
				ids = append(ids, it.InstanceID)
			}
		}
		return ids, ResourceInstance, nil
	case d.EventSource == "ec2.amazonaws.com" && d.EventName == "CreateVolume":
		var resp struct {
			VolumeID string `json:"volumeId"`
		}
		if err := json.Unmarshal(d.ResponseElements, &resp); err != nil {
			return nil, "", fmt.Errorf("%w: CreateVolume responseElements: %v", ErrMalformed, err)
		}
		if resp.VolumeID == "" {
			// Fall back to requestParameters (some trails record it there).
			var req struct {
				VolumeID string `json:"volumeId"`
			}
			_ = json.Unmarshal(d.RequestParameters, &req)
			if req.VolumeID != "" {
				return []string{req.VolumeID}, ResourceVolume, nil
			}
		}
		return []string{resp.VolumeID}, ResourceVolume, nil
	case d.EventSource == "rds.amazonaws.com" && d.EventName == "CreateDBInstance":
		var resp struct {
			DBInstance struct {
				DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
			} `json:"DBInstance"`
			DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
		}
		_ = json.Unmarshal(d.ResponseElements, &resp)
		id := resp.DBInstance.DBInstanceIdentifier
		if id == "" {
			id = resp.DBInstanceIdentifier
		}
		if id == "" {
			var req struct {
				DBInstanceIdentifier string `json:"DBInstanceIdentifier"`
			}
			if err := json.Unmarshal(d.RequestParameters, &req); err == nil {
				id = req.DBInstanceIdentifier
			}
		}
		if id == "" {
			return nil, "", fmt.Errorf("%w: CreateDBInstance produced no DBInstanceIdentifier", ErrMalformed)
		}
		return []string{id}, ResourceDBInstance, nil
	default:
		return nil, "", UnknownEvent{EventSource: d.EventSource, EventName: d.EventName}
	}
}

// DeriveCaller builds the "createdby" tag value from a CloudTrail
// userIdentity. Assumed roles keep their full STS ARN (role + session),
// IAM users become an IAM user ARN, root becomes the root ARN, and any
// other principal falls back to principalId, then accountId.
func DeriveCaller(ui userIdentity) string {
	switch ui.Type {
	case "AssumedRole":
		if ui.SessionContext != nil && ui.SessionContext.SessionIssuer != nil {
			if iss := ui.SessionContext.SessionIssuer; iss.ARN != "" {
				return iss.ARN
			}
		}
		if ui.PrincipalID != "" {
			return ui.PrincipalID
		}
	case "IAMUser":
		if ui.UserName != "" && ui.AccountID != "" {
			return "arn:aws:iam::" + ui.AccountID + ":user/" + ui.UserName
		}
		if ui.PrincipalID != "" {
			return ui.PrincipalID
		}
	case "Root":
		if ui.AccountID != "" {
			return "arn:aws:iam::" + ui.AccountID + ":root"
		}
		return "root"
	case "AWSService", "AWSAccount", "WebIdentityUser", "FederatedUser":
		if ui.PrincipalID != "" {
			return ui.PrincipalID
		}
	}
	if ui.PrincipalID != "" {
		return ui.PrincipalID
	}
	if ui.UserName != "" {
		return ui.UserName
	}
	return ui.AccountID
}

// IsMalformed reports whether err is a malformed-message error.
func IsMalformed(err error) bool {
	return err != nil && strings.Contains(err.Error(), ErrMalformed.Error())
}
