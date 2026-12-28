package tagging

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Event is the CloudTrail detail payload wrapped by EventBridge/SQS.
type Event struct {
	EventName         string                   `json:"eventName"`
	EventSource       string                   `json:"eventSource"`
	EventID           string                   `json:"eventID"`
	AWSRegion         string                   `json:"awsRegion"`
	UserIdentity      map[string]interface{}   `json:"userIdentity"`
	RequestParameters map[string]interface{}   `json:"requestParameters"`
	ResponseElements  map[string]interface{}   `json:"responseElements"`
	RawResources      []map[string]interface{} `json:"resources"`
	// EventBridge envelope fields (when body is the envelope itself)
	Account        string          `json:"account"`
	EnvelopeRegion string          `json:"region"`
	Detail         json.RawMessage `json:"detail"`
}

type ResourceRef struct {
	Type string // "instance" | "volume" | "dbinstance"
	ID   string
}

func ParseEvent(body string) (*Event, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return nil, fmt.Errorf("malformed message: %w", err)
	}
	// Unwrap EventBridge envelope: {"detail": {...CloudTrail...}}
	payload := []byte(body)
	if d, ok := raw["detail"]; ok {
		payload = d
	}
	var ev Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, fmt.Errorf("malformed detail: %w", err)
	}
	if ev.EventName == "" {
		return nil, fmt.Errorf("malformed message: missing eventName")
	}
	return &ev, nil
}

func nestedString(m map[string]interface{}, path ...string) string {
	cur := m
	for i, k := range path {
		v, ok := cur[k]
		if !ok {
			return ""
		}
		if i == len(path)-1 {
			s, _ := v.(string)
			return s
		}
		next, ok := v.(map[string]interface{})
		if !ok {
			return ""
		}
		cur = next
	}
	return ""
}

func nestedList(m map[string]interface{}, path ...string) []interface{} {
	cur := m
	for i, k := range path {
		v, ok := cur[k]
		if !ok {
			return nil
		}
		if i == len(path)-1 {
			l, _ := v.([]interface{})
			return l
		}
		next, ok := v.(map[string]interface{})
		if !ok {
			return nil
		}
		cur = next
	}
	return nil
}

func (e *Event) ExtractedResources() []ResourceRef {
	switch e.EventName {
	case "RunInstances":
		// Prefer responseElements.instancesSet.items[].instanceId
		var ids []string
		for _, it := range nestedList(e.ResponseElements, "instancesSet", "items") {
			if m, ok := it.(map[string]interface{}); ok {
				if id := nestedString(m, "instanceId"); id != "" {
					ids = append(ids, id)
				}
			}
		}
		if len(ids) == 0 {
			for _, it := range nestedList(e.RequestParameters, "instancesSet", "items") {
				if m, ok := it.(map[string]interface{}); ok {
					if id := nestedString(m, "instanceId"); id != "" {
						ids = append(ids, id)
					}
				}
			}
		}
		refs := make([]ResourceRef, 0, len(ids))
		for _, id := range ids {
			refs = append(refs, ResourceRef{Type: "instance", ID: id})
		}
		return refs
	case "CreateVolume":
		if id := nestedString(e.ResponseElements, "volumeId"); id != "" {
			return []ResourceRef{{Type: "volume", ID: id}}
		}
	case "CreateDBInstance":
		if id := nestedString(e.ResponseElements, "dbInstanceIdentifier"); id != "" {
			return []ResourceRef{{Type: "dbinstance", ID: id}}
		}
	}
	return nil
}

func (e *Event) AccountID() string {
	if id := nestedString(e.UserIdentity, "accountId"); id != "" {
		return id
	}
	return e.Account
}

func (e *Event) Region() string {
	if e.AWSRegion != "" {
		return e.AWSRegion
	}
	return e.EnvelopeRegion
}

// CreatedBy derives the caller: for AssumedRole use the session issuer
// (the human/role that assumed it), otherwise the user ARN/name.
func (e *Event) CreatedBy() string {
	if e.UserIdentity == nil {
		return ""
	}
	if t, _ := e.UserIdentity["type"].(string); t == "AssumedRole" {
		if u := nestedString(e.UserIdentity, "sessionContext", "sessionIssuer", "userName"); u != "" {
			return u
		}
		if arn := nestedString(e.UserIdentity, "sessionContext", "sessionIssuer", "arn"); arn != "" {
			return arnUser(arn)
		}
	}
	if arn := nestedString(e.UserIdentity, "arn"); arn != "" {
		return arnUser(arn)
	}
	if u := nestedString(e.UserIdentity, "userName"); u != "" {
		return u
	}
	return ""
}

func arnUser(arn string) string {
	// arn:aws:iam::123:user/alice  or  arn:aws:sts::123:assumed-role/Role/session
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) == 6 {
		rest := parts[5] // user/alice or assumed-role/Role/session
		segs := strings.Split(rest, "/")
		if len(segs) >= 2 && segs[0] == "assumed-role" {
			return segs[1]
		}
		return segs[len(segs)-1]
	}
	return arn
}

func ValidEnv(s string) bool { return s == "dev" || s == "qa" || s == "prod" }
