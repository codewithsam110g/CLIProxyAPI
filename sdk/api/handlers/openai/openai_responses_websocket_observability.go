package openai

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/observability"
)

// recorderCaptureSettings returns the recorder's settings with defaults applied.
func recorderCaptureSettings(rec observability.Recorder) observability.ClickHouseConfig {
	if provider, ok := rec.(interface{ RuntimeConfig() observability.Config }); ok && provider != nil {
		return provider.RuntimeConfig().WithDefaults().ClickHouse
	}
	return observability.DefaultConfig().ClickHouse
}

func recordResponsesWebsocketTurn(
	rec observability.Recorder,
	c *gin.Context,
	requestJSON []byte,
	obsCap *observability.RequestCapture,
	collector *observability.ResponsesEventCollector,
	turnStart time.Time,
	firstEventAt time.Time,
	modelName string,
	sessionID string,
	fallbackAuthID string,
	fallbackAuthLabel string,
	fallbackProvider string,
	forwardErrMsg *interfaces.ErrorMessage,
	errForward error,
) {
	if rec == nil || !rec.Enabled() || collector == nil {
		return
	}
	capture := recorderCaptureSettings(rec)
	path := "/v1/responses"
	clientIP := ""
	headerProject := ""
	if c != nil {
		if c.Request != nil && c.Request.URL != nil && c.Request.URL.Path != "" {
			path = c.Request.URL.Path
		}
		clientIP = c.ClientIP()
		if c.Request != nil {
			headerProject = strings.TrimSpace(c.GetHeader("X-Project"))
			if headerProject == "" {
				headerProject = c.GetHeader("X-Workspace")
			}
		}
	}

	extractedReq := observability.ExtractRequest(observability.ProtocolOpenAIResponses, path, requestJSON)
	extractedResp := collector.Result()
	snap := obsCap.Snapshot()

	requestedModel := strings.TrimSpace(extractedReq.RequestedModel)
	if requestedModel == "" {
		requestedModel = strings.TrimSpace(modelName)
	}
	servingModel := snap.ServingModel
	if servingModel == "" {
		servingModel = extractedResp.ServingModel
	}
	if snap.SessionID != "" {
		sessionID = snap.SessionID
	}
	if snap.ClientIP != "" {
		clientIP = snap.ClientIP
	}
	authID := snap.AuthID
	if authID == "" {
		authID = fallbackAuthID
	}
	accountLabel := snap.AccountLabel
	if accountLabel == "" {
		accountLabel = fallbackAuthLabel
	}
	provider := snap.Provider
	if provider == "" {
		provider = fallbackProvider
	}

	statusCode := uint16(http.StatusOK)
	errorClass := extractedResp.ErrorClass
	errorMessage := extractedResp.ErrorMessage
	if forwardErrMsg != nil {
		if forwardErrMsg.StatusCode > 0 {
			statusCode = uint16(forwardErrMsg.StatusCode)
		} else {
			statusCode = http.StatusInternalServerError
		}
		if errorMessage == "" && forwardErrMsg.Error != nil {
			errorMessage = forwardErrMsg.Error.Error()
		}
		if errorClass == "" {
			errorClass = http.StatusText(int(statusCode))
		}
	} else if errForward != nil && errorMessage == "" {
		errorMessage = errForward.Error()
		if statusCode == http.StatusOK && errorClass == "" {
			errorClass = "websocket_error"
		}
	}

	latency := time.Since(turnStart)
	var latencyMS, ttftMS uint32
	if latency > 0 {
		latencyMS = uint32(latency / time.Millisecond)
	}
	if !firstEventAt.IsZero() && firstEventAt.After(turnStart) {
		ttftMS = uint32(firstEventAt.Sub(turnStart) / time.Millisecond)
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

	var reqBodyStr, respBodyStr string
	var bodyTruncated uint8
	hasErr := errorClass != "" || errorMessage != ""
	if observability.ShouldStoreRawBodies(capture.CaptureBodiesMode, int(statusCode)) || (capture.CaptureBodiesMode == observability.CaptureBodiesErrors && hasErr) {
		// Strip media before truncating, while the request is still valid JSON.
		storedReq := requestJSON
		if capture.StripBase64Media {
			storedReq = observability.StripBase64Media(storedReq)
		}
		truncReq, tReq := observability.TruncateUTF8(storedReq, capture.MaxBodyBytes)
		if tReq {
			bodyTruncated = 1
		}
		reqBodyStr = string(truncReq)
		rawResp, tResp := collector.RawBody()
		if tResp {
			bodyTruncated = 1
		}
		if capture.StripBase64Media {
			rawResp = observability.StripBase64MediaString(rawResp)
		}
		respBodyStr = rawResp
	}

	rec.RecordRequest(observability.RequestRecord{
		TS:                    turnStart,
		Source:                observability.SourceLive,
		RequestID:             snap.RequestID,
		SessionID:             sessionID,
		ParentSessionID:       snap.ParentSessionID,
		CallerScope:           snap.CallerScope,
		ClientIP:              clientIP,
		Project:               observability.ExtractProject(headerProject, extractedReq.SystemPrompt, extractedReq.MessagesJSON, requestJSON),
		Endpoint:              path,
		Protocol:              observability.ProtocolOpenAIResponses,
		Stream:                1,
		RequestedModel:        requestedModel,
		ServingModel:          servingModel,
		Provider:              provider,
		AuthID:                authID,
		AccountLabel:          accountLabel,
		RouteReason:           snap.RouteReason,
		StatusCode:            statusCode,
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
