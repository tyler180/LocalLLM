// Package events parses EventBridge-delivered CloudTrail events into the
// normalized model.Event type used by the tag compliance pipeline.
//
// The pipeline consumes messages from an SQS queue fed by an EventBridge
// rule that selects "AWS API Call via CloudTrail" events for the resource
// creation APIs it enforces (EC2 RunInstances / CreateVolume and RDS
// CreateDBInstance). Parsing is defensive: CloudTrail shapes vary slightly
// between services and over time, so optional members are matched
// case-insensitively (encoding/json behavior) and missing members are
// tolerated where the pipeline can still make a decision.
package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/example/tag-compliance-pipeline/internal/model"
)

// Sentinel errors returned by Parse. Callers use errors.Is to decide whether
// a message should be acknowledged permanently (malformed) or skipped as not
// relevant (unsupported).
var (
	// ErrMalformed means the body is not a usable EventBridge/CloudTrail
	// message. Redelivery cannot fix it.
	ErrMalformed = errors.New("malformed event")
	// ErrUnsupported means the message is well-formed but describes an event
	// the pipeline does not enforce tags on.
	ErrUnsupported = errors.New("unsupported event")
)

const cloudTrailDetailType = "AWS API Call via CloudTrail"

// supportedEvents are the CloudTrail event names the pipeline enforces.
var supportedEvents = map[string]bool{
	"RunInstances":     true,
	"CreateVolume":     true,
	"CreateDBInstance": true,
}

// envelope is the EventBridge delivery wrapper.
type envelope struct {
	ID         string          `json:"id"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Account    string          `json:"account"`
	Time       string          `json:"time"`
	Region     string          `json:"region"`
	Detail     json.RawMessage `json:"detail"`
}

// cloudTrailDetail is the subset of the CloudTrail event the pipeline needs.
type cloudTrailDetail struct {
	EventID            string          `json:"eventID"`
	EventName          string          `json:"eventName"`
	EventSource        string          `json:"eventSource"`
	AWSRegion          string          `json:"awsRegion"`
	EventTime          string          `json:"eventTime"`
	RecipientAccountID string          `json:"recipientAccountId"`
	ErrorCode          string          `json:"errorCode"`
	ErrorMessage       string          `json:"errorMessage"`
	UserIdentity       userIdentity    `json:"userIdentity"`
	RequestParameters  json.RawMessage `json:"requestParameters"`
	ResponseElements   json.RawMessage `json:"responseElements"`
}

type userIdentity struct {
	Type           string `json:"type"`
	ARN            string `json:"arn"`
	AccountID      string `json:"accountId"`
	AccessKeyID    string `json:"accessKeyId"`
	SessionContext *struct {
		SessionIssuer *struct {
			ARN string `json:"arn"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

// tagKV matches tag items in both CloudTrail renderings: requestParameters
// uses "Key"/"Value" while responseElements tagSet items use "key"/"value".
type tagKV struct {
	Key   string
	Value string
}

func (t *tagKV) UnmarshalJSON(data []byte) error {
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	for k, v := range m {
		switch strings.ToLower(k) {
		case "key":
			t.Key = v
		case "value":
			t.Value = v
		}
	}
	return nil
}

type tagSpec struct {
	ResourceType string  `json:"resourceType"`
	Tags         []tagKV `json:"tags"`
}

// Parse decodes an SQS message body (an EventBridge event wrapping a
// CloudTrail API call) into a normalized model.Event.
func Parse(body []byte) (model.Event, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return model.Event{}, fmt.Errorf("%w: empty body", ErrMalformed)
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return model.Event{}, fmt.Errorf("%w: envelope: %v", ErrMalformed, err)
	}
	if env.DetailType != cloudTrailDetailType {
		return model.Event{}, fmt.Errorf("%w: detail-type %q", ErrUnsupported, env.DetailType)
	}
	if len(env.Detail) == 0 {
		return model.Event{}, fmt.Errorf("%w: envelope has no detail", ErrMalformed)
	}
	var det cloudTrailDetail
	if err := json.Unmarshal(env.Detail, &det); err != nil {
		return model.Event{}, fmt.Errorf("%w: detail: %v", ErrMalformed, err)
	}
	if det.EventName == "" {
		return model.Event{}, fmt.Errorf("%w: detail has no eventName", ErrMalformed)
	}
	if !supportedEvents[det.EventName] {
		return model.Event{}, fmt.Errorf("%w: eventName %q", ErrUnsupported, det.EventName)
	}

	evt := model.Event{
		EnvelopeID:       env.ID,
		EventID:          det.EventID,
		EventName:        det.EventName,
		EventSource:      det.EventSource,
		Region:           firstNonEmpty(det.AWSRegion, env.Region),
		SourceAccount:    resolveSourceAccount(det, env),
		RecipientAccount: det.RecipientAccountID,
		ErrorCode:        det.ErrorCode,
		Caller: model.Caller{
			Type:         det.UserIdentity.Type,
			PrincipalARN: det.UserIdentity.ARN,
			AccountID:    det.UserIdentity.AccountID,
			AccessKeyID:  det.UserIdentity.AccessKeyID,
		},
	}
	if det.UserIdentity.SessionContext != nil && det.UserIdentity.SessionContext.SessionIssuer != nil {
		evt.Caller.SessionIssuerARN = det.UserIdentity.SessionContext.SessionIssuer.ARN
	}
	if det.EventTime != "" {
		if ts, err := time.Parse(time.RFC3339, det.EventTime); err == nil {
			evt.EventTime = ts
		}
	}

	// A failed API call created no resources; surface the error code and let
	// the pipeline acknowledge the message without tagging.
	if evt.ErrorCode != "" {
		return evt, nil
	}

	resources, requestTags, err := extractResources(det)
	if err != nil {
		return model.Event{}, err
	}
	evt.Resources = resources
	evt.RequestTags = requestTags
	return evt, nil
}

// extractResources pulls the created resource IDs and request-supplied tags
// out of the event's request/response elements.
func extractResources(det cloudTrailDetail) ([]model.Resource, map[string]string, error) {
	switch det.EventName {
	case "RunInstances":
		return runInstances(det)
	case "CreateVolume":
		return createVolume(det)
	case "CreateDBInstance":
		return createDBInstance(det)
	default:
		return nil, nil, fmt.Errorf("%w: eventName %q", ErrUnsupported, det.EventName)
	}
}

func runInstances(det cloudTrailDetail) ([]model.Resource, map[string]string, error) {
	var req struct {
		TagSpecifications []tagSpec `json:"tagSpecifications"`
	}
	// Request parameter shapes are best-effort: a malformed request block
	// must not lose the resource IDs from the response.
	_ = json.Unmarshal(det.RequestParameters, &req)
	reqTags := mergeTagSpecs(req.TagSpecifications)

	var resp struct {
		InstancesSet struct {
			Items []struct {
				InstanceID string `json:"instanceId"`
				TagSet     struct {
					Items []tagKV `json:"items"`
				} `json:"tagSet"`
			} `json:"items"`
		} `json:"instancesSet"`
	}
	if err := json.Unmarshal(det.ResponseElements, &resp); err != nil {
		return nil, nil, fmt.Errorf("%w: RunInstances responseElements: %v", ErrMalformed, err)
	}

	var resources []model.Resource
	for _, item := range resp.InstancesSet.Items {
		if item.InstanceID == "" {
			continue
		}
		tags := mergeTags(kvTags(item.TagSet.Items), reqTags)
		resources = append(resources, model.Resource{
			Type: model.ResourceInstance,
			ID:   item.InstanceID,
			Tags: tags,
		})
	}
	return resources, reqTags, nil
}

func createVolume(det cloudTrailDetail) ([]model.Resource, map[string]string, error) {
	var req struct {
		TagSpecifications []tagSpec `json:"tagSpecifications"`
	}
	_ = json.Unmarshal(det.RequestParameters, &req)
	reqTags := mergeTagSpecs(req.TagSpecifications)

	var resp struct {
		VolumeID string `json:"volumeId"`
	}
	if err := json.Unmarshal(det.ResponseElements, &resp); err != nil {
		return nil, nil, fmt.Errorf("%w: CreateVolume responseElements: %v", ErrMalformed, err)
	}
	if resp.VolumeID == "" {
		return nil, reqTags, nil
	}
	return []model.Resource{{
		Type: model.ResourceVolume,
		ID:   resp.VolumeID,
		Tags: mergeTags(reqTags, nil),
	}}, reqTags, nil
}

func createDBInstance(det cloudTrailDetail) ([]model.Resource, map[string]string, error) {
	var req struct {
		Tags []tagKV `json:"tags"`
	}
	_ = json.Unmarshal(det.RequestParameters, &req)
	reqTags := tagsMap(req.Tags)

	var resp struct {
		DBInstance struct {
			DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
			DBInstanceARN        string `json:"dBInstanceArn"`
		} `json:"dBInstance"`
	}
	if err := json.Unmarshal(det.ResponseElements, &resp); err != nil {
		return nil, nil, fmt.Errorf("%w: CreateDBInstance responseElements: %v", ErrMalformed, err)
	}
	if resp.DBInstance.DBInstanceIdentifier == "" {
		return nil, reqTags, nil
	}
	return []model.Resource{{
		Type: model.ResourceDBInstance,
		ID:   resp.DBInstance.DBInstanceIdentifier,
		ARN:  resp.DBInstance.DBInstanceARN,
		Tags: mergeTags(reqTags, nil),
	}}, reqTags, nil
}

// resolveSourceAccount determines which account owns the created resources.
//
// Preference order:
//  1. recipientAccountId — the account that received the API call, i.e. the
//     account the resources were created in (reliable for org-trail events
//     aggregated into a central account);
//  2. the account in userIdentity.arn / accountId — the account of the
//     principal, which owns the resource for same-account calls;
//  3. the EventBridge envelope account as a last resort.
func resolveSourceAccount(det cloudTrailDetail, env envelope) string {
	if det.RecipientAccountID != "" {
		return det.RecipientAccountID
	}
	if acct := accountFromARN(det.UserIdentity.ARN); acct != "" {
		return acct
	}
	if det.UserIdentity.AccountID != "" {
		return det.UserIdentity.AccountID
	}
	return env.Account
}

func accountFromARN(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 5 {
		return ""
	}
	return parts[4]
}

func mergeTagSpecs(specs []tagSpec) map[string]string {
	out := map[string]string{}
	for _, spec := range specs {
		for _, kv := range spec.Tags {
			if kv.Key != "" {
				out[kv.Key] = kv.Value
			}
		}
	}
	return out
}

func kvTags(items []tagKV) map[string]string {
	out := map[string]string{}
	for _, kv := range items {
		if kv.Key != "" {
			out[kv.Key] = kv.Value
		}
	}
	return out
}

func tagsMap(items []tagKV) map[string]string { return kvTags(items) }

func mergeTags(base, override map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
