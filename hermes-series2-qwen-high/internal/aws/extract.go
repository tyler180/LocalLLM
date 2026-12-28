package aws

// extractInstanceIDs pulls instance ids out of a RunInstances responseElements
// payload. The shape is {"instancesSet": {"items": [{"instanceId": "i-..."}]}}
// with older shapes also seen as {"instancesSet": [{"instanceId": ...}]}.
func extractInstanceIDs(responseElements map[string]any) []string {
	set, ok := responseElements["instancesSet"].(map[string]any)
	if !ok {
		return nil
	}
	items, ok := set["items"].([]any)
	if !ok {
		// Some payloads place the array directly under instancesSet.
		if arr, ok := responseElements["instancesSet"].([]any); ok {
			items = arr
		} else {
			return nil
		}
	}
	var ids []string
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := m["instanceId"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// extractVolumeIDs pulls volume ids out of a CreateVolume responseElements
// payload: {"volumeId": "vol-...", "volume": {...}}.
func extractVolumeIDs(responseElements map[string]any) []string {
	var ids []string
	if id, ok := responseElements["volumeId"].(string); ok && id != "" {
		ids = append(ids, id)
	}
	if vol, ok := responseElements["volume"].(map[string]any); ok {
		if id, ok := vol["volumeId"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return dedupe(ids)
}

func extractString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func dedupe(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := in[:0:0]
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
