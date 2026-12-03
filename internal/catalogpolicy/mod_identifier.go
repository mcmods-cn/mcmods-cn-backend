package catalogpolicy

import "strings"

// NormalizeModIdentifier canonicalizes a mod ID supplied by a filter or server probe.
func NormalizeModIdentifier(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || len(value) > 128 {
		return ""
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') &&
			character != '_' && character != '-' && character != '.' {
			return ""
		}
	}
	return value
}
