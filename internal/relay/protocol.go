package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bestruirui/octopus/internal/model"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// buildPassthroughRequest 构造同协议透传的上游请求: 目标地址, 认证和请求体由渠道决定, 客户端的其余请求头和查询参数
// 经 MergeInboundRequest 透传给上游, 其中认证类, 库自管类和逐跳类请求头会被丢弃以免覆盖渠道凭据。
// 地址与认证取自出站转换器对一个占位请求的转换结果, 使透传与跨协议转换共用同一套地址拼接, 避免两处规则分歧;
// openai 与 anthropic 出站转换器会校验模型名非空, 故占位请求必须带本轮真实的上游模型名。
func buildPassthroughRequest(format llm.APIFormat, raw *httpclient.Request, channel model.Channel, outbound transformer.Outbound, modelName string) (*httpclient.Request, error) {
	probeText := "probe"
	probe, err := outbound.TransformRequest(context.Background(), &llm.Request{
		Model:    modelName,
		Messages: []llm.Message{{Role: "user", Content: llm.MessageContent{Content: &probeText}}},
	})
	if err != nil {
		return nil, fmt.Errorf("resolve upstream endpoint: %w", err)
	}

	// Content-Type 属于库自管头, 不会随客户端请求透传, 需按客户端原值显式重建。
	contentType := raw.Headers.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}

	body := raw.Body
	if format == llm.APIFormatAnthropicMessage {
		body = normalizeAnthropicAdaptiveThinking(body, modelName)
	}
	request := httpclient.MergeInboundRequest(&httpclient.Request{
		Method:    raw.Method,
		URL:       probe.URL,
		Headers:   http.Header{"Content-Type": []string{contentType}},
		Body:      body,
		Auth:      probe.Auth,
		APIFormat: format.String(),
	}, raw)
	if userAgent := raw.Headers.Get("User-Agent"); userAgent != "" {
		request.Headers.Set("User-Agent", userAgent)
	}
	request, err = httpclient.FinalizeAuthHeaders(request)
	if err != nil {
		return nil, err
	}
	if err := applyChannelConfig(channel, request); err != nil {
		return nil, err
	}
	return request, nil
}

// fallbackNoneReasoningEffort normalizes unsupported client-side "none" effort
// to low using the field shape of the inbound protocol.
func fallbackNoneReasoningEffort(body []byte, format llm.APIFormat) ([]byte, error) {
	path := "reasoning_effort"
	switch format {
	case llm.APIFormatOpenAIResponse:
		path = "reasoning.effort"
	case llm.APIFormatAnthropicMessage:
		path = "output_config.effort"
	}
	if gjson.GetBytes(body, path).String() != "none" {
		return body, nil
	}
	return sjson.SetBytes(body, path, "low")
}

// normalizeAnthropicAdaptiveThinking upgrades legacy thinking only for Claude Opus 5.5,
// whose API requires adaptive thinking and an output effort value. A token budget has no
// direct effort equivalent, so use high when the client did not choose an effort.
func normalizeAnthropicAdaptiveThinking(body []byte, modelName string) []byte {
	name := strings.ToLower(strings.TrimSpace(modelName))
	if name != "claude-opus-5-5" && !strings.HasPrefix(name, "claude-opus-5-5-") {
		return body
	}
	var payload struct {
		Thinking struct {
			Type string `json:"type"`
		} `json:"thinking"`
		OutputConfig *struct {
			Effort string `json:"effort"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || (payload.Thinking.Type != "enabled" && payload.Thinking.Type != "adaptive") {
		return body
	}
	normalized, err := sjson.SetBytes(body, "thinking.type", "adaptive")
	if err != nil {
		return body
	}
	normalized, err = sjson.DeleteBytes(normalized, "thinking.budget_tokens")
	if err != nil {
		return body
	}
	if payload.OutputConfig == nil || payload.OutputConfig.Effort == "" {
		normalized, err = sjson.SetBytes(normalized, "output_config.effort", "high")
		if err != nil {
			return body
		}
	}
	return normalized
}

// inspectStreamEvent 判断一个客户端协议流事件是否结束了整个响应流, 并识别以事件形式下发的上游错误。
// 返回 true 表示流已结束; 返回的 error 非空表示该事件本身即失败, 本轮不可提交。
func inspectStreamEvent(format llm.APIFormat, event *httpclient.StreamEvent) (bool, error) {
	if event == nil || len(event.Data) == 0 {
		return false, nil
	}

	switch format {
	case llm.APIFormatOpenAIChatCompletion:
		if bytes.Equal(event.Data, llm.DoneStreamEvent.Data) {
			return true, nil
		}
		var failure openai.OpenAIError
		if err := json.Unmarshal(event.Data, &failure); err != nil {
			return true, fmt.Errorf("decode openai stream event: %w", err)
		}
		if event.Type == "error" || failure.Detail.Message != "" || failure.Detail.Type != "" || failure.Detail.Code != "" {
			if failure.Detail.Message == "" {
				failure.Detail.Message = "openai stream error"
			}
			return true, &llm.ResponseError{Detail: failure.Detail}
		}
		return false, nil

	case llm.APIFormatOpenAIResponse:
		var parsed responses.StreamEvent
		if err := json.Unmarshal(event.Data, &parsed); err != nil {
			return true, fmt.Errorf("decode responses stream event: %w", err)
		}
		switch parsed.Type {
		case responses.StreamEventTypeResponseCompleted:
			return true, validateResponsesOutcome(parsed.Response)
		case responses.StreamEventTypeResponseFailed:
			if parsed.Response != nil && parsed.Response.Error != nil {
				return true, &llm.ResponseError{Detail: llm.ErrorDetail{Code: parsed.Response.Error.Code, Message: parsed.Response.Error.Message, Type: parsed.Response.Error.Type}}
			}
			return true, &llm.ResponseError{Detail: llm.ErrorDetail{Message: "response failed", Type: "response_failed"}}
		case responses.StreamEventTypeResponseIncomplete:
			// 达到输出上限或内容过滤仍是有效终态；保留部分内容、停止原因与用量，不能自动重试。
			return true, validateResponsesOutcome(parsed.Response)
		case responses.StreamEventTypeResponseCancelled:
			return true, &llm.ResponseError{Detail: llm.ErrorDetail{Message: "response cancelled", Type: "response_cancelled"}}
		case responses.StreamEventTypeError:
			if parsed.Message == "" {
				parsed.Message = "responses stream error"
			}
			return true, &llm.ResponseError{Detail: llm.ErrorDetail{Code: parsed.Code, Message: parsed.Message, Type: "stream_error"}}
		default:
			return false, nil
		}

	case llm.APIFormatAnthropicMessage:
		var parsed anthropic.StreamEvent
		if err := json.Unmarshal(event.Data, &parsed); err != nil {
			return true, fmt.Errorf("decode anthropic stream event: %w", err)
		}
		if parsed.Type == "" {
			return true, errors.New("anthropic stream event type is empty")
		}
		// SSE 事件名与正文类型不一致说明流已错乱, 不能继续按协议解析。
		if event.Type != "" && event.Type != parsed.Type {
			return true, fmt.Errorf("anthropic stream event type mismatch: %s != %s", event.Type, parsed.Type)
		}
		if parsed.Type == "message_stop" {
			return true, nil
		}
		if parsed.Type == "error" {
			var failure anthropic.AnthropicError
			if err := json.Unmarshal(event.Data, &failure); err != nil {
				return true, fmt.Errorf("decode anthropic stream error: %w", err)
			}
			if failure.Error.Message == "" {
				failure.Error.Message = "anthropic stream error"
			}
			return true, &llm.ResponseError{Detail: llm.ErrorDetail{Message: failure.Error.Message, Type: failure.Error.Type, RequestID: failure.RequestID}}
		}
		return false, nil

	default:
		return false, nil
	}
}

// validateResponse 检查统一响应中需要在提交前判定为失败的终止原因; 仅 Responses 协议会以正常响应下发这类终态。
func validateResponse(format llm.APIFormat, response *llm.Response) error {
	if response == nil {
		return errors.New("upstream response is empty")
	}
	if format != llm.APIFormatOpenAIResponse || len(response.Choices) == 0 || response.Choices[0].FinishReason == nil {
		return nil
	}
	switch *response.Choices[0].FinishReason {
	case "error":
		return &llm.ResponseError{Detail: llm.ErrorDetail{Message: "response failed", Type: "response_failed"}}
	case "cancelled":
		return &llm.ResponseError{Detail: llm.ErrorDetail{Message: "response cancelled", Type: "response_cancelled"}}
	default:
		return nil
	}
}

// validateResponsesOutcome checks the original status before tool-call conversion
// can overwrite it. Incomplete is a valid final response, not a channel failure.
func validateResponsesOutcome(response *responses.Response) error {
	if response == nil {
		return nil
	}
	if response.Error != nil {
		return &llm.ResponseError{Detail: llm.ErrorDetail{Code: response.Error.Code, Message: response.Error.Message, Type: response.Error.Type}}
	}
	if response.Status == nil {
		return nil
	}
	switch *response.Status {
	case "", "completed", "incomplete":
		return nil
	default:
		return &llm.ResponseError{Detail: llm.ErrorDetail{Message: "response " + *response.Status, Type: "response_" + *response.Status}}
	}
}
