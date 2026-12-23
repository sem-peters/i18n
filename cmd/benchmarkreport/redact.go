package main

import (
	"regexp"
	"strings"
)

var (
	urlUserinfoPattern    = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/@]+:[^\s/@]+@`)
	assignedSecretPattern = regexp.MustCompile(`(?i)\b(password|passwd|pwd|dsn|secret|token|api_key|apikey)=([^\s&]+)`)
	bearerPattern         = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/-]+`)
)

func redactText(text string) string {
	text = urlUserinfoPattern.ReplaceAllString(text, `${1}[REDACTED]@`)
	text = assignedSecretPattern.ReplaceAllString(text, `$1=[REDACTED]`)
	text = bearerPattern.ReplaceAllString(text, `Bearer [REDACTED]`)
	return text
}

func sensitiveKey(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case "dsn", "password", "passwd", "pwd", "secret", "token", "accesstoken", "refreshtoken", "authorization", "credential", "credentials", "api_key", "apikey", "connectionstring", "connection_string", "database_url", "databaseurl":
		return true
	}
	for _, suffix := range []string{"_dsn", "_password", "_passwd", "_secret", "_token", "_authorization", "_credential", "_credentials", "_api_key"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func redactJSON(value any) any {
	return redactValue(value, "")
}

func redactValue(value any, key string) any {
	if sensitiveKey(key) {
		return "[REDACTED]"
	}
	switch typed := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(typed))
		for childKey, child := range typed {
			result[childKey] = redactValue(child, childKey)
		}
		return result
	case []any:
		result := make([]any, len(typed))
		for index, child := range typed {
			result[index] = redactValue(child, "")
		}
		return result
	case string:
		return redactText(typed)
	default:
		return value
	}
}
