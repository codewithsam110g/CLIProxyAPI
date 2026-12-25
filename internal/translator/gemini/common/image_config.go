package common

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ApplyOpenAIModalitiesToGemini maps OpenAI-style modalities (e.g. ["text", "image"])
// onto Gemini generationConfig.responseModalities at targetPath.
func ApplyOpenAIModalitiesToGemini(out []byte, targetPath string, mods gjson.Result) []byte {
	if !mods.Exists() || !mods.IsArray() {
		return out
	}
	var responseMods []string
	seen := make(map[string]bool, 2)
	for _, m := range mods.Array() {
		switch strings.ToLower(strings.TrimSpace(m.String())) {
		case "text":
			if !seen["TEXT"] {
				seen["TEXT"] = true
				responseMods = append(responseMods, "TEXT")
			}
		case "image":
			if !seen["IMAGE"] {
				seen["IMAGE"] = true
				responseMods = append(responseMods, "IMAGE")
			}
		}
	}
	if len(responseMods) > 0 {
		out, _ = sjson.SetBytes(out, targetPath, responseMods)
	}
	return out
}

// ApplyOpenAIImageConfigToGemini maps OpenRouter/OpenAI-style image_config fields
// onto Gemini generationConfig.imageConfig at targetPath, normalizing Nano Banana 3
// parameters (imageSize including 8K and custom WIDTHxHEIGHT, background, task, and
// imageOutputOptions) while passing through any additional keys in camelCase.
func ApplyOpenAIImageConfigToGemini(out []byte, targetPath string, imgCfg gjson.Result, modelName string) []byte {
	return applyOpenAIImageFieldsToGemini(out, targetPath, imgCfg, modelName, true)
}

// ApplyOpenAIImageGenerationToolToGemini maps OpenAI Responses image_generation tool
// options onto Gemini generationConfig.imageConfig at targetPath without leaking
// OpenAI tool-envelope keys such as type, action, model, or input_image_mask.
func ApplyOpenAIImageGenerationToolToGemini(out []byte, targetPath string, tool gjson.Result, modelName string) []byte {
	if !tool.Exists() || !tool.IsObject() {
		return out
	}
	out = applyOpenAIImageFieldsToGemini(out, targetPath, tool, modelName, false)
	if nested := tool.Get("image_config"); nested.Exists() && nested.IsObject() {
		out = applyOpenAIImageFieldsToGemini(out, targetPath, nested, modelName, true)
	}
	if nested := tool.Get("imageConfig"); nested.Exists() && nested.IsObject() {
		out = applyOpenAIImageFieldsToGemini(out, targetPath, nested, modelName, true)
	}
	return out
}

func applyOpenAIImageFieldsToGemini(out []byte, targetPath string, obj gjson.Result, modelName string, forwardExtras bool) []byte {
	if !obj.Exists() || !obj.IsObject() {
		return out
	}

	if ar := firstStringField(obj, "aspect_ratio", "aspectRatio"); ar != "" {
		out, _ = sjson.SetBytes(out, targetPath+".aspectRatio", ar)
	}

	explicitSize := firstStringField(obj, "image_size", "imageSize", "resolution")
	if explicitSize != "" {
		if norm := normalizeGeminiImageSize(explicitSize); norm != "" {
			out, _ = sjson.SetBytes(out, targetPath+".imageSize", norm)
		}
	} else if w, h, ok := parsePositiveDimensions(obj); ok {
		out, _ = sjson.SetBytes(out, targetPath+".imageSize", fmt.Sprintf("%dx%d", w, h))
	} else if rawSize := firstStringField(obj, "size"); rawSize != "" && !strings.EqualFold(rawSize, "auto") {
		out = applyOpenAIImageSizeField(out, targetPath, rawSize, modelName)
	}

	if bg := firstStringField(obj, "background"); bg != "" {
		out, _ = sjson.SetBytes(out, targetPath+".background", normalizeGeminiImageBackground(bg))
	}
	if task := firstStringField(obj, "task"); task != "" {
		out, _ = sjson.SetBytes(out, targetPath+".task", normalizeGeminiImageTask(task))
	}

	if optsObj := firstObjectField(obj, "image_output_options", "imageOutputOptions"); optsObj.Exists() {
		optsObj.ForEach(func(k, v gjson.Result) bool {
			key := strings.TrimSpace(k.String())
			if key == "" {
				return true
			}
			camel := snakeToCamel(key)
			if camel == "mimeType" && v.Type == gjson.String {
				if mt := normalizeGeminiImageOutputMIMEType(v.String()); mt != "" {
					out, _ = sjson.SetBytes(out, targetPath+".imageOutputOptions.mimeType", mt)
				}
				return true
			}
			out, _ = sjson.SetRawBytes(out, targetPath+".imageOutputOptions."+camel, []byte(v.Raw))
			return true
		})
	}
	if mimeRaw := firstStringField(obj, "output_mime_type", "mime_type", "mimeType", "output_format", "outputFormat"); mimeRaw != "" {
		if mt := normalizeGeminiImageOutputMIMEType(mimeRaw); mt != "" {
			out, _ = sjson.SetBytes(out, targetPath+".imageOutputOptions.mimeType", mt)
		}
	}
	if comp := firstNumberField(obj, "output_compression", "compression_quality", "compressionQuality"); comp.Exists() {
		out, _ = sjson.SetRawBytes(out, targetPath+".imageOutputOptions.compressionQuality", []byte(comp.Raw))
	}

	if !forwardExtras {
		return out
	}

	obj.ForEach(func(k, v gjson.Result) bool {
		key := strings.TrimSpace(k.String())
		if key == "" {
			return true
		}
		switch key {
		case "aspect_ratio", "aspectRatio",
			"image_size", "imageSize", "resolution", "size", "width", "height",
			"background", "task",
			"image_output_options", "imageOutputOptions",
			"output_mime_type", "mime_type", "mimeType", "output_format", "outputFormat",
			"output_compression", "compression_quality", "compressionQuality":
			return true
		}
		camel := snakeToCamel(key)
		if camel != "" {
			out, _ = sjson.SetRawBytes(out, targetPath+"."+camel, []byte(v.Raw))
		}
		return true
	})
	return out
}

func applyOpenAIImageSizeField(out []byte, targetPath, rawSize, modelName string) []byte {
	trimmed := strings.TrimSpace(rawSize)
	if trimmed == "" || strings.EqualFold(trimmed, "auto") {
		return out
	}
	if isPresetResolutionTier(trimmed) {
		out, _ = sjson.SetBytes(out, targetPath+".imageSize", strings.ToUpper(trimmed))
		return out
	}
	if w, h, ok := parseWidthByHeight(trimmed); ok {
		if modelSupportsCustomImageDimensions(modelName) {
			out, _ = sjson.SetBytes(out, targetPath+".imageSize", fmt.Sprintf("%dx%d", w, h))
			return out
		}
		if !gjson.GetBytes(out, targetPath+".aspectRatio").Exists() {
			if ratio := aspectRatioFromDimensions(w, h); ratio != "" {
				out, _ = sjson.SetBytes(out, targetPath+".aspectRatio", ratio)
			}
		}
		return out
	}
	out, _ = sjson.SetBytes(out, targetPath+".imageSize", trimmed)
	return out
}

func modelSupportsCustomImageDimensions(modelName string) bool {
	base := thinking.ParseSuffix(strings.TrimSpace(modelName)).ModelName
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(base)), "models/")
	return base == "gemini-nano-banana-3"
}

func isPresetResolutionTier(value string) bool {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "1K", "2K", "4K", "8K":
		return true
	default:
		return false
	}
}

func normalizeGeminiImageSize(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if isPresetResolutionTier(trimmed) {
		return strings.ToUpper(trimmed)
	}
	if w, h, ok := parseWidthByHeight(trimmed); ok {
		return fmt.Sprintf("%dx%d", w, h)
	}
	return trimmed
}

func parsePositiveDimensions(obj gjson.Result) (int, int, bool) {
	w := parsePositiveIntResult(obj.Get("width"))
	h := parsePositiveIntResult(obj.Get("height"))
	if w > 0 && h > 0 {
		return w, h, true
	}
	return 0, 0, false
}

func parsePositiveIntResult(r gjson.Result) int {
	if !r.Exists() {
		return 0
	}
	switch r.Type {
	case gjson.Number:
		v := int(r.Int())
		if v > 0 {
			return v
		}
	case gjson.String:
		v, errParse := strconv.Atoi(strings.TrimSpace(r.String()))
		if errParse == nil && v > 0 {
			return v
		}
	}
	return 0
}

func parseWidthByHeight(raw string) (int, int, bool) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	parts := strings.Split(normalized, "x")
	if len(parts) != 2 {
		return 0, 0, false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func aspectRatioFromDimensions(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	g := gcdInt(w, h)
	rw, rh := w/g, h/g
	switch fmt.Sprintf("%d:%d", rw, rh) {
	case "1:1", "3:2", "2:3", "4:3", "3:4", "16:9", "9:16", "4:5", "5:4", "21:9":
		return fmt.Sprintf("%d:%d", rw, rh)
	}
	if w == 1792 && h == 1024 {
		return "16:9"
	}
	if w == 1024 && h == 1792 {
		return "9:16"
	}
	return ""
}

func gcdInt(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func normalizeGeminiImageBackground(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "auto":
		return "AUTO"
	case "opaque":
		return "OPAQUE"
	case "transparent":
		return "TRANSPARENT"
	default:
		return trimmed
	}
}

func normalizeGeminiImageTask(raw string) string {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "upscale":
		return "UPSCALE"
	case "svg_layering", "svg-layering":
		return "SVG_LAYERING"
	default:
		return trimmed
	}
}

func normalizeGeminiImageOutputMIMEType(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "png":
		return "image/png"
	case "jpeg", "jpg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "svg", "image/svg+xml":
		// SVG output is triggered by task="SVG_LAYERING", not imageOutputOptions.mimeType.
		return ""
	}
	if strings.HasPrefix(lower, "image/") {
		return trimmed
	}
	return ""
}

func firstStringField(obj gjson.Result, keys ...string) string {
	for _, k := range keys {
		if v := obj.Get(k); v.Exists() && v.Type == gjson.String {
			if s := strings.TrimSpace(v.String()); s != "" {
				return s
			}
		}
	}
	return ""
}

func firstNumberField(obj gjson.Result, keys ...string) gjson.Result {
	for _, k := range keys {
		if v := obj.Get(k); v.Exists() && v.Type == gjson.Number {
			return v
		}
	}
	return gjson.Result{}
}

func firstObjectField(obj gjson.Result, keys ...string) gjson.Result {
	for _, k := range keys {
		if v := obj.Get(k); v.Exists() && v.IsObject() {
			return v
		}
	}
	return gjson.Result{}
}

func snakeToCamel(key string) string {
	if !strings.Contains(key, "_") {
		return key
	}
	parts := strings.Split(key, "_")
	var b strings.Builder
	b.Grow(len(key))
	for _, part := range parts {
		if part == "" {
			continue
		}
		if b.Len() == 0 {
			b.WriteString(part)
			continue
		}
		if part[0] >= 'a' && part[0] <= 'z' {
			b.WriteByte(part[0] - ('a' - 'A'))
			b.WriteString(part[1:])
		} else {
			b.WriteString(part)
		}
	}
	return b.String()
}
