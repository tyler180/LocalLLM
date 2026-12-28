// Package event parses CloudTrail API events delivered via EventBridge to SQS.
// It handles both the EventBridge envelope and a bare CloudTrail record.
package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var (
	ErrMalformed        = errors.New("malformed event")
	ErrUnsupportedEvent = errors.New("unsupported event")
	ErrNoResourceIDs    = errors.New("no resource IDs in event")
)

type UserIdentity struct {
	Type        string
	PrincipalID string
	AccountID   string
	ARN         string
	UserName    string
	SessionName string // sessionContext.sessionName (AssumedRole)
}

type ParsedEvent struct {
	EventID       string
	EventName     string
	EventSource   string
	SourceAccount string
	Region        string
	ErrorCode     string
	UserIdentity  UserIdentity
	ResourceKind  string // "instance" | "volume" | "dbinstance"
	ResourceIDs   []string
}

// CreatedBy derives the createdby tag value from the caller identity.
// Assumed roles resolve to the session name (the human/automation identity
// that assumed the role), IAM users to their user name, everything else to
// the ARN, principal ID, or account ID.
func (u UserIdentity) CreatedBy() string {
	if u.Type == "AssumedRole" && u.SessionName != "" {
		return u.SessionName
	}
	if u.Type == "IAMUser" && u.UserName != "" {
		return u.UserName
	}
	if u.ARN != "" {
		return u.ARN
	}
	if u.PrincipalID != "" {
		return u.PrincipalID
	}
	return u.AccountID
}

type wireUserIdentity struct {
	Type           string `json:"type"`
	PrincipalID    string `json:"principalId"`
	AccountID      string `json:"accountId"`
	ARN            string `json:"arn"`
	UserName       string `json:"userName"`
	SessionContext *struct {
		SessionName string `json:"sessionName"`
	} `json:"sessionContext"`
}

type wireResource struct {
	Type         string `json:"type"`
	ResourceName string `json:"ResourceName"`
}

type wireDetail struct {
	EventVersion       string           `json:"eventVersion"`
	EventTime          string           `json:"eventTime"`
	EventSource        string           `json:"eventSource"`
	EventName          string           `json:"eventName"`
	AWSRegion          string           `json:"awsRegion"`
	ErrorCode          string           `json:"errorCode"`
	UserIdentity       wireUserIdentity `json:"userIdentity"`
	RequestParameters  json.RawMessage  `json:"requestParameters"`
	ResponseElements   json.RawMessage  `json:"responseElements"`
	Resources          []wireResource   `json:"resources"`
	RecipientAccountID string           `json:"recipientAccountId"`
	EventID            string           `json:"eventID"`
}

type wireEnvelope struct {
	Account    string          `json:"account"`
	Region     string          `json:"region"`
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Detail     json.RawMessage `json:"detail"`
}

// Parse decodes an SQS message body into a ParsedEvent.
func Parse(body []byte) (*ParsedEvent, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, fmt.Errorf("%w: empty body", ErrMalformed)
	}
	var env wireEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	var detail wireDetail
	if len(env.Detail) > 0 && string(env.Detail) != "null" {
		if err := json.Unmarshal(env.Detail, &detail); err != nil {
			return nil, fmt.Errorf("%w: detail: %v", ErrMalformed, err)
		}
	} else {
		// Bare CloudTrail record.
		if err := json.Unmarshal(body, &detail); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
		}
	}
	if detail.EventName == "" || detail.EventSource == "" {
		return nil, fmt.Errorf("%w: missing eventName/eventSource", ErrMalformed)
	}

	uid := UserIdentity{
		Type:        detail.UserIdentity.Type,
		PrincipalID: detail.UserIdentity.PrincipalID,
		AccountID:   detail.UserIdentity.AccountID,
		ARN:         detail.UserIdentity.ARN,
		UserName:    detail.UserIdentity.UserName,
	}
	if sc := detail.UserIdentity.SessionContext; sc != nil {
		uid.SessionName = sc.SessionName
	}

	kind, ids, err := extractResourceIDs(detail)
	if err != nil {
		return nil, err
	}

	account := env.Account
	if account == "" {
		account = uid.AccountID
	}
	if account == "" {
		account = detail.RecipientAccountID
	}
	region := detail.AWSRegion
	if region == "" {
		region = env.Region
	}
	return &ParsedEvent{
		EventID:       detail.EventID,
		EventName:     detail.EventName,
		EventSource:   detail.EventSource,
		SourceAccount: account,
		Region:        region,
		ErrorCode:     detail.ErrorCode,
		UserIdentity:  uid,
		ResourceKind:  kind,
		ResourceIDs:   ids,
	}, nil
}

func extractResourceIDs(d wireDetail) (string, []string, error) {
	switch d.EventName {
	case "RunInstances":
		ids := digAll(d.ResponseElements, "instancesSet", "items", "instanceId")
		if len(ids) == 0 {
			ids = digAll(d.ResponseElements, "instancesSet", "items", "instanceID")
		}
		if len(ids) == 0 {
			ids = resourceNamesWithPrefix(d.Resources, "i-")
		}
		if len(ids) == 0 {
			return "", nil, fmt.Errorf("%w: RunInstances", ErrNoResourceIDs)
		}
		return "instance", ids, nil
	case "CreateVolume":
		if id := digString(d.ResponseElements, "volume", "volumeId"); id != "" {
			return "volume", []string{id}, nil
		}
		if id := digString(d.ResponseElements, "volumeId"); id != "" {
			return "volume", []string{id}, nil
		}
		if id := digString(d.RequestParameters, "volumeId"); id != "" {
			return "volume", []string{id}, nil
		}
		if id := digString(d.RequestParameters, "VolumeId"); id != "" {
			return "volume", []string{id}, nil
		}
		if ids := resourceNamesWithPrefix(d.Resources, "vol-"); len(ids) > 0 {
			return "volume", ids, nil
		}
		return "", nil, fmt.Errorf("%w: CreateVolume", ErrNoResourceIDs)
	case "CreateDBInstance":
		if id := digString(d.ResponseElements, "DBInstance", "DBInstanceIdentifier"); id != "" {
			return "dbinstance", []string{id}, nil
		}
		if id := digString(d.ResponseElements, "dbInstanceIdentifier"); id != "" {
			return "dbinstance", []string{id}, nil
		}
		if id := digString(d.RequestParameters, "dbInstanceIdentifier"); id != "" {
			return "dbinstance", []string{id}, nil
		}
		if id := digString(d.RequestParameters, "DBInstanceIdentifier"); id != "" {
			return "dbinstance", []string{id}, nil
		}
		if ids := resourceNamesWithPrefix(d.Resources, ""); len(ids) > 0 {
			// Only use resources fallback when the resource type looks like RDS.
			var filtered []string
			for _, r := range d.Resources {
				if strings.Contains(strings.ToLower(r.Type), "dbinstance") || strings.Contains(strings.ToLower(r.Type), "rds") {
					filtered = append(filtered, r.ResourceName)
				}
			}
			if len(filtered) > 0 {
				return "dbinstance", filtered, nil
			}
		}
		return "", nil, fmt.Errorf("%w: CreateDBInstance", ErrNoResourceIDs)
	default:
		return "", nil, fmt.Errorf("%w: %s", ErrUnsupportedEvent, d.EventName)
	}
}

func resourceNamesWithPrefix(resources []wireResource, prefix string) []string {
	var out []string
	for _, r := range resources {
		if r.ResourceName == "" {
			continue
		}
		if prefix == "" || strings.HasPrefix(r.ResourceName, prefix) {
			out = append(out, r.ResourceName)
		}
	}
	return out
}

// digString walks nested maps (case-insensitive keys) and returns a string.
func digString(raw json.RawMessage, path ...string) string {
	vals := digAll(raw, path...)
	if len(vals) > 0 {
		return vals[0]
	}
	return ""
}

// digAll returns all leaf string values at path; when the final step is an
// array of objects, it collects the leaf from each element.
func digAll(raw json.RawMessage, path ...string) []string {
	if len(raw) == 0 {
		return nil
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil
	}
	return walk(root, path)
}

func walk(node any, path []string) []string {
	if len(path) == 0 {
		if s, ok := node.(string); ok && s != "" {
			return []string{s}
		}
		return nil
	}
	switch n := node.(type) {
	case map[string]any:
		for k, v := range n {
			if strings.EqualFold(k, path[0]) {
				return walk(v, path[1:])
			}
		}
	case []any:
		var out []string
		for _, elem := range n {
			out = append(out, walk(elem, path)...)
		}
		return out
	}
	return nil
}
