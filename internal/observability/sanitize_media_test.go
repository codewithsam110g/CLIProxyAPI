package observability

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestStripBase64Media(t *testing.T) {
	b64 := strings.Repeat("QUJD", 1024) // 4096 characters, 3 KB decoded
	short := strings.Repeat("A", minStrippedBase64Len-1)

	for _, tc := range []struct{ name, in, want string }{
		{
			"anthropic image and document",
			`[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}},{"type":"document","source":{"data":"` + b64 + `","media_type":"application/pdf","type":"base64"}},{"type":"text","text":"look <here> \u00e9"}]}]`,
			`[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"[omitted: image/png, 3 KB base64]"}},{"type":"document","source":{"data":"[omitted: application/pdf, 3 KB base64]","media_type":"application/pdf","type":"base64"}},{"type":"text","text":"look <here> \u00e9"}]}]`,
		},
		{
			"openai chat image_url",
			`{"seed":12345678901234567890,"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,` + b64 + `"}}]}]}`,
			`{"seed":12345678901234567890,"messages":[{"content":[{"type":"image_url","image_url":{"url":"[omitted: image/jpeg, 3 KB base64]"}}]}]}`,
		},
		{
			"responses input_image with escaped slashes",
			`[{"type":"input_image","image_url":"data:image\/png;base64,\/` + b64 + `"}]`,
			`[{"type":"input_image","image_url":"[omitted: image/png, 3 KB base64]"}]`,
		},
		{
			"data url inside stringified tool output",
			`[{"type":"function_call_output","output":"{\"url\":\"data:image/png;base64,` + b64 + `\",\"note\":\"kept\"}"}]`,
			`[{"type":"function_call_output","output":"{\"url\":\"[omitted: image/png, 3 KB base64]\",\"note\":\"kept\"}"}]`,
		},
		{
			"gemini inlineData and inline_data",
			`[{"parts":[{"inlineData":{"mimeType":"image/webp","data":"` + b64 + `"}},{"inline_data":{"mime_type":"audio/wav","data":"` + b64 + `"}},{"text":"hi"}]}]`,
			`[{"parts":[{"inlineData":{"mimeType":"image/webp","data":"[omitted: image/webp, 3 KB base64]"}},{"inline_data":{"mime_type":"audio/wav","data":"[omitted: audio/wav, 3 KB base64]"}},{"text":"hi"}]}]`,
		},
		{
			"truncated body",
			`{"messages":[{"image_url":"data:image/png;base64,` + b64 + `"},{"image_url":"data:image/png;base64,` + b64,
			`{"messages":[{"image_url":"[omitted: base64 media]"},{"image_url":"[omitted: base64 media]`,
		},
		{
			"short payloads kept",
			`[{"type":"base64","media_type":"image/png","data":"` + short + `"},{"url":"data:image/png;base64,` + short + `"},{"inlineData":{"mimeType":"x","data":"` + short + `"}}]`,
			"",
		},
		{
			"unrelated data field kept",
			`[{"type":"custom","data":"` + b64 + `","note":"talks about base64 and inlineData"}]`,
			"",
		},
		{"no media keeps whitespace", "{ \"a\" : 1,\n \"b\":[ 2 ] }", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == "" {
				want = tc.in
			}
			if got := string(StripBase64Media([]byte(tc.in))); got != want {
				t.Fatalf("StripBase64Media\n got %s\nwant %s", got, want)
			}
			if got := StripBase64MediaString(tc.in); got != want {
				t.Fatalf("StripBase64MediaString\n got %s\nwant %s", got, want)
			}
			if gjson.Valid(tc.in) && !gjson.Valid(want) {
				t.Fatalf("output is not valid JSON: %s", want)
			}
		})
	}
}

func TestStripBase64MediaFastPathDoesNotAllocate(t *testing.T) {
	raw := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("plain text ", 1000) + `"}]}`)
	if got := StripBase64Media(raw); &got[0] != &raw[0] || len(got) != len(raw) {
		t.Fatal("fast path returned a copy")
	}
	if allocs := testing.AllocsPerRun(10, func() { StripBase64Media(raw) }); allocs != 0 {
		t.Fatalf("fast path allocated %v times", allocs)
	}
}
