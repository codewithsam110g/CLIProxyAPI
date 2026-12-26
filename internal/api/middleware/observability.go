package middleware

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
)

// ObservabilityMiddleware captures full unredacted conversation content, timing,
// TTFT, routing metadata, and usage for model inference HTTP/SSE routes while
// never storing HTTP transport authentication secrets.
// It is fail-open and becomes a zero-cost passthrough when recorder is nil or disabled.
func ObservabilityMiddleware(recorderProvider func() (observability.Recorder, observability.Config)) gin.HandlerFunc {
	return func(c *gin.Context) {
		if recorderProvider == nil || c == nil || c.Request == nil || c.Request.URL == nil {
			c.Next()
			return
		}
		recorder, cfg := recorderProvider()
		if recorder == nil || !recorder.Enabled() {
			c.Next()
			return
		}

		path := c.Request.URL.Path
		if !shouldObserveModelRequest(c.Request) {
			c.Next()
			return
		}
		protocol := observability.DetectProtocol(path)
		if protocol == "" {
			c.Next()
			return
		}

		maxBodyBytes := cfg.ClickHouse.MaxBodyBytes
		if maxBodyBytes <= 0 {
			maxBodyBytes = observability.DefaultMaxBodyBytes
		}
		captureMode := cfg.ClickHouse.EffectiveCaptureBodiesMode()

		// Extraction reads further than the stored body limit so that prompts, messages
		// and the project survive when only the raw body has to be cut.
		extractLimit := max(maxBodyBytes, observability.DefaultMaxExtractBytes)

		reqBody, reqTruncated, errRead := readAndRestoreRequestBody(c.Request, extractLimit)
		if errRead != nil {
			c.Next()
			return
		}
		// Decode zstd request bodies when present so extracted prompts/messages are readable.
		decodedReqBody := reqBody
		if len(reqBody) > 0 && strings.EqualFold(strings.TrimSpace(c.Request.Header.Get("Content-Encoding")), "zstd") {
			decodedReqBody = decodeCapturedRequestBodyForLogWithLimit(reqBody, c.Request.Header.Get("Content-Encoding"), int64(extractLimit))
		}

		requestID := strings.TrimSpace(logging.GetGinRequestID(c))
		if requestID == "" {
			requestID = strings.TrimSpace(c.GetHeader("X-Request-Id"))
		}
		startTime := time.Now().UTC()

		obsCap := observability.NewRequestCapture(requestID)
		obsCap.SetIdentity(
			strings.TrimSpace(c.GetHeader("X-Session-Id")),
			"",
			"",
			c.ClientIP(),
		)
		c.Request = c.Request.WithContext(observability.WithRequestCapture(c.Request.Context(), obsCap))

		wrapper := newObservabilityResponseWriter(c.Writer, maxBodyBytes)
		c.Writer = wrapper

		c.Next()

		latency := time.Since(startTime)
		statusCode := wrapper.Status()
		if statusCode == 0 {
			statusCode = http.StatusOK
		}
		contentType := strings.ToLower(wrapper.Header().Get("Content-Type"))
		isSSE := strings.Contains(contentType, "text/event-stream")

		extractedReq := observability.ExtractRequest(protocol, path, decodedReqBody)
		extractedResp := observability.ExtractResponse(protocol, isSSE, wrapper.captured.Bytes())
		headerProject := strings.TrimSpace(c.GetHeader("X-Project"))
		if headerProject == "" {
			headerProject = c.GetHeader("X-Workspace")
		}
		project := observability.ExtractProject(headerProject, extractedReq.SystemPrompt, extractedReq.MessagesJSON, decodedReqBody)

		snap := obsCap.Snapshot()
		if snap.RequestID != "" {
			requestID = snap.RequestID
		}

		requestedModel := extractedReq.RequestedModel
		if requestedModel == "" {
			requestedModel = snap.RequestedModel
		}
		servingModel := snap.ServingModel
		if servingModel == "" {
			servingModel = extractedResp.ServingModel
		}

		var streamFlag uint8
		if extractedReq.Stream || isSSE {
			streamFlag = 1
		}

		var ttftMS uint32
		if !wrapper.firstWriteAt.IsZero() && wrapper.firstWriteAt.After(startTime) {
			ttftMS = uint32(wrapper.firstWriteAt.Sub(startTime) / time.Millisecond)
		}

		latencyMS := uint32(0)
		if latency > 0 {
			latencyMS = uint32(latency / time.Millisecond)
		}

		attemptCount := snap.AttemptCount
		if attemptCount == 0 {
			attemptCount = 1
		}

		var inTok, cacheReadTok, cacheWriteTok, outTok, reasonTok int64
		usageQuality := ""
		if snap.HasCanonicalUsage {
			inTok = snap.InputTokens
			cacheReadTok = snap.CacheReadTokens
			cacheWriteTok = snap.CacheWriteTokens
			outTok = snap.OutputTokens
			reasonTok = snap.ReasoningTokens
			usageQuality = snap.UsageQuality
		} else if extractedResp.HasUsage {
			inTok = extractedResp.InputTokens
			cacheReadTok = extractedResp.CacheReadTokens
			cacheWriteTok = extractedResp.CacheWriteTokens
			outTok = extractedResp.OutputTokens
			reasonTok = extractedResp.ReasoningTokens
			usageQuality = extractedResp.UsageQuality
		}

		errorClass := extractedResp.ErrorClass
		errorMessage := extractedResp.ErrorMessage
		if statusCode >= http.StatusBadRequest && errorClass == "" {
			errorClass = http.StatusText(statusCode)
		}

		var reqBodyStr, respBodyStr string
		var bodyTruncated uint8
		hasErr := errorClass != "" || errorMessage != ""
		if observability.ShouldStoreRawBodies(captureMode, statusCode) || (captureMode == observability.CaptureBodiesErrors && hasErr) {
			if reqTruncated || wrapper.truncated {
				bodyTruncated = 1
			}
			// Strip media before truncating, while the bodies are still valid JSON.
			storedReq, storedResp := decodedReqBody, wrapper.captured.Bytes()
			if cfg.ClickHouse.StripBase64Media {
				storedReq = observability.StripBase64Media(storedReq)
				storedResp = observability.StripBase64Media(storedResp)
			}
			reqTrunc, tReq := observability.TruncateUTF8(storedReq, maxBodyBytes)
			if tReq {
				bodyTruncated = 1
			}
			reqBodyStr = string(reqTrunc)

			respTrunc, tResp := observability.TruncateUTF8(storedResp, maxBodyBytes)
			if tResp {
				bodyTruncated = 1
			}
			respBodyStr = string(respTrunc)
		}

		// Only the URL path is recorded; query strings (e.g. ?key=) are never stored.
		recorder.RecordRequest(observability.RequestRecord{
			TS:                    startTime,
			Source:                observability.SourceLive,
			RequestID:             requestID,
			SessionID:             snap.SessionID,
			ParentSessionID:       snap.ParentSessionID,
			CallerScope:           snap.CallerScope,
			ClientIP:              snap.ClientIP,
			Project:               project,
			Endpoint:              path,
			Protocol:              protocol,
			Stream:                streamFlag,
			RequestedModel:        requestedModel,
			ServingModel:          servingModel,
			Provider:              snap.Provider,
			AuthID:                snap.AuthID,
			AccountLabel:          snap.AccountLabel,
			RouteReason:           snap.RouteReason,
			StatusCode:            uint16(statusCode),
			ErrorClass:            errorClass,
			ErrorMessage:          errorMessage,
			LatencyMS:             latencyMS,
			TTFTMS:                ttftMS,
			AttemptCount:          attemptCount,
			InputTokens:           inTok,
			CacheReadTokens:       cacheReadTok,
			CacheWriteTokens:      cacheWriteTok,
			OutputTokens:          outTok,
			ReasoningTokens:       reasonTok,
			UsageQuality:          usageQuality,
			SystemPrompt:          extractedReq.SystemPrompt,
			UserPreview:           extractedReq.UserPreview,
			AssistantPreview:      extractedResp.AssistantPreview,
			MessagesJSON:          extractedReq.MessagesJSON,
			ResponseText:          extractedResp.ResponseText,
			ResponseThinking:      extractedResp.ResponseThinking,
			ResponseToolCallsJSON: extractedResp.ResponseToolCallsJSON,
			RequestBodyJSON:       reqBodyStr,
			ResponseBodyJSON:      respBodyStr,
			BodyTruncated:         bodyTruncated,
		})
	}
}

func shouldObserveModelRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.Method != http.MethodPost {
		return false
	}
	// WebSocket upgrades are captured turn-by-turn inside the Responses WS handler.
	if strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket") {
		return false
	}
	path := req.URL.Path
	switch {
	case path == "/v1/chat/completions",
		path == "/v1/completions",
		path == "/v1/messages",
		path == "/v1/messages/count_tokens",
		path == "/v1/responses",
		path == "/v1/responses/compact",
		path == "/v1/alpha/search",
		path == "/backend-api/codex/responses",
		path == "/backend-api/codex/responses/compact",
		path == "/backend-api/codex/alpha/search",
		path == "/v1beta/interactions",
		strings.HasPrefix(path, "/v1beta/models/"):
		return true
	default:
		return false
	}
}

func readAndRestoreRequestBody(req *http.Request, maxCaptureBytes int) ([]byte, bool, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, false, nil
	}
	origBody := req.Body
	// Read up to maxCaptureBytes+1 to know if capture truncated without discarding remaining bytes for upstream.
	limit := int64(maxCaptureBytes)
	buf := make([]byte, 0)
	if limit > 0 {
		data, err := io.ReadAll(io.LimitReader(origBody, limit+1))
		if err != nil {
			req.Body = origBody
			return nil, false, err
		}
		if int64(len(data)) <= limit {
			req.Body = io.NopCloser(bytes.NewReader(data))
			return data, false, nil
		}
		// Preserve full request stream for upstream while capping captured copy.
		req.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(data), origBody),
			Closer: origBody,
		}
		truncated, _ := observability.TruncateUTF8(data[:limit], maxCaptureBytes)
		return truncated, true, nil
	}
	data, err := io.ReadAll(origBody)
	if err != nil {
		return nil, false, err
	}
	req.Body = io.NopCloser(bytes.NewReader(data))
	buf = data
	return buf, false, nil
}

type observabilityResponseWriter struct {
	gin.ResponseWriter
	captured     bytes.Buffer
	maxBytes     int
	truncated    bool
	firstWriteAt time.Time
	statusCode   int
}

func newObservabilityResponseWriter(w gin.ResponseWriter, maxBytes int) *observabilityResponseWriter {
	return &observabilityResponseWriter{
		ResponseWriter: w,
		maxBytes:       maxBytes,
	}
}

func (w *observabilityResponseWriter) recordBytes(p []byte) {
	if len(p) == 0 {
		return
	}
	if w.firstWriteAt.IsZero() {
		w.firstWriteAt = time.Now().UTC()
	}
	if w.maxBytes <= 0 || w.truncated {
		return
	}
	remaining := w.maxBytes - w.captured.Len()
	if remaining <= 0 {
		w.truncated = true
		return
	}
	if len(p) > remaining {
		w.captured.Write(p[:remaining])
		w.truncated = true
		return
	}
	w.captured.Write(p)
}

func (w *observabilityResponseWriter) WriteHeader(code int) {
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *observabilityResponseWriter) Write(p []byte) (int, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.recordBytes(p[:n])
	}
	return n, err
}

func (w *observabilityResponseWriter) WriteString(s string) (int, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	n, err := w.ResponseWriter.WriteString(s)
	if n > 0 {
		w.recordBytes([]byte(s[:n]))
	}
	return n, err
}

func (w *observabilityResponseWriter) Status() int {
	if w.statusCode != 0 {
		return w.statusCode
	}
	return w.ResponseWriter.Status()
}

func (w *observabilityResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *observabilityResponseWriter) FlushError() error {
	if flusher, ok := w.ResponseWriter.(interface{ FlushError() error }); ok {
		return flusher.FlushError()
	}
	w.Flush()
	return nil
}

func (w *observabilityResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

func (w *observabilityResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
