package helps

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// DeleteJSONField removes a top-level or nested JSON field from a payload.
func DeleteJSONField(body []byte, key string) []byte {
	if key == "" || len(body) == 0 {
		return body
	}
	updated, err := sjson.DeleteBytes(body, key)
	if err != nil {
		return body
	}
	return updated
}

var reGoogleMessageRetryDuration = regexp.MustCompile(`(?i)\b(?:after|retry\s+in|resets?\s+in)\s+(\d+(?:\.\d+)?(?:h|ms|m|s)(?:\d+(?:\.\d+)?(?:ms|m|s))*)\b`)

func parseFirstGoogleMessageRetryDuration(message string) *time.Duration {
	if message == "" {
		return nil
	}
	if matches := reGoogleMessageRetryDuration.FindStringSubmatch(message); len(matches) > 1 && matches[1] != "" {
		if duration, errParse := time.ParseDuration(strings.ToLower(matches[1])); errParse == nil && duration > 0 {
			return &duration
		}
	}
	return nil
}

// ParseRetryDelay extracts the retry delay from a Google API 429 error response.
func ParseRetryDelay(errorBody []byte) (*time.Duration, error) {
	details := gjson.GetBytes(errorBody, "error.details")
	if details.Exists() && details.IsArray() {
		for _, detail := range details.Array() {
			if detail.Get("@type").String() != "type.googleapis.com/google.rpc.RetryInfo" {
				continue
			}
			retryDelay := detail.Get("retryDelay").String()
			if retryDelay == "" {
				continue
			}
			duration, err := time.ParseDuration(retryDelay)
			if err != nil {
				return nil, fmt.Errorf("failed to parse duration")
			}
			return &duration, nil
		}

		for _, detail := range details.Array() {
			if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
				continue
			}
			quotaResetDelay := detail.Get("metadata.quotaResetDelay").String()
			if quotaResetDelay == "" {
				continue
			}
			duration, err := time.ParseDuration(quotaResetDelay)
			if err == nil {
				return &duration, nil
			}
		}
	}

	message := strings.TrimSpace(gjson.GetBytes(errorBody, "error.message").String())
	if duration := parseFirstGoogleMessageRetryDuration(message); duration != nil {
		return duration, nil
	}
	if message != "" {
		re := regexp.MustCompile(`after\s+(\d+)s\.?`)
		if matches := re.FindStringSubmatch(message); len(matches) > 1 {
			seconds, err := strconv.Atoi(matches[1])
			if err == nil {
				duration := time.Duration(seconds) * time.Second
				return &duration, nil
			}
		}
	}

	if details.Exists() && details.IsArray() {
		for _, detail := range details.Array() {
			if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.LocalizedMessage" {
				continue
			}
			msgRes := detail.Get("message")
			if msgRes.Type != gjson.String {
				continue
			}
			if duration := parseFirstGoogleMessageRetryDuration(strings.TrimSpace(msgRes.String())); duration != nil {
				return duration, nil
			}
		}
	}

	return nil, fmt.Errorf("no RetryInfo found")
}
