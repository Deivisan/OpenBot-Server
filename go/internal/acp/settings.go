package acp

import "strings"

// SessionSettingsSnapshot is the `agent-session-settings-v1` snapshot: the
// ACP `configOptions` list minus the model/effort/mode/security knobs,
// normalised to the codec shape ({id, name, description?, category?, type,
// currentValue, options?}), flattening grouped select choices ({name,
// options:[...]} entries become one choice each, tagged with `group`).
// Pure: reused by the routes and unit-tested directly. Port of the Rust
// session_settings_snapshot.
func SessionSettingsSnapshot(configOptions any) []any {
	list, ok := configOptions.([]any)
	if !ok {
		return nil
	}
	out := []any{}
	for _, raw := range list {
		if len(out) >= 64 {
			break
		}
		option, ok := raw.(map[string]any)
		if !ok || !isAdditionalSetting(option) {
			continue
		}
		id, _ := option["id"].(string)
		name, _ := option["name"].(string)
		if id == "" || name == "" {
			continue
		}
		kind, _ := option["type"].(string)
		entry := map[string]any{"id": id, "name": name}
		if desc, _ := option["description"].(string); desc != "" {
			entry["description"] = desc
		}
		if category, _ := option["category"].(string); category != "" {
			entry["category"] = category
		}
		current := option["currentValue"]
		switch kind {
		case "boolean":
			entry["type"] = "boolean"
			entry["currentValue"] = current == true
		case "select":
			entry["type"] = "select"
			currentStr, _ := current.(string)
			entry["currentValue"] = currentStr
			choices := []any{}
			if rawOpts, ok := option["options"].([]any); ok {
				for _, item := range rawOpts {
					itemMap, ok := item.(map[string]any)
					if !ok {
						continue
					}
					group, hasGroup := itemMap["options"].([]any)
					leaves := []any{item}
					if hasGroup {
						leaves = group
					}
					groupName, _ := itemMap["name"].(string)
					for _, leaf := range leaves {
						leafMap, ok := leaf.(map[string]any)
						if !ok {
							continue
						}
						value, _ := leafMap["value"].(string)
						choiceName, _ := leafMap["name"].(string)
						if value == "" || choiceName == "" {
							continue
						}
						choice := map[string]any{"value": value, "name": choiceName}
						if desc, _ := leafMap["description"].(string); desc != "" {
							choice["description"] = desc
						}
						if hasGroup && groupName != "" {
							choice["group"] = groupName
						}
						choices = append(choices, choice)
					}
				}
			}
			entry["options"] = choices
		default:
			continue
		}
		out = append(out, entry)
	}
	return out
}

// isEffortOption reports whether an option is an effort switch the
// session-settings surface must not expose (reasoning effort has its own
// per-agent field): a `select` whose category is `thought_level`, or whose
// every choice value reads as an effort level.
func isEffortOption(option map[string]any) bool {
	if option["type"] != "select" {
		return false
	}
	category, _ := option["category"].(string)
	if category == "thought_level" {
		return true
	}
	if category == "" {
		return false
	}
	rawOpts, ok := option["options"].([]any)
	if !ok {
		return false
	}
	values := []string{}
	for _, item := range rawOpts {
		if itemMap, ok := item.(map[string]any); ok {
			if value, _ := itemMap["value"].(string); value != "" {
				values = append(values, value)
			}
		}
	}
	if len(values) == 0 {
		return false
	}
	for _, value := range values {
		if !isEffortValue(value) {
			return false
		}
	}
	return true
}

func isEffortValue(value string) bool {
	switch strings.ToLower(value) {
	case "low", "medium", "high", "xhigh", "max", "minimal", "none":
		return true
	default:
		return false
	}
}

// isAdditionalSetting mirrors the Bun `isAdditionalSetting` guard: never
// surface model/effort/mode switches, and keep permission/security-flavoured
// options hidden (the host must not offer to loosen its own sandbox over
// the wire).
func isAdditionalSetting(option map[string]any) bool {
	if isEffortOption(option) {
		return false
	}
	id, _ := option["id"].(string)
	category, _ := option["category"].(string)
	for _, marker := range []string{strings.ToLower(category), strings.ToLower(id)} {
		switch marker {
		case "model", "thought_level", "mode":
			return false
		}
	}
	name, _ := option["name"].(string)
	lowered := strings.ToLower(id + " " + category + " " + name)
	for _, needle := range []string{
		"permission", "approv", "access", "sandbox", "security",
		"credential", "password", "secret", "token", "api_key", "api-key",
		"apikey", "auth", "bypass", "unrestricted", "yolo", "trust",
		"autoexec", "auto-exec", "allowall",
	} {
		if strings.Contains(lowered, needle) {
			return false
		}
	}
	// `\bmode\b` in the Bun regex: a standalone "mode" token in id/category.
	for _, text := range []string{id, category} {
		for _, word := range strings.FieldsFunc(text, func(r rune) bool {
			return r == '_' || r == '-' || r == ' '
		}) {
			if strings.EqualFold(word, "mode") {
				return false
			}
		}
	}
	return true
}
