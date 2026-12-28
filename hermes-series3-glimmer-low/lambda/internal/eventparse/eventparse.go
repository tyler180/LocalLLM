package eventparse

import (
	"encoding/json"
	"fmt"
	"strings"
)

type UserIdentity struct {
	Type        string          `json:"type"`
	AccountID   string          `json:"accountId"`
	PrincipalID string          `json:"principalId"`
	UserName    string          `json:"userName"`
	SessionCtx  json.RawMessage `json:"sessionContext,omitempty"`
	// Raw kept for sessionContext parsing
	raw map[string]any
}

type Event struct {
	EventID      string
	EventName    string
	EventSource  string
	AWSRegion    string
	AccountID    string // source account
	Caller       string // derived createdby value
	CallerKind   string
	ResourceIDs  []string
	ResourceType string // ec2-instance | ebs-volume | rds-db-instance
	Raw          map[string]any
}

type envelope struct {
	DetailType string          `json:"detail-type"`
	Source     string          `json:"source"`
	Detail     json.RawMessage `json:"detail"`
	// SQS body may itself be the detail, or EventBridge envelope.
}

type detail struct {
	EventID           string         `json:"eventID"`
	EventName         string         `json:"eventName"`
	EventSource       string         `json:"eventSource"`
	AWSRegion         string         `json:"awsRegion"`
	UserIdentity      map[string]any `json:"userIdentity"`
	ResponseElements  map[string]any `json:"responseElements"`
	RequestParameters map[string]any `json:"requestParameters"`
}

// Parse accepts an EventBridge envelope or a bare CloudTrail detail.
func Parse(body []byte) (Event, error) {
	var env envelope
	if err := json.Unmarshal(body, &env); err == nil && len(env.Detail) > 0 {
		return parseDetail(env.Detail)
	}
	return parseDetail(body)
}

func parseDetail(raw []byte) (Event, error) {
	var d detail
	if err := json.Unmarshal(raw, &d); err != nil {
		return Event{}, fmt.Errorf("malformed CloudTrail detail: %w", err)
	}
	if d.EventName == "" || d.EventSource == "" {
		return Event{}, fmt.Errorf("missing eventName/eventSource")
	}
	ids, rtype, err := extractResourceIDs(d.EventSource, d.EventName, d.ResponseElements)
	if err != nil {
		return Event{}, err
	}
	if len(ids) == 0 {
		return Event{}, fmt.Errorf("no resource IDs in responseElements for %s", d.EventName)
	}
	acct := ""
	var caller, kind string
	if ui, ok := d.UserIdentity["accountId"].(string); ok {
		acct = ui
	}
	caller, kind = deriveCaller(d.UserIdentity)
	if acct == "" {
		return Event{}, fmt.Errorf("missing userIdentity.accountId")
	}
	if d.AWSRegion == "" {
		return Event{}, fmt.Errorf("missing awsRegion")
	}
	var rawMap map[string]any
	_ = json.Unmarshal(raw, &rawMap)
	return Event{
		EventID: d.EventID, EventName: d.EventName, EventSource: d.EventSource,
		AWSRegion: d.AWSRegion, AccountID: acct, Caller: caller, CallerKind: kind,
		ResourceIDs: ids, ResourceType: rtype, Raw: rawMap,
	}, nil
}

func extractResourceIDs(source, name string, resp map[string]any) ([]string, string, error) {
	switch {
	case source == "aws.ec2" && name == "RunInstances":
		var ids []string
		if set, ok := resp["instancesSet"].(map[string]any); ok {
			if items, ok := set["items"].([]any); ok {
				for _, it := range items {
					if m, ok := it.(map[string]any); ok {
						if id, ok := m["instanceId"].(string); ok && id != "" {
							ids = append(ids, id)
						}
					}
				}
			}
		}
		if len(ids) == 0 {
			return nil, "", fmt.Errorf("RunInstances responseElements has no instanceId")
		}
		return ids, "ec2-instance", nil
	case source == "aws.ec2" && name == "CreateVolume":
		if v, ok := resp["volumeId"].(string); ok && v != "" {
			return []string{v}, "ebs-volume", nil
		}
		return nil, "", fmt.Errorf("CreateVolume responseElements has no volumeId")
	case source == "aws.rds" && name == "CreateDBInstance":
		if db, ok := resp["DBInstance"].(map[string]any); ok {
			if id, ok := db["DBInstanceIdentifier"].(string); ok && id != "" {
				return []string{id}, "rds-db-instance", nil
			}
		}
		// Some CloudTrail shapes put it at top level.
		if id, ok := resp["DBInstanceIdentifier"].(string); ok && id != "" {
			return []string{id}, "rds-db-instance", nil
		}
		return nil, "", fmt.Errorf("CreateDBInstance responseElements has no DBInstanceIdentifier")
	default:
		return nil, "", fmt.Errorf("unsupported event %s/%s", source, name)
	}
}

func deriveCaller(ui map[string]any) (string, string) {
	typ, _ := ui["type"].(string)
	switch typ {
	case "AssumedRole":
		if pid, ok := ui["principalId"].(string); ok && pid != "" {
			// arn:aws:sts::<acct>:assumed-role/<Role>/<Session>
			if parts := strings.Split(pid, "/"); len(parts) >= 2 {
				return parts[len(parts)-2], "assumed-role"
			}
			return pid, "assumed-role"
		}
		if sc, ok := ui["sessionContext"].(map[string]any); ok {
			if iss, ok := sc["sessionIssuer"].(map[string]any); ok {
				if un, ok := iss["userName"].(string); ok && un != "" {
					return un, "assumed-role"
				}
			}
		}
		return "", "assumed-role"
	case "IAMUser":
		if un, ok := ui["userName"].(string); ok && un != "" {
			return un, "iam-user"
		}
		if pid, ok := ui["principalId"].(string); ok {
			return pid, "iam-user"
		}
	case "Root":
		if acct, ok := ui["accountId"].(string); ok {
			return "root@" + acct, "root"
		}
	case "AWSService":
		if pid, ok := ui["principalId"].(string); ok {
			return pid, "service"
		}
	}
	if pid, ok := ui["principalId"].(string); ok && pid != "" {
		return pid, "unknown"
	}
	return "", "unknown"
}
