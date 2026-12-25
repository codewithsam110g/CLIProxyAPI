package helps

import (
	"bytes"
	"fmt"
	"net/url"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type codexInputAudioRewrite struct {
	path string
	raw  []byte
}

// IsChatGPTCodexBackendBaseURL reports whether baseURL targets ChatGPT's
// hosted Codex backend (/backend-api/codex on chatgpt.com).
func IsChatGPTCodexBackendBaseURL(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host != "chatgpt.com" && host != "www.chatgpt.com" {
		return false
	}
	path := strings.TrimSuffix(strings.ToLower(parsed.Path), "/")
	return path == "/backend-api/codex" || strings.HasPrefix(path, "/backend-api/codex/")
}

// NormalizeCodexInputAudio rewrites inline input_audio content parts on raw
// Codex Responses JSON into the sibling audio_url data URL shape accepted by
// the ChatGPT Codex backend. It returns body untouched when no rewrite applies.
func NormalizeCodexInputAudio(body []byte) []byte {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"input_audio"`)) {
		return body
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}

	var rewrites []codexInputAudioRewrite
	items := input.Array()
	for itemIdx, item := range items {
		content := item.Get("content")
		if !content.IsArray() {
			continue
		}
		parts := content.Array()
		for partIdx, part := range parts {
			if !part.IsObject() || part.Get("type").String() != "input_audio" {
				continue
			}
			if existingURL := part.Get("audio_url"); existingURL.Type == gjson.String && strings.TrimSpace(existingURL.String()) != "" {
				continue
			}
			audioData := strings.TrimSpace(part.Get("input_audio.data").String())
			if audioData == "" {
				audioData = strings.TrimSpace(part.Get("data").String())
			}
			if audioData == "" {
				continue
			}
			audioFormat := firstNonEmptyTrimmed(
				part.Get("input_audio.format").String(),
				part.Get("input_audio.mime_type").String(),
				part.Get("format").String(),
				part.Get("mime_type").String(),
			)
			audioURL := audioData
			if len(audioData) < len("data:") || !strings.EqualFold(audioData[:len("data:")], "data:") {
				audioURL = "data:" + codexInputAudioMIMEType(audioFormat) + ";base64," + audioData
			}
			partBytes, errSet := sjson.SetBytes([]byte(`{"type":"input_audio","audio_url":""}`), "audio_url", audioURL)
			if errSet != nil {
				continue
			}
			rewrites = append(rewrites, codexInputAudioRewrite{
				path: fmt.Sprintf("input.%d.content.%d", itemIdx, partIdx),
				raw:  partBytes,
			})
		}
	}
	if len(rewrites) == 0 {
		return body
	}

	updated := body
	changed := false
	for _, rw := range rewrites {
		next, errSet := sjson.SetRawBytes(updated, rw.path, rw.raw)
		if errSet == nil {
			updated = next
			changed = true
		}
	}
	if !changed {
		return body
	}
	return updated
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func codexInputAudioMIMEType(audioFormat string) string {
	normalized := strings.ToLower(strings.TrimSpace(audioFormat))
	if strings.Contains(normalized, "/") {
		return normalized
	}
	switch normalized {
	case "", "wav":
		return "audio/wav"
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "webm":
		return "audio/webm"
	case "m4a", "mp4":
		return "audio/mp4"
	case "pcm16", "pcm":
		return "audio/pcm"
	case "g711_ulaw", "g711_alaw":
		return "audio/basic"
	default:
		return "audio/" + normalized
	}
}
