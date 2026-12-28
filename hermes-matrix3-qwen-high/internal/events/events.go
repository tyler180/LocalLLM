// Package events parses EventBridge-wrapped CloudTrail "AWS API Call" events
// and extracts the resources that were created by the call so that a tag
// compliance pipeline can enforce tagging policy on them.
//
// Supported events:
//
//	ec2.amazonaws.com RunInstances    (one or more instances)
//	ec2.amazonaws.com CreateVolume    (one EBS volume)
//	rds.amazonaws.com CreateDBInstance (one RDS instance, identified by ARN)
//
// The package is pure parsing: it never contacts AWS.
package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sentinel errors returned by Parse.
var (
	// ErrMalformed indicates the message body could not be understood: not
	// JSON, missing required fields, or a supported event with no created
	// resources in its response. Malformed messages are never retried by the
	// pipeline; they fail the batch item so they land on the DLQ for review.
	ErrMalformed = errors.New("malformed event")
	// ErrUnsupported indicates a well-formed event for an API call the
	// pipeline does not handle (e.g. DescribeInstances).
	ErrUnsupported = errors.New("unsupported event")
)

// ResourceType identifies the kind of cloud resource created by an event.
type ResourceType string

const (
	ResourceInstance   ResourceType = "instance"    // EC2 instance (RunInstances)
	ResourceVolume     ResourceType = "volume"      // EBS volume (CreateVolume)
	ResourceDBInstance ResourceType = "db-instance" // RDS instance (CreateDBInstance)
)

// Tag is a single key/value tag pair, normalized across EC2 and RDS shapes.
type Tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Caller describes who made the API call, derived from the CloudTrail
// userIdentity block. Assumed-role sessions are resolved to the role and
// session so createdby can be derived even for cross-account calls.
type Caller struct {
	Type         string // IAMUser, AssumedRole, Root, Service, ...
	PrincipalARN string
	AccountID    string
	SessionName  string
	RoleName     string
	IssuerARN    string // account/identity that assumed the role, when known
	InvokedBy    string // service principal, for service-invoked calls
}

// CreatedBy derives a stable, human-readable "createdby" tag value from the
// caller identity. Examples:
//
//	iam-user/alice
//	assumed-role/deploy-role/session-123
//	service/cloudformation.amazonaws.com
//	root
//
// The result is truncated to the AWS tag value limit (256 characters).
func (c Caller) CreatedBy() string {
	if c.InvokedBy != "" {
		return truncate("service/"+c.InvokedBy, 256)
	}
	switch c.Type {
	case "AssumedRole":
		switch {
		case c.RoleName != "" && c.SessionName != "":
			return truncate(fmt.Sprintf("assumed-role/%s/%s", c.RoleName, c.SessionName), 256)
		case c.RoleName != "":
			return truncate("assumed-role/"+c.RoleName, 256)
		case c.PrincipalARN != "":
			return truncate(c.PrincipalARN, 256)
		}
	case "IAMUser":
		if name := arnResourceName(c.PrincipalARN, "user"); name != "" {
			return truncate("iam-user/"+name, 256)
		}
		if c.PrincipalARN != "" {
			return truncate(c.PrincipalARN, 256)
		}
	case "Root":
		return "root"
	}
	if c.PrincipalARN != "" {
		return truncate(c.PrincipalARN, 256)
	}
	if c.AccountID != "" {
		return truncate("account/"+c.AccountID, 256)
	}
	return "unknown"
}

// Resource is a single created resource extracted from an event.
type Resource struct {
	Type          ResourceType
	ID            string // i-..., vol-..., or the RDS ARN (globally unique)
	Region        string
	AccountID     string
	Caller        Caller
	RequestedTags []Tag // tags the caller attached at creation time
}

// Event is a normalized EventBridge/CloudTrail event.
type Event struct {
	ID          string
	DetailType  string
	Source      string
	AccountID   string
	Region      string
	Time        time.Time
	EventName   string
	EventSource string
	Resources   []Resource
}

// Parse decodes an EventBridge envelope wrapping a CloudTrail event and
// returns the created resources. It returns ErrMalformed for unusable input
// and ErrUnsupported for well-formed events about APIs we do not handle.
func Parse(body []byte) (*Event, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, fmt.Errorf("%w: empty message body", ErrMalformed)
	}

	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: envelope: %v", ErrMalformed, err)
	}
	if len(env.Detail) == 0 || string(env.Detail) == "null" {
		return nil, fmt.Errorf("%w: envelope %q has no detail", ErrMalformed, env.ID)
	}

	var ct cloudTrailEvent
	if err := json.Unmarshal(env.Detail, &ct); err != nil {
		return nil, fmt.Errorf("%w: detail: %v", ErrMalformed, err)
	}
	if ct.EventName == "" {
		return nil, fmt.Errorf("%w: detail has no eventName", ErrMalformed)
	}

	account := firstNonEmpty(env.Account, ct.UserIdentity.AccountID, accountFromARN(ct.UserIdentity.ARN))
	region := firstNonEmpty(ct.AWSRegion, env.Region)

	resources, err := extractResources(&ct, account, region)
	if err != nil {
		return nil, err
	}

	ev := &Event{
		ID:          env.ID,
		DetailType:  env.DetailType,
		Source:      env.Source,
		AccountID:   account,
		Region:      region,
		EventName:   ct.EventName,
		EventSource: ct.EventSource,
		Resources:   resources,
	}
	if t, err := time.Parse(time.RFC3339, env.Time); err == nil {
		ev.Time = t
	}
	return ev, nil
}

func extractResources(ct *cloudTrailEvent, account, region string) ([]Resource, error) {
	switch ct.EventName {
	case "RunInstances":
		ids := parseRunInstancesResponse(ct.ResponseElements)
		if len(ids) == 0 {
			return nil, fmt.Errorf("%w: RunInstances response contains no instance IDs", ErrMalformed)
		}
		tags := parseTagSpecifications(ct.RequestParameters)
		res := make([]Resource, 0, len(ids))
		for _, id := range ids {
			res = append(res, Resource{
				Type:          ResourceInstance,
				ID:            id,
				Region:        region,
				AccountID:     account,
				Caller:        ct.caller(),
				RequestedTags: tags,
			})
		}
		return res, nil

	case "CreateVolume":
		id := parseCreateVolumeResponse(ct.ResponseElements)
		if id == "" {
			return nil, fmt.Errorf("%w: CreateVolume response contains no volumeId", ErrMalformed)
		}
		return []Resource{{
			Type:          ResourceVolume,
			ID:            id,
			Region:        region,
			AccountID:     account,
			Caller:        ct.caller(),
			RequestedTags: parseTagSpecifications(ct.RequestParameters),
		}}, nil

	case "CreateDBInstance":
		arn, identifier := parseCreateDBInstanceResponse(ct.ResponseElements)
		id := arn
		if id == "" {
			id = identifier
		}
		if id == "" {
			return nil, fmt.Errorf("%w: CreateDBInstance response contains no dbInstanceArn or identifier", ErrMalformed)
		}
		resRegion, resAccount := region, account
		if arn != "" {
			if parts, ok := parseARN(arn); ok {
				if parts.Region != "" {
					resRegion = parts.Region
				}
				if parts.Account != "" {
					resAccount = parts.Account
				}
			}
		}
		return []Resource{{
			Type:          ResourceDBInstance,
			ID:            id,
			Region:        resRegion,
			AccountID:     resAccount,
			Caller:        ct.caller(),
			RequestedTags: parseRDSRequestTags(ct.RequestParameters),
		}}, nil

	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupported, ct.EventName)
	}
}

// ---------------------------------------------------------------------------
// Wire formats
// ---------------------------------------------------------------------------

type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Detail     json.RawMessage `json:"detail"`
}

type cloudTrailEvent struct {
	EventName         string          `json:"eventName"`
	EventSource       string          `json:"eventSource"`
	AWSRegion         string          `json:"awsRegion"`
	EventTime         string          `json:"eventTime"`
	EventID           string          `json:"eventID"`
	InvokedBy         string          `json:"invokedBy"`
	UserIdentity      userIDentity    `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
}

func (ct *cloudTrailEvent) caller() Caller {
	c := Caller{
		Type:         ct.UserIdentity.Type,
		PrincipalARN: ct.UserIdentity.ARN,
		AccountID:    firstNonEmpty(ct.UserIdentity.AccountID, accountFromARN(ct.UserIdentity.ARN)),
		InvokedBy:    firstNonEmpty(ct.InvokedBy, ct.UserIdentity.InvokedBy),
	}
	if ct.UserIdentity.SessionContext != nil {
		ctx := ct.UserIdentity.SessionContext
		c.SessionName = sessionFromARN(ctx.ARN)
		if ctx.SessionIssuer != nil {
			c.IssuerARN = ctx.SessionIssuer.ARN
		}
	}
	if ct.UserIdentity.Type == "AssumedRole" {
		c.RoleName = roleNameFromARN(ct.UserIdentity.ARN)
		if c.SessionName == "" {
			c.SessionName = sessionFromARN(ct.UserIdentity.ARN)
		}
	}
	return c
}

type userIDentity struct {
	Type           string          `json:"type"`
	PrincipalID    string          `json:"principalId"`
	ARN            string          `json:"arn"`
	AccountID      string          `json:"accountId"`
	InvokedBy      string          `json:"invokedBy"`
	SessionContext *sessionContext `json:"sessionContext"`
}

type sessionContext struct {
	ARN              string         `json:"arn"`
	MFAAuthenticated string         `json:"mfaAuthenticated"`
	SessionIssuer    *sessionIssuer `json:"sessionIssuer"`
}

type sessionIssuer struct {
	Type      string `json:"type"`
	ARN       string `json:"arn"`
	AccountID string `json:"accountId"`
}

type tagSpec struct {
	ResourceType string `json:"resourceType"`
	Tags         []Tag  `json:"tags"`
}

type ec2TagRequest struct {
	TagSpecifications  []tagSpec `json:"tagSpecifications"`
	TagSpecifications2 []tagSpec `json:"TagSpecifications"`
}

type rdsTagRequest struct {
	Tags  []Tag `json:"tags"`
	Tags2 []Tag `json:"Tags"`
}

// ---------------------------------------------------------------------------
// Response parsers
// ---------------------------------------------------------------------------

type runInstancesResponse struct {
	InstancesSet struct {
		Items []struct {
			InstanceID string `json:"instanceId"`
		} `json:"items"`
	} `json:"instancesSet"`
}

func parseRunInstancesResponse(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var resp runInstancesResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil
	}
	ids := make([]string, 0, len(resp.InstancesSet.Items))
	for _, item := range resp.InstancesSet.Items {
		if item.InstanceID != "" {
			ids = append(ids, item.InstanceID)
		}
	}
	return ids
}

type createVolumeResponse struct {
	VolumeID string `json:"volumeId"`
}

func parseCreateVolumeResponse(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var resp createVolumeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return ""
	}
	return resp.VolumeID
}

type createDBInstanceResponse struct {
	DBInstance struct {
		DBInstanceARN        string `json:"dbInstanceArn"`
		DBInstanceIdentifier string `json:"dbInstanceIdentifier"`
	} `json:"dbInstance"`
	DBInstanceARN        string `json:"dBInstanceArn"`
	DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
}

func parseCreateDBInstanceResponse(raw json.RawMessage) (arn, identifier string) {
	if len(raw) == 0 {
		return "", ""
	}
	var resp createDBInstanceResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", ""
	}
	arn = resp.DBInstance.DBInstanceARN
	if arn == "" {
		arn = resp.DBInstanceARN
	}
	identifier = resp.DBInstance.DBInstanceIdentifier
	if identifier == "" {
		identifier = resp.DBInstanceIdentifier
	}
	return arn, identifier
}

func parseTagSpecifications(raw json.RawMessage) []Tag {
	if len(raw) == 0 {
		return nil
	}
	var req ec2TagRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil
	}
	specs := req.TagSpecifications
	if len(specs) == 0 {
		specs = req.TagSpecifications2
	}
	var tags []Tag
	for _, spec := range specs {
		tags = append(tags, spec.Tags...)
	}
	return tags
}

func parseRDSRequestTags(raw json.RawMessage) []Tag {
	if len(raw) == 0 {
		return nil
	}
	var req rdsTagRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil
	}
	if len(req.Tags) > 0 {
		return req.Tags
	}
	return req.Tags2
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// arnParts holds the sections of an ARN we care about.
type arnParts struct {
	Partition string
	Service   string
	Region    string
	Account   string
	Resource  string // everything after the account, e.g. "user/alice"
}

func parseARN(s string) (arnParts, bool) {
	parts := strings.SplitN(s, ":", 6)
	if len(parts) < 6 || parts[0] == "" {
		return arnParts{}, false
	}
	// arn:partition:service:region:account:resource
	return arnParts{
		Partition: parts[0],
		Service:   parts[2],
		Region:    parts[3],
		Account:   parts[4],
		Resource:  parts[5],
	}, true
}

func accountFromARN(s string) string {
	if parts, ok := parseARN(s); ok {
		return parts.Account
	}
	return ""
}

// arnResourceName returns the named segment of an IAM-style ARN, e.g.
// arnResourceName("arn:aws:iam::123:user/alice", "user") == "alice".
func arnResourceName(arn, segment string) string {
	parts, ok := parseARN(arn)
	if !ok {
		return ""
	}
	fields := strings.SplitN(parts.Resource, "/", 2)
	if len(fields) == 2 && fields[0] == segment {
		return fields[1]
	}
	return ""
}

// roleNameFromARN extracts the role name from an sts assumed-role ARN:
// arn:aws:sts::123456789012:assumed-role/my-role/session-name -> my-role
func roleNameFromARN(arn string) string {
	parts, ok := parseARN(arn)
	if !ok || parts.Service != "sts" {
		return ""
	}
	rest := parts.Resource // "assumed-role/RoleName/SessionName"
	fields := strings.SplitN(rest, "/", 3)
	if len(fields) >= 2 && fields[0] == "assumed-role" {
		return fields[1]
	}
	return ""
}

// sessionFromARN extracts the session name from an sts assumed-role ARN.
func sessionFromARN(arn string) string {
	parts, ok := parseARN(arn)
	if !ok || parts.Service != "sts" {
		return ""
	}
	fields := strings.SplitN(parts.Resource, "/", 3)
	if len(fields) >= 3 && fields[0] == "assumed-role" {
		return fields[2]
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
