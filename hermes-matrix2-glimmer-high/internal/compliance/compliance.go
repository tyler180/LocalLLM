// Package compliance parses CloudTrail API events delivered through
// EventBridge, extracts created resources, and plans the required tags.
//
// Tag policy (enforced by PlanTags):
//   - environment: derived from the source account via a configurable
//     dev/qa/prod mapping. Never overwritten when an existing value
//     differs; that is reported as a conflict.
//   - managedby: required, from configuration (default "tag-compliance").
//   - createdby: derived from the CloudTrail caller. For AssumedRole
//     identities the session issuer ARN is used, so a role session does
//     not hide the human/role that assumed it.
//
// Existing non-empty tags are always preserved. A difference between an
// existing value and the desired value is a conflict: the existing value
// is kept and the conflict is reported (logged), not silently overwritten
// and not treated as a retryable failure.
package compliance

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type ResourceKind string

const (
	KindEC2Instance ResourceKind = "ec2-instance"
	KindEBSVolume   ResourceKind = "ebs-volume"
	KindRDSInstance ResourceKind = "rds-instance"
)

// Config is the static compliance configuration.
type Config struct {
	DryRun              bool
	ManagedBy           string
	AccountEnvironments map[string]string // source account ID -> "dev" | "qa" | "prod"
	AllowedRoles        map[string]string // source account ID -> role ARN to assume
	CentralAccountID    string
	MaxAttempts         int
	BaseBackoff         time.Duration
}

var ValidEnvironments = map[string]bool{"dev": true, "qa": true, "prod": true}

// Validate checks the configuration before any event is processed.
func (c Config) Validate() error {
	if c.ManagedBy == "" {
		return errors.New("managedby is required")
	}
	for acct, env := range c.AccountEnvironments {
		if !ValidEnvironments[env] {
			return fmt.Errorf("account %s: invalid environment %q (want dev, qa or prod)", acct, env)
		}
	}
	for acct, arn := range c.AllowedRoles {
		if !strings.HasPrefix(arn, "arn:aws:iam::") || !strings.Contains(arn, ":role/") {
			return fmt.Errorf("account %s: allowed role %q is not an IAM role ARN", acct, arn)
		}
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3 // handled by caller defaulting; keep Validate non-fatal here
	}
	return nil
}

// WithDefaults fills zero-value knobs without mutating the caller's maps.
func (c Config) WithDefaults() Config {
	if c.ManagedBy == "" {
		c.ManagedBy = "tag-compliance"
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.BaseBackoff <= 0 {
		c.BaseBackoff = 100 * time.Millisecond
	}
	if c.AccountEnvironments == nil {
		c.AccountEnvironments = map[string]string{}
	}
	if c.AllowedRoles == nil {
		c.AllowedRoles = map[string]string{}
	}
	return c
}

func (c Config) EnvironmentForAccount(accountID string) (string, error) {
	env, ok := c.AccountEnvironments[accountID]
	if !ok {
		return "", fmt.Errorf("no environment mapping for account %s", accountID)
	}
	if !ValidEnvironments[env] {
		return "", fmt.Errorf("invalid environment %q for account %s", env, accountID)
	}
	return env, nil
}

// AllowedRoleForAccount returns the allowlisted cross-account role for a
// source account, or "" when no cross-account assumption is needed/allowed.
func (c Config) AllowedRoleForAccount(accountID string) string {
	if c.CentralAccountID != "" && accountID == c.CentralAccountID {
		return "" // same account: tag directly, no AssumeRole
	}
	return c.AllowedRoles[accountID]
}

// RequireAllowedRole reports whether tagging in accountID is permitted.
// Same-account (central) tagging is allowed without an entry; any other
// account must have an explicit allowlist entry.
func (c Config) RequireAllowedRole(accountID string) error {
	if c.CentralAccountID != "" && accountID == c.CentralAccountID {
		return nil
	}
	if _, ok := c.AllowedRoles[accountID]; !ok {
		return fmt.Errorf("account %s is not in the cross-account role allowlist", accountID)
	}
	return nil
}

// Resource is one created resource extracted from a CloudTrail event.
type Resource struct {
	Kind         ResourceKind
	ID           string
	ExistingTags map[string]string
}

// Conflict records an existing tag that differs from the desired value.
type Conflict struct {
	Key      string `json:"key"`
	Existing string `json:"existing"`
	Desired  string `json:"desired"`
}

// Event is a parsed CloudTrail event (EventBridge envelope unwrapped).
type Event struct {
	EventID     string
	EventName   string
	EventSource string // e.g. "ec2.amazonaws.com"
	Source      string // e.g. "aws.ec2" (EventBridge source)
	Region      string
	AccountID   string // caller/source account from userIdentity.accountId
	CallerARN   string
	CallerType  string
	InvokedBy   string
	Caller      string // derived createdby value
	Resources   []Resource
	AutoScaling bool
	RawDetail   json.RawMessage
}

// userIdentity mirrors the CloudTrail shape, tolerating missing fields.
type userIdentity struct {
	Type           string `json:"type"`
	AccountID      string `json:"accountId"`
	ARN            string `json:"arn"`
	InvokedBy      string `json:"invokedBy"`
	PrincipalID    string `json:"principalId"`
	SessionContext *struct {
		SessionIssuer *struct {
			ARN       string `json:"arn"`
			AccountID string `json:"accountId"`
			UserName  string `json:"userName"`
		} `json:"sessionIssuer"`
	} `json:"sessionContext"`
}

type cloudTrailDetail struct {
	EventID           string          `json:"eventID"`
	EventName         string          `json:"eventName"`
	EventSource       string          `json:"eventSource"`
	AWSRegion         string          `json:"awsRegion"`
	UserIdentity      userIdentity    `json:"userIdentity"`
	RequestParameters json.RawMessage `json:"requestParameters"`
	ResponseElements  json.RawMessage `json:"responseElements"`
}

// ParseEvent parses an EventBridge-wrapped (or bare) CloudTrail event and
// extracts the created resources. Malformed JSON, missing caller identity,
// or an unsupported event name returns an error; callers should treat
// unsupported events as non-retryable skips, not as processing failures,
// only when ParseEvent reports ErrUnsupportedEvent.
var ErrUnsupportedEvent = errors.New("unsupported event")

// ParseEvent returns (event, nil) on success. For unsupported event names
// it returns (nil, ErrUnsupportedEvent wrapped with the event name).
func ParseEvent(body []byte) (*Event, error) {
	var envelope struct {
		ID     string          `json:"id"`
		Source string          `json:"source"`
		Detail json.RawMessage `json:"detail"`
	}
	detailRaw := body
	var envSource, envID string
	if err := json.Unmarshal(body, &envelope); err == nil && len(envelope.Detail) > 0 {
		detailRaw = envelope.Detail
		envSource = envelope.Source
		envID = envelope.ID
	}

	var d cloudTrailDetail
	if err := json.Unmarshal(detailRaw, &d); err != nil {
		return nil, fmt.Errorf("malformed CloudTrail detail: %w", err)
	}
	if d.EventName == "" {
		return nil, fmt.Errorf("malformed CloudTrail detail: missing eventName")
	}
	if d.AWSRegion == "" {
		return nil, fmt.Errorf("malformed CloudTrail detail: missing awsRegion")
	}
	if d.UserIdentity.AccountID == "" && d.UserIdentity.ARN == "" {
		return nil, fmt.Errorf("malformed CloudTrail detail: missing userIdentity")
	}

	ev := &Event{
		EventID:     d.EventID,
		EventName:   d.EventName,
		EventSource: d.EventSource,
		Source:      envSource,
		Region:      d.AWSRegion,
		AccountID:   d.UserIdentity.AccountID,
		CallerARN:   d.UserIdentity.ARN,
		CallerType:  d.UserIdentity.Type,
		InvokedBy:   d.UserIdentity.InvokedBy,
		RawDetail:   detailRaw,
	}
	// CloudTrail detail carries eventID; fall back to the EventBridge
	// envelope id so de-duplication still works if it is absent.
	if ev.EventID == "" {
		ev.EventID = envID
	}
	// Derive the account from the ARN when accountId is absent.
	if ev.AccountID == "" && ev.CallerARN != "" {
		if parts := strings.Split(ev.CallerARN, ":"); len(parts) >= 5 {
			ev.AccountID = parts[4]
		}
	}
	if ev.AccountID == "" {
		return nil, fmt.Errorf("malformed CloudTrail detail: cannot resolve source account")
	}
	ev.Caller = DeriveCreatedBy(d.UserIdentity)
	ev.AutoScaling = IsAutoScalingManaged(d.UserIdentity)

	switch d.EventName {
	case "RunInstances":
		resources, err := extractRunInstances(d)
		if err != nil {
			return nil, err
		}
		ev.Resources = resources
	case "CreateVolume":
		resources, err := extractCreateVolume(d)
		if err != nil {
			return nil, err
		}
		ev.Resources = resources
	case "CreateDBInstance":
		resources, err := extractCreateDBInstance(d)
		if err != nil {
			return nil, err
		}
		ev.Resources = resources
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedEvent, d.EventName)
	}
	if len(ev.Resources) == 0 {
		// A create event with no identifiable resource is malformed for
		// our purposes; it cannot be tagged and retrying will not help.
		return nil, fmt.Errorf("no created resource found in %s event %s", d.EventName, d.EventID)
	}
	return ev, nil
}

// DeriveCreatedBy returns the identity to record as createdby.
// AssumedRole sessions resolve to the session issuer (the role/user that
// assumed the role), not the ephemeral session ARN.
func DeriveCreatedBy(ui userIdentity) string {
	if ui.SessionContext != nil && ui.SessionContext.SessionIssuer != nil && ui.SessionContext.SessionIssuer.ARN != "" {
		return ui.SessionContext.SessionIssuer.ARN
	}
	if ui.ARN != "" {
		return ui.ARN
	}
	if ui.AccountID != "" {
		return "account:" + ui.AccountID
	}
	return ""
}

// IsAutoScalingManaged reports whether the call was made by Auto Scaling,
// whose instance/volume tagging is owned by the launch template / ASG.
func IsAutoScalingManaged(ui userIdentity) bool {
	if ui.InvokedBy == "autoscaling.amazonaws.com" {
		return true
	}
	for _, candidate := range []string{ui.ARN, ui.PrincipalID} {
		if candidate == "" {
			continue
		}
		if strings.Contains(candidate, "aws-service-role/autoscaling") ||
			strings.Contains(candidate, ":autoscaling:") ||
			strings.Contains(candidate, "/autoscaling/") {
			return true
		}
	}
	if ui.SessionContext != nil && ui.SessionContext.SessionIssuer != nil {
		arn := ui.SessionContext.SessionIssuer.ARN
		if strings.Contains(arn, "aws-service-role/autoscaling") || strings.Contains(arn, ":autoscaling:") {
			return true
		}
	}
	return false
}

// PlanTags computes the tags to apply for one resource.
// Existing non-empty tags are preserved; differences from the desired
// values are returned as conflicts instead of being overwritten.
// The returned map only contains keys that are missing or empty.
func PlanTags(cfg Config, existing map[string]string, accountID, createdBy string) (map[string]string, []Conflict, error) {
	if createdBy == "" {
		return nil, nil, fmt.Errorf("cannot derive createdby from caller identity")
	}
	env, err := cfg.EnvironmentForAccount(accountID)
	if err != nil {
		return nil, nil, err
	}
	desired := map[string]string{
		"environment": env,
		"managedby":   cfg.ManagedBy,
		"createdby":   createdBy,
	}
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	toApply := map[string]string{}
	var conflicts []Conflict
	for _, k := range keys {
		if v, ok := existing[k]; ok && v != "" {
			if v != desired[k] {
				conflicts = append(conflicts, Conflict{Key: k, Existing: v, Desired: desired[k]})
			}
			continue // preserve
		}
		toApply[k] = desired[k]
	}
	return toApply, conflicts, nil
}

// --- resource extraction helpers ---

func decodeObject(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("malformed JSON object: %w", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// asList normalises the many CloudTrail shapes: a bare array, or an
// object with an "items" array.
func asList(v any) []any {
	switch t := v.(type) {
	case []any:
		return t
	case map[string]any:
		if items, ok := t["items"].([]any); ok {
			return items
		}
	}
	return nil
}

func stringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func nestedObject(m map[string]any, key string) map[string]any {
	if inner, ok := m[key].(map[string]any); ok {
		return inner
	}
	return nil
}

// tagsFromList converts [{Key,Value}] (any casing) into a map.
func tagsFromList(v any) map[string]string {
	out := map[string]string{}
	for _, item := range asList(v) {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		k := stringField(entry, "Key", "key")
		val := stringField(entry, "Value", "value")
		if k != "" {
			out[k] = val
		}
	}
	return out
}

// tagsForResourceType finds TagSpecifications entries for resourceType
// ("instance", "volume", ...) and returns their tags.
func tagsForResourceType(req map[string]any, resourceType string) map[string]string {
	// Direct array form.
	if specs, ok := req["TagSpecifications"]; ok {
		for _, spec := range asList(specs) {
			entry, ok := spec.(map[string]any)
			if !ok {
				continue
			}
			if stringField(entry, "ResourceType", "resourceType") == resourceType {
				if tags := tagsFromList(entry["Tags"]); len(tags) > 0 {
					return tags
				}
			}
		}
	}
	// Wrapped form: TagSpecificationsSet / TagSpecificationsSet.items
	for _, wrapperKey := range []string{"TagSpecificationsSet", "TagSpecifications"} {
		if wrapper, ok := req[wrapperKey].(map[string]any); ok {
			for _, spec := range asList(wrapper["items"]) {
				entry, ok := spec.(map[string]any)
				if !ok {
					continue
				}
				if stringField(entry, "ResourceType", "resourceType") == resourceType {
					if tags := tagsFromList(entry["Tags"]); len(tags) > 0 {
						return tags
					}
				}
			}
		}
	}
	return map[string]string{}
}

func extractRunInstances(d cloudTrailDetail) ([]Resource, error) {
	resp, err := decodeObject(d.ResponseElements)
	if err != nil {
		return nil, err
	}
	req, err := decodeObject(d.RequestParameters)
	if err != nil {
		return nil, err
	}
	var instanceIDs []string
	if set, ok := resp["instancesSet"]; ok {
		for _, item := range asList(set) {
			if entry, ok := item.(map[string]any); ok {
				if id := stringField(entry, "instanceId", "instanceID"); id != "" {
					instanceIDs = append(instanceIDs, id)
				}
			}
		}
	}
	if len(instanceIDs) == 0 {
		return nil, fmt.Errorf("RunInstances event %s: no instanceId in responseElements", d.EventID)
	}
	existing := tagsForResourceType(req, "instance")
	resources := make([]Resource, 0, len(instanceIDs))
	for _, id := range instanceIDs {
		resources = append(resources, Resource{Kind: KindEC2Instance, ID: id, ExistingTags: copyMap(existing)})
	}
	return resources, nil
}

func extractCreateVolume(d cloudTrailDetail) ([]Resource, error) {
	resp, err := decodeObject(d.ResponseElements)
	if err != nil {
		return nil, err
	}
	req, err := decodeObject(d.RequestParameters)
	if err != nil {
		return nil, err
	}
	volumeID := stringField(resp, "volumeId", "volumeID")
	if volumeID == "" {
		if vol := nestedObject(resp, "volume"); vol != nil {
			volumeID = stringField(vol, "volumeId", "volumeID")
		}
	}
	if volumeID == "" {
		return nil, fmt.Errorf("CreateVolume event %s: no volumeId in responseElements", d.EventID)
	}
	return []Resource{{Kind: KindEBSVolume, ID: volumeID, ExistingTags: tagsForResourceType(req, "volume")}}, nil
}

func extractCreateDBInstance(d cloudTrailDetail) ([]Resource, error) {
	resp, err := decodeObject(d.ResponseElements)
	if err != nil {
		return nil, err
	}
	req, err := decodeObject(d.RequestParameters)
	if err != nil {
		return nil, err
	}
	identifier := stringField(resp, "DBInstanceIdentifier", "dbInstanceIdentifier")
	if identifier == "" {
		if db := nestedObject(resp, "DBInstance"); db != nil {
			identifier = stringField(db, "DBInstanceIdentifier", "dbInstanceIdentifier")
		}
	}
	if identifier == "" {
		identifier = stringField(req, "DBInstanceIdentifier", "dbInstanceIdentifier")
	}
	if identifier == "" {
		return nil, fmt.Errorf("CreateDBInstance event %s: no DBInstanceIdentifier found", d.EventID)
	}
	existing := map[string]string{}
	if tags, ok := req["Tags"]; ok {
		existing = tagsFromList(tags)
	}
	if len(existing) == 0 {
		if tags, ok := req["TagSpecifications"]; ok {
			_ = tags
		}
	}
	return []Resource{{Kind: KindRDSInstance, ID: identifier, ExistingTags: existing}}, nil
}

func copyMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
