// Package tagger extracts the resources affected by a CloudTrail event, derives
// the desired managed tags, and computes a TagChange describing exactly what
// would be written. It performs no I/O, so it is fully unit-testable.
package tagger

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nousresearch/tag-compliance/internal/config"
	"github.com/nousresearch/tag-compliance/internal/model"
)

// Tagger turns a CloudTrail event into a slice of per-resource tag decisions.
type Tagger struct {
	cfg *config.Config
}

// New constructs a Tagger bound to the supplied configuration.
func New(cfg *config.Config) *Tagger { return &Tagger{cfg: cfg} }

// ExtractResources parses the event and returns the AWS resources it created.
// EventSource is one of ec2/ec2 (volumes)/rds; the function returns an error for
// unsupported events so callers can skip them cleanly.
func (t *Tagger) ExtractResources(evt *model.CloudTrailEvent, eventID string) ([]model.Resource, error) {
	switch evt.EventSource {
	case "ec2.amazonaws.com":
		switch evt.EventName {
		case model.EventRunInstances:
			return extractRunInstances(evt)
		case model.EventCreateVolume:
			return extractCreateVolume(evt)
		default:
			return nil, fmt.Errorf("unsupported ec2 event %q", evt.EventName)
		}
	case "rds.amazonaws.com":
		if evt.EventName == model.EventCreateDBInstance {
			return extractCreateDBInstance(evt)
		}
		return nil, fmt.Errorf("unsupported rds event %q", evt.EventName)
	default:
		return nil, fmt.Errorf("unsupported event source %q", evt.EventSource)
	}
}

// Decide computes the tag change for a single resource, reading its existing
// tags via the supplied lookup. existing may be nil for a dry-run that cannot
// reach the API; in that case only the desired tags are reported.
type Lookup func(ref model.ResourceRef) (map[string]string, error)

// Decide builds the TagChange for one resource.
func (t *Tagger) Decide(res model.Resource, existing map[string]string, dryRun bool) model.TagChange {
	ch := model.TagChange{
		ResourceID: res.ID,
		Service:    res.Service,
		Account:    res.Account,
		Region:     res.Region,
		Existing:   existing,
		DryRun:     dryRun,
		Preserve:   map[string]string{},
		Apply:      map[string]string{},
	}

	// Preserve every existing tag that is not one of the managed keys.
	for k, v := range existing {
		if isManagedKey(k) {
			continue
		}
		ch.Preserve[k] = v
	}

	// Environment.
	env, ok := t.cfg.EnvironmentLabel(res.Account)
	if !ok {
		ch.Outcome = model.OutcomeViolation
		ch.Reasons = append(ch.Reasons, fmt.Sprintf("no environment mapping for account %s", res.Account))
		return ch
	}
	ch.Environment = env

	desired := map[string]string{
		config.TagKeyEnvironment: env,
		config.TagKeyCreatedBy:   deriveCreatedBy(res),
		config.TagKeyManagedBy:   t.cfg.Owner(res.Account),
	}

	// Require createdby and managedby to be non-empty; otherwise it is a violation.
	for _, k := range []string{config.TagKeyCreatedBy, config.TagKeyManagedBy} {
		if strings.TrimSpace(desired[k]) == "" {
			ch.Outcome = model.OutcomeViolation
			ch.Reasons = append(ch.Reasons, fmt.Sprintf("could not derive %s", k))
			return ch
		}
	}

	// Detect conflicts against existing managed tags.
	conflicts := []model.Conflict{}
	for _, k := range t.cfg.RequiredTags {
		if ev, exists := existing[k]; exists && ev != desired[k] {
			conflicts = append(conflicts, model.Conflict{Key: k, Existing: ev, Desired: desired[k]})
		}
	}

	if len(conflicts) > 0 {
		// Conflicts are never silently overwritten; reported, not applied.
		ch.Conflicts = conflicts
		ch.Outcome = model.OutcomeConflict
		return ch
	}

	// Determine what to apply: only keys that are missing or need updating.
	needApply := false
	for _, k := range t.cfg.RequiredTags {
		if existing[k] != desired[k] {
			ch.Apply[k] = desired[k]
			needApply = true
		}
	}

	if !needApply {
		ch.Outcome = model.OutcomePreserved
		return ch
	}

	if dryRun {
		ch.Outcome = model.OutcomeDryRun
		return ch
	}
	ch.Outcome = model.OutcomeApplied
	return ch
}

func isManagedKey(k string) bool {
	return k == config.TagKeyEnvironment || k == config.TagKeyManagedBy || k == config.TagKeyCreatedBy
}

// deriveCreatedBy builds the createdby value from the caller identity, including
// assumed-role information.
func deriveCreatedBy(res model.Resource) string {
	return res.CreatedBy
}

// asgManaged reports whether an Auto Scaling group created the resource. The
// signal is the caller identity: assumed-role names or ARNs containing
// "autoscaling", or an IAM user whose ARN references the EC2 ASG role.
func asgManaged(u model.UserIDentity) bool {
	if u.Arn == "" && u.AccountID == "" {
		return false
	}
	name := strings.ToLower(u.Arn)
	if strings.Contains(name, "autoscaling") {
		return true
	}
	if u.Type == "IAMUser" && strings.Contains(name, "ec2-instance-controller") {
		return true
	}
	return false
}

// callerName derives a stable createdby string from the caller identity.
func callerName(u model.UserIDentity) string {
	switch {
	case u.Type == "AssumedRole", strings.Contains(u.Arn, "assumed-role"):
		// arn:aws:sts::<acct>:assumed-role/<role>/<session>
		parts := strings.Split(u.Arn, "/")
		if len(parts) >= 2 && parts[len(parts)-2] != "" {
			return parts[len(parts)-2]
		}
		return roleFromArn(u.Arn)
	case u.Type == "IAMUser", strings.Contains(u.Arn, "iam"):
		parts := strings.Split(u.Arn, "/")
		if len(parts) >= 2 && parts[len(parts)-1] != "" {
			return parts[len(parts)-1]
		}
		return roleFromArn(u.Arn)
	case u.Type == "AWSAccount":
		if u.AccountID != "" {
			return "root/" + u.AccountID
		}
	}
	if u.Arn != "" {
		return u.Arn
	}
	return ""
}

func roleFromArn(arn string) string {
	parts := strings.Split(arn, "/")
	if len(parts) >= 2 {
		return parts[len(parts)-1]
	}
	return arn
}

// --- resource extraction helpers ---

type respRunInstances struct {
	Reservations []struct {
		Instances []struct {
			InstanceID string `json:"instanceId"`
		} `json:"instances"`
	} `json:"reservations"`
}

func extractRunInstances(evt *model.CloudTrailEvent) ([]model.Resource, error) {
	var resp respRunInstances
	if err := json.Unmarshal(evt.ResponseElements, &resp); err != nil {
		return nil, fmt.Errorf("parse RunInstances responseElements: %w", err)
	}
	var out []model.Resource
	for _, r := range resp.Reservations {
		for _, inst := range r.Instances {
			if inst.InstanceID == "" {
				continue
			}
			out = append(out, newResource(model.ServiceEC2, inst.InstanceID, evt))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("RunInstances yielded no instance ids")
	}
	return out, nil
}

type respCreateVolume struct {
	Volume struct {
		VolumeID string `json:"volumeId"`
	} `json:"volume"`
}

func extractCreateVolume(evt *model.CloudTrailEvent) ([]model.Resource, error) {
	var resp respCreateVolume
	if err := json.Unmarshal(evt.ResponseElements, &resp); err != nil {
		return nil, fmt.Errorf("parse CreateVolume responseElements: %w", err)
	}
	if resp.Volume.VolumeID == "" {
		return nil, fmt.Errorf("CreateVolume yielded no volume id")
	}
	return []model.Resource{newResource(model.ServiceEBS, resp.Volume.VolumeID, evt)}, nil
}

type respCreateDB struct {
	DBInstance struct {
		DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
	} `json:"dBInstance"`
}

func extractCreateDBInstance(evt *model.CloudTrailEvent) ([]model.Resource, error) {
	var resp respCreateDB
	if err := json.Unmarshal(evt.ResponseElements, &resp); err != nil {
		return nil, fmt.Errorf("parse CreateDBInstance responseElements: %w", err)
	}
	id := resp.DBInstance.DBInstanceIdentifier
	if id == "" {
		// Fall back to the request parameters.
		var req struct {
			DBInstanceIdentifier string `json:"dBInstanceIdentifier"`
		}
		_ = json.Unmarshal(evt.RequestParameters, &req)
		id = req.DBInstanceIdentifier
	}
	if id == "" {
		return nil, fmt.Errorf("CreateDBInstance yielded no identifier")
	}
	return []model.Resource{newResource(model.ServiceRDS, id, evt)}, nil
}

// newResource builds a Resource with the caller identity and ASG-managed flag
// derived from the event's userIdentity.
func newResource(svc model.Service, id string, evt *model.CloudTrailEvent) model.Resource {
	return model.Resource{
		Service:    svc,
		ID:         id,
		Account:    evt.RecipientAccountID,
		Region:     evt.AWSRegion,
		CreatedBy:  callerName(evt.UserIdentity),
		ASGManaged: asgManaged(evt.UserIdentity),
	}
}
