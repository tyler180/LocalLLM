// Package events parses EventBridge-wrapped CloudTrail API events delivered
// through SQS and extracts the resources that were created by each event.
package events

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrMalformed indicates a message that can never be processed (bad JSON,
// missing required fields). It is permanent: redelivery will not help.
var ErrMalformed = errors.New("malformed event")

// Envelope is the EventBridge event structure delivered into the SQS queue.
type Envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Detail     json.RawMessage `json:"detail"`
}

// CloudTrailEvent is the subset of a CloudTrail "AWS API Call via CloudTrail"
// event that the pipeline cares about.
type CloudTrailEvent struct {
	EventName         string          `json:"eventName"`
	EventSource       string          `json:"eventSource"`
	AWSRegion         string          `json:"awsRegion"`
	EventID           string          `json:"eventID"`
	EventTime         string          `json:"eventTime"`
	UserIdentity      UserIdentity    `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
}

// UserIdentity captures caller information, including assumed-role sessions.
type UserIdentity struct {
	Type           string          `json:"type"`
	AccountID      string          `json:"accountId"`
	Arn            string          `json:"arn"`
	AccessKeyID    string          `json:"accessKeyId"`
	SessionContext *SessionContext `json:"sessionContext"`
}

// SessionContext is present for assumed-role / federated sessions.
type SessionContext struct {
	SessionIssuer *SessionIssuer `json:"sessionIssuer"`
}

// SessionIssuer identifies the role assumed in a session.
type SessionIssuer struct {
	Type        string `json:"type"`
	SessionName string `json:"sessionName"`
	Arn         string `json:"arn"`
}

// Resource is a single cloud resource created by the event.
type Resource struct {
	// Kind is one of "ec2:instance", "ec2:volume", "rds:dbinstance".
	Kind string
	// ID is an instance id (i-...), volume id (vol-...) or DB identifier.
	ID string
	// Account is the account that owns the resource (from userIdentity).
	Account string
	// Region the resource lives in.
	Region string
	// Tags carried in the create request (best effort).
	RequestTags []Tag
	// ResponseTags carried in the create response, if any.
	ResponseTags []Tag
}

// Tag is a key/value pair.
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

// Parsed is the normalized result of processing one SQS message.
type Parsed struct {
	MessageID string
	EventID   string
	EventName string
	Source    string
	Region    string
	Account   string
	CreatedBy string // normalized caller identity for createdby
	CallerArn string
	AsManaged bool // created by a managed service (e.g. Auto Scaling)
	Resources []Resource
}

// FromSQSBody parses one SQS message body, which may be:
//  1. a raw EventBridge event JSON, or
//  2. an SNS envelope wrapping the EventBridge event ({"Message": "..."}).
func FromSQSBody(messageID, body string) (*Parsed, error) {
	var env Envelope
	trimmed := strings.TrimSpace(body)
	if strings.HasPrefix(trimmed, "{") {
		var probe struct {
			Message string `json:"Message"`
		}
		if err := json.Unmarshal([]byte(trimmed), &probe); err == nil && probe.Message != "" {
			decoded, err := base64.StdEncoding.DecodeString(probe.Message)
			if err != nil {
				decoded = []byte(probe.Message)
			}
			if err := json.Unmarshal(decoded, &env); err != nil {
				return nil, fmt.Errorf("%w: sns-wrapped body is not valid EventBridge JSON: %v", ErrMalformed, err)
			}
		} else if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
			return nil, fmt.Errorf("%w: invalid EventBridge JSON: %v", ErrMalformed, err)
		}
	} else {
		return nil, fmt.Errorf("%w: SQS body is not JSON", ErrMalformed)
	}
	if env.DetailType != "AWS API Call via CloudTrail" {
		return nil, fmt.Errorf("%w: unexpected detail-type %q", ErrMalformed, env.DetailType)
	}
	var ct CloudTrailEvent
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		return nil, fmt.Errorf("%w: invalid CloudTrail detail: %v", ErrMalformed, err)
	}
	return fromCloudTrail(messageID, env.ID, &ct)
}

func fromCloudTrail(messageID, envelopeID string, ct *CloudTrailEvent) (*Parsed, error) {
	switch ct.EventSource {
	case "ec2.amazonaws.com":
		if ct.EventName != "RunInstances" && ct.EventName != "CreateVolume" {
			return nil, fmt.Errorf("%w: unsupported ec2 event %q", ErrMalformed, ct.EventName)
		}
	case "rds.amazonaws.com":
		if ct.EventName != "CreateDBInstance" {
			return nil, fmt.Errorf("%w: unsupported rds event %q", ErrMalformed, ct.EventName)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported event source %q", ErrMalformed, ct.EventSource)
	}
	if ct.EventName == "" || ct.AWSRegion == "" {
		return nil, fmt.Errorf("%w: missing eventName or awsRegion", ErrMalformed)
	}
	eventID := ct.EventID
	if eventID == "" {
		eventID = envelopeID
	}
	p := &Parsed{
		MessageID: messageID,
		EventID:   eventID,
		EventName: ct.EventName,
		Source:    ct.EventSource,
		Region:    ct.AWSRegion,
		Account:   ct.UserIdentity.AccountID,
		CallerArn: ct.UserIdentity.Arn,
		CreatedBy: DerivedCreatedBy(&ct.UserIdentity),
	}
	if p.Account == "" {
		return nil, fmt.Errorf("%w: missing userIdentity.accountId", ErrMalformed)
	}
	res, asg, err := extractResources(ct)
	if err != nil {
		return nil, err
	}
	p.Resources = res
	p.AsManaged = asg
	return p, nil
}

// DerivedCreatedBy normalizes the caller into a createdby value:
//   - assumed role:  role:<RoleName>            (stable across sessions)
//   - IAM user:      user:<userName>
//   - fallback:      account:<accountId>
func DerivedCreatedBy(ui *UserIdentity) string {
	if ui.SessionContext != nil && ui.SessionContext.SessionIssuer != nil {
		if name := roleName(ui.SessionContext.SessionIssuer.Arn); name != "" {
			return "role:" + name
		}
	}
	if strings.Contains(ui.Arn, ":assumed-role/") {
		if name := roleName(ui.Arn); name != "" {
			return "role:" + name
		}
	}
	if strings.Contains(ui.Arn, ":user/") {
		parts := strings.Split(ui.Arn, ":user/")
		return "user:" + parts[1]
	}
	if ui.AccountID != "" {
		return "account:" + ui.AccountID
	}
	return "unknown"
}

func roleName(arn string) string {
	// arn:aws:iam::123:role/name  or  arn:aws:sts::123:assumed-role/name/session
	for _, marker := range []string{":assumed-role/", ":role/"} {
		if i := strings.Index(arn, marker); i >= 0 {
			rest := arn[i+len(marker):]
			if j := strings.Index(rest, "/"); j >= 0 {
				return rest[:j]
			}
			return rest
		}
	}
	return ""
}

func extractResources(ct *CloudTrailEvent) ([]Resource, bool, error) {
	base := Resource{Account: ct.UserIdentity.AccountID, Region: ct.AWSRegion}
	var asManaged bool
	switch {
	case ct.EventSource == "ec2.amazonaws.com" && ct.EventName == "RunInstances":
		var req struct {
			InstancesSet struct {
				Items []struct {
					TagSpecifications []struct {
						Tag  []Tag `json:"tag"`
						Tags []Tag `json:"tags"`
					} `json:"tagSpecifications"`
				} `json:"items"`
			} `json:"instancesSet"`
			TagSpecifications []struct {
				ResourceType string `json:"resourceType"`
				Tag          []Tag  `json:"tag"`
				Tags         []Tag  `json:"tags"`
			} `json:"tagSpecifications"`
		}
		if len(ct.RequestParameters) > 0 {
			if err := json.Unmarshal(ct.RequestParameters, &req); err != nil {
				return nil, false, fmt.Errorf("%w: RunInstances requestParameters: %v", ErrMalformed, err)
			}
		}
		var resp struct {
			InstancesSet struct {
				Items []struct {
					InstanceID string `json:"instanceId"`
					TagSet     []Tag  `json:"tagSet"`
				} `json:"items"`
			} `json:"instancesSet"`
		}
		if err := json.Unmarshal(ct.ResponseElements, &resp); err != nil {
			return nil, false, fmt.Errorf("%w: RunInstances responseElements: %v", ErrMalformed, err)
		}
		var res []Resource
		for i, item := range resp.InstancesSet.Items {
			if item.InstanceID == "" {
				continue
			}
			r := base
			r.Kind = "ec2:instance"
			r.ID = item.InstanceID
			r.ResponseTags = item.TagSet
			if len(req.InstancesSet.Items) > i {
				for _, ts := range req.InstancesSet.Items[i].TagSpecifications {
					r.RequestTags = append(r.RequestTags, ts.Tag...)
					r.RequestTags = append(r.RequestTags, ts.Tags...)
				}
			}
			for _, ts := range req.TagSpecifications {
				if ts.ResourceType == "Instances" || ts.ResourceType == "" {
					r.RequestTags = append(r.RequestTags, ts.Tag...)
					r.RequestTags = append(r.RequestTags, ts.Tags...)
				}
			}
			if hasManagedServiceTag(append(append([]Tag{}, r.RequestTags...), r.ResponseTags...)) {
				asManaged = true
			}
			res = append(res, r)
		}
		if len(res) == 0 {
			return nil, false, errors.New("RunInstances response contains no instances")
		}
		return res, asManaged, nil
	case ct.EventSource == "ec2.amazonaws.com" && ct.EventName == "CreateVolume":
		var resp struct {
			VolumeID string `json:"volumeId"`
			TagSet   []Tag  `json:"tagSet"`
		}
		if err := json.Unmarshal(ct.ResponseElements, &resp); err != nil {
			return nil, false, fmt.Errorf("%w: CreateVolume responseElements: %v", ErrMalformed, err)
		}
		if resp.VolumeID == "" {
			return nil, false, errors.New("CreateVolume response missing volumeId")
		}
		r := base
		r.Kind = "ec2:volume"
		r.ID = resp.VolumeID
		r.ResponseTags = resp.TagSet
		return []Resource{r}, false, nil
	case ct.EventSource == "rds.amazonaws.com" && ct.EventName == "CreateDBInstance":
		var req, resp struct {
			DBInstance struct {
				DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
				DBInstanceArn        string `json:"dBInstanceArn"`
				Tags                 []Tag  `json:"tags"`
			} `json:"dBInstance"`
		}
		if len(ct.RequestParameters) > 0 {
			if err := json.Unmarshal(ct.RequestParameters, &req); err != nil {
				return nil, false, fmt.Errorf("%w: CreateDBInstance requestParameters: %v", ErrMalformed, err)
			}
		}
		if err := json.Unmarshal(ct.ResponseElements, &resp); err != nil {
			return nil, false, fmt.Errorf("%w: CreateDBInstance responseElements: %v", ErrMalformed, err)
		}
		id := resp.DBInstance.DBInstanceIdentifier
		if id == "" {
			return nil, false, errors.New("CreateDBInstance response missing dBInstanceIdentifier")
		}
		r := base
		r.Kind = "rds:dbinstance"
		r.ID = id
		r.RequestTags = req.DBInstance.Tags
		if hasManagedServiceTag(req.DBInstance.Tags) {
			asManaged = true
		}
		return []Resource{r}, asManaged, nil
	}
	return nil, false, fmt.Errorf("%w: no extractor for %s/%s", ErrMalformed, ct.EventSource, ct.EventName)
}

// hasManagedServiceTag reports whether the tag set was produced by a managed
// service whose instances must not be tagged by this pipeline (Auto Scaling,
// EMR, ElasticBeanstalk, etc.).
func hasManagedServiceTag(tags []Tag) bool {
	for _, t := range tags {
		k := strings.ToLower(t.Key)
		if strings.HasPrefix(k, "aws:autoscaling:") ||
			strings.HasPrefix(k, "aws:elasticmapreduce:") ||
			strings.HasPrefix(k, "aws:elasticbeanstalk:") {
			return true
		}
	}
	return false
}
