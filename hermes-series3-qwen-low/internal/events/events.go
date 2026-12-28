// Package events parses EventBridge envelopes carrying CloudTrail "AWS API
// Call via CloudTrail" detail objects for the resource-creating events this
// pipeline governs: ec2:RunInstances, ec2:CreateVolume, rds:CreateDBInstance.
package events

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/example/tag-compliance-pipeline/internal/errs"
	"github.com/example/tag-compliance-pipeline/internal/identity"
)

// Envelope is the EventBridge delivery wrapper.
type Envelope struct {
	Version    string          `json:"version"`
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Resources  []string        `json:"resources"`
	Detail     json.RawMessage `json:"detail"`
}

// Detail is the CloudTrail record inside the envelope.
type Detail struct {
	EventVersion      string                `json:"eventVersion"`
	UserIdentity      identity.UserIdentity `json:"userIdentity"`
	EventName         string                `json:"eventName"`
	AWSRegion         string                `json:"awsRegion"`
	SourceIPAddress   string                `json:"sourceIPAddress"`
	RequestParameters map[string]any        `json:"requestParameters"`
	ResponseElements  json.RawMessage       `json:"responseElements"`
	ReadOnly          *bool                 `json:"readOnly"`
}

// ResourceKind classifies the created resource for tag-target resolution.
type ResourceKind string

const (
	KindInstance   ResourceKind = "instance"
	KindVolume     ResourceKind = "volume"
	KindDBInstance ResourceKind = "dbinstance"
)

// Resource is a single created resource extracted from an event.
type Resource struct {
	Kind ResourceKind
	ID   string
	ARN  string
}

// ParsedEvent is the normalized view the pipeline acts on.
type ParsedEvent struct {
	EventID      string
	Account      string // source account (where the call was made)
	Region       string
	EventName    string
	Caller       identity.Caller
	CreatedBy    string
	Resources    []Resource
	InstanceType string
}

// supported maps event names to the source that emits them.
var supported = map[string]string{
	"RunInstances":     "ec2",
	"CreateVolume":     "ec2",
	"CreateDBInstance": "rds",
}

// Parse decodes and normalizes an EventBridge-wrapped CloudTrail message.
// Malformed input yields *errs.MalformedError. Events for unsupported event
// names or non-CloudTrail detail types yield nil with no error (the caller
// treats them as "not ours" and acks them).
func Parse(raw []byte) (*ParsedEvent, error) {
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &errs.MalformedError{Reason: "envelope is not valid JSON", Err: err}
	}
	if len(env.Detail) == 0 {
		return nil, &errs.MalformedError{Reason: "envelope has no detail"}
	}
	// Only CloudTrail API-call events are supported.
	if env.DetailType != "" && env.DetailType != "AWS API Call via CloudTrail" {
		return nil, nil
	}
	var det Detail
	if err := json.Unmarshal(env.Detail, &det); err != nil {
		return nil, &errs.MalformedError{Reason: "detail is not valid CloudTrail JSON", Err: err}
	}
	if det.EventName == "" {
		return nil, &errs.MalformedError{Reason: "detail has no eventName"}
	}
	svc, ok := supported[det.EventName]
	if !ok {
		return nil, nil // unsupported event type, ack and move on
	}
	// Source sanity: aws.ec2 for EC2 events, aws.rds for RDS.
	expectedSource := "aws." + svc
	if env.Source != "" && env.Source != expectedSource && env.Source != "aws.all" {
		return nil, &errs.MalformedError{
			Reason: fmt.Sprintf("event %s from source %q does not match expected %q", det.EventName, env.Source, expectedSource),
		}
	}
	region := det.AWSRegion
	if region == "" {
		region = env.Region
	}
	if region == "" {
		return nil, &errs.MalformedError{Reason: "no region in detail or envelope"}
	}
	account := env.Account
	if account == "" {
		account = det.UserIdentity.AccountID
	}
	if account == "" {
		return nil, &errs.MalformedError{Reason: "no source account in envelope or userIdentity"}
	}
	caller := identity.Parse(det.UserIdentity)
	createdBy := caller.CreatedBy()
	if createdBy == "unknown" {
		return nil, &errs.MalformedError{Reason: "userIdentity yields no derivable caller"}
	}

	resources, err := extractResources(det)
	if err != nil {
		return nil, err
	}
	if len(resources) == 0 {
		return nil, &errs.MalformedError{Reason: fmt.Sprintf("%s produced no resource IDs", det.EventName)}
	}

	return &ParsedEvent{
		EventID:      env.ID,
		Account:      account,
		Region:       region,
		EventName:    det.EventName,
		Caller:       caller,
		CreatedBy:    createdBy,
		Resources:    resources,
		InstanceType: instanceTypeOf(det),
	}, nil
}

func extractResources(det Detail) ([]Resource, error) {
	switch det.EventName {
	case "RunInstances":
		return runInstancesResources(det)
	case "CreateVolume":
		return createVolumeResources(det)
	case "CreateDBInstance":
		return createDBInstanceResources(det)
	}
	return nil, &errs.MalformedError{Reason: "unreachable: unsupported event " + det.EventName}
}

func runInstancesResources(det Detail) ([]Resource, error) {
	// responseElements.instancesSet.items[].instanceId; one entry per launched
	// instance, so MinCount>1 / MaxCount>1 RunInstances yield many resources.
	var resp struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(det.ResponseElements, &resp); err != nil {
		return nil, &errs.MalformedError{Reason: "RunInstances responseElements malformed", Err: err}
	}
	var out []Resource
	for _, it := range resp.InstancesSet.Items {
		if it.InstanceID == "" {
			continue
		}
		out = append(out, Resource{Kind: KindInstance, ID: it.InstanceID})
	}
	if len(out) == 0 {
		return nil, &errs.MalformedError{Reason: "RunInstances response contains no instanceIds"}
	}
	return out, nil
}

func createVolumeResources(det Detail) ([]Resource, error) {
	var resp struct {
		Volume struct {
			VolumeID string `json:"volumeId"`
		} `json:"volume"`
	}
	if err := json.Unmarshal(det.ResponseElements, &resp); err != nil {
		return nil, &errs.MalformedError{Reason: "CreateVolume responseElements malformed", Err: err}
	}
	if resp.Volume.VolumeID == "" {
		return nil, &errs.MalformedError{Reason: "CreateVolume response has no volumeId"}
	}
	return []Resource{{Kind: KindVolume, ID: resp.Volume.VolumeID}}, nil
}

func createDBInstanceResources(det Detail) ([]Resource, error) {
	var resp struct {
		DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
		DBInstanceArn        string `json:"dBInstanceArn"`
	}
	if err := json.Unmarshal(det.ResponseElements, &resp); err != nil {
		return nil, &errs.MalformedError{Reason: "CreateDBInstance responseElements malformed", Err: err}
	}
	if resp.DBInstanceIdentifier == "" {
		return nil, &errs.MalformedError{Reason: "CreateDBInstance response has no dBInstanceIdentifier"}
	}
	return []Resource{{Kind: KindDBInstance, ID: resp.DBInstanceIdentifier, ARN: resp.DBInstanceArn}}, nil
}

func instanceTypeOf(det Detail) string {
	if det.RequestParameters == nil {
		return ""
	}
	if v, ok := det.RequestParameters["instanceType"].(string); ok {
		return v
	}
	return ""
}

// IsASGManaged reports whether the event indicates an Auto Scaling-managed
// launch, based on signals available inside the CloudTrail event itself:
//
//   - the caller is the autoscaling service or a role chained through it;
//   - the launch used a launch template and the session issuer references
//     auto scaling.
//
// A second, authoritative check happens at tag-application time: instances
// that already carry the aws:autoscaling:groupName tag are skipped by the
// pipeline regardless of what the event said. Tagging ASG-managed instances
// would fight the ASG's own tag propagation, so we leave them alone.
func (p *ParsedEvent) IsASGManaged() bool {
	if p.EventName != "RunInstances" {
		return false
	}
	if p.Caller.Type == "AutoScaling" {
		return true
	}
	if strings.Contains(strings.ToLower(p.Caller.ARN), "aws-auto-scaling") {
		return true
	}
	if p.Caller.Type == "Service" || p.Caller.Type == "System" {
		// Service principals (e.g. elasticloadbalancing, autoscaling) are
		// never human tag targets; skip rather than guess an owner.
		return true
	}
	return false
}
