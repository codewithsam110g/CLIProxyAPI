package observability

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	// minStrippedBase64Len is the shortest base64 payload worth replacing.
	minStrippedBase64Len = 256
	// maxDataURLHeaderLen bounds the backwards search for the "data:" scheme.
	maxDataURLHeaderLen = 256

	dataURLScheme       = "data:"
	dataURLBase64Marker = ";base64,"
	genericMediaOmitted = "[omitted: base64 media]"
)

// StripBase64Media replaces inline base64 media in a JSON payload with a short
// placeholder that keeps the MIME type and approximate decoded size. Payloads
// without inline media are returned untouched.
func StripBase64Media(raw []byte) []byte {
	if !bytes.Contains(raw, []byte("base64")) &&
		!bytes.Contains(raw, []byte("inlineData")) &&
		!bytes.Contains(raw, []byte("inline_data")) {
		return raw
	}
	in := string(raw)
	out := StripBase64MediaString(in)
	if out == in {
		return raw
	}
	return []byte(out)
}

// StripBase64MediaString is StripBase64Media for strings. All JSON content other
// than the replaced payloads keeps its order, escaping, and number formatting.
func StripBase64MediaString(s string) string {
	if !strings.Contains(s, "base64") && !strings.Contains(s, "inlineData") && !strings.Contains(s, "inline_data") {
		return s
	}
	if !gjson.Valid(s) {
		// Truncated bodies and event streams cannot be walked as one document.
		return replaceDataURLs(s, true)
	}
	s = replaceDataURLs(s, false)
	if !mayHoldMediaObject(s) {
		return s
	}
	var b strings.Builder
	writeWithoutMedia(&b, gjson.Parse(s), false)
	return b.String()
}

func mediaOmitted(mime string, encodedLen int) string {
	mime = strings.TrimSpace(mime)
	if mime == "" {
		mime = "unknown"
	}
	return fmt.Sprintf("[omitted: %s, %d KB base64]", mime, max(1, encodedLen*3/4/1024))
}

func mayHoldMediaObject(raw string) bool {
	return len(raw) >= minStrippedBase64Len &&
		(strings.Contains(raw, `"base64"`) || strings.Contains(raw, "inlineData") || strings.Contains(raw, "inline_data"))
}

// writeWithoutMedia copies v into b, replacing the data field of Anthropic base64
// sources and, when inlineData is set, of a Gemini inline data object.
func writeWithoutMedia(b *strings.Builder, v gjson.Result, inlineData bool) {
	if (!v.IsObject() && !v.IsArray()) || (!inlineData && !mayHoldMediaObject(v.Raw)) {
		b.WriteString(v.Raw)
		return
	}
	first := true
	separate := func() {
		if !first {
			b.WriteByte(',')
		}
		first = false
	}
	if v.IsArray() {
		b.WriteByte('[')
		v.ForEach(func(_, item gjson.Result) bool {
			separate()
			writeWithoutMedia(b, item, false)
			return true
		})
		b.WriteByte(']')
		return
	}

	isMedia := inlineData || v.Get("type").String() == "base64"
	b.WriteByte('{')
	v.ForEach(func(key, value gjson.Result) bool {
		separate()
		b.WriteString(key.Raw)
		b.WriteByte(':')
		name := key.String()
		if isMedia && name == "data" && value.Type == gjson.String && len(value.Str) >= minStrippedBase64Len {
			b.WriteString(quoteJSON(mediaOmitted(mediaMIMEType(v), len(value.Str))))
			return true
		}
		writeWithoutMedia(b, value, value.IsObject() && (name == "inlineData" || name == "inline_data"))
		return true
	})
	b.WriteByte('}')
}

func mediaMIMEType(v gjson.Result) string {
	for _, key := range []string{"media_type", "mimeType", "mime_type"} {
		if mime := v.Get(key).String(); mime != "" {
			return mime
		}
	}
	return ""
}

func quoteJSON(s string) string {
	quoted, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(quoted)
}

// replaceDataURLs replaces "data:<mime>;base64,<payload>" sequences, whether they
// are a whole JSON string or embedded in longer text. It works on raw JSON because
// neither the matched characters nor the placeholder can end a string literal.
func replaceDataURLs(s string, generic bool) string {
	var b strings.Builder
	copied, pos := 0, 0
	for {
		idx := strings.Index(s[pos:], dataURLBase64Marker)
		if idx < 0 {
			break
		}
		marker := pos + idx
		payload := marker + len(dataURLBase64Marker)
		end, encodedLen := scanBase64(s, payload)
		pos = end
		if encodedLen < minStrippedBase64Len {
			continue
		}
		start, mime, ok := dataURLHeader(s, max(copied, marker-maxDataURLHeaderLen), marker)
		if !ok {
			continue
		}
		b.WriteString(s[copied:start])
		if generic {
			b.WriteString(genericMediaOmitted)
		} else {
			b.WriteString(mediaOmitted(mime, encodedLen))
		}
		copied = end
	}
	if copied == 0 {
		return s
	}
	b.WriteString(s[copied:])
	return b.String()
}

// dataURLHeader finds the "data:" scheme between from and marker and returns its
// position and MIME type.
func dataURLHeader(s string, from, marker int) (int, string, bool) {
	idx := strings.LastIndex(s[from:marker], dataURLScheme)
	if idx < 0 {
		return 0, "", false
	}
	start := from + idx
	header := s[start+len(dataURLScheme) : marker]
	for i := 0; i < len(header); i++ {
		c := header[i]
		if !isAlphanumeric(c) && strings.IndexByte(`/+.-_;=\`, c) < 0 {
			return 0, "", false
		}
	}
	mime, _, _ := strings.Cut(header, ";")
	return start, strings.ReplaceAll(mime, `\`, ""), true
}

// scanBase64 returns the end of the base64 run starting at pos and its length,
// counting a JSON-escaped slash as one character.
func scanBase64(s string, pos int) (end, encodedLen int) {
	for pos < len(s) {
		c := s[pos]
		switch {
		case isAlphanumeric(c), c == '+', c == '/', c == '=', c == '-', c == '_':
			pos++
		case c == '\\' && pos+1 < len(s) && s[pos+1] == '/':
			pos += 2
		default:
			return pos, encodedLen
		}
		encodedLen++
	}
	return pos, encodedLen
}

func isAlphanumeric(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}
