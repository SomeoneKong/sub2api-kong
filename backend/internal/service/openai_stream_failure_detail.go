package service

import (
	"bytes"
	"strings"

	"github.com/tidwall/gjson"
)

// 流内失败事件写进错误日志时只取与失败有关的字段。response.failed 带着整个响应对象，其中的 instructions、output、tools
// 等是对话内容；error 里也可能附有不该留存的审查说明。对话内容又排在 error 前面，按字节截断只会留下内容、丢掉原因。
var (
	openAIStreamFailureErrorFields = jsonFieldPickers{
		"code": pickJSONScalar, "type": pickJSONScalar, "message": pickJSONScalar, "param": pickJSONScalar,
		"status": pickJSONScalar, "status_code": pickJSONScalar,
		"plan_type": pickJSONScalar, "resets_at": pickJSONScalar, "resets_in_seconds": pickJSONScalar,
		"retry_after": pickJSONScalar,
		"headers":     jsonFieldPickers{"retry-after": pickJSONScalar, "Retry-After": pickJSONScalar}.pick,
	}
	openAIStreamFailureResponseFields = jsonFieldPickers{
		"id": pickJSONScalar, "object": pickJSONScalar, "status": pickJSONScalar, "created_at": pickJSONScalar,
		"model": pickJSONScalar, "service_tier": pickJSONScalar,
		"error":              pickOpenAIStreamFailureError,
		"incomplete_details": jsonFieldPickers{"reason": pickJSONScalar}.pick,
		"output":             pickEmptyJSONArray,
	}
	openAIStreamFailureEventFields = jsonFieldPickers{
		"type": pickJSONScalar, "sequence_number": pickJSONScalar, "event_id": pickJSONScalar,
		"code": pickJSONScalar, "message": pickJSONScalar, "param": pickJSONScalar, "detail": pickJSONScalar,
		"status": pickJSONScalar, "status_code": pickJSONScalar,
		"error":    pickOpenAIStreamFailureError,
		"response": openAIStreamFailureResponseFields.pick,
	}
)

// openAIStreamFailureDetail 返回失败事件中与失败有关的部分。纯文本原样返回；残缺的 JSON 分不出哪些是对话内容，不返回。
func openAIStreamFailureDetail(payload []byte) string {
	if gjson.ValidBytes(payload) {
		if event := parseRawJSONView(payload); event.IsObject() {
			return openAIStreamFailureEventFields.pick(event)
		}
	}
	if trimmed := bytes.TrimSpace(payload); len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		return ""
	}
	return string(payload)
}

// jsonFieldPickers 按字段名取 JSON 对象的一部分，保持原文与原来的次序；取不到的字段略去，一个都没有时返回空串。
type jsonFieldPickers map[string]func(gjson.Result) string

func (p jsonFieldPickers) pick(object gjson.Result) string {
	if !object.IsObject() {
		return ""
	}
	var out strings.Builder
	_ = out.WriteByte('{')
	object.ForEach(func(key, value gjson.Result) bool {
		pick, ok := p[key.String()]
		if !ok {
			return true
		}
		raw := pick(value)
		if raw == "" {
			return true
		}
		if out.Len() > 1 {
			_ = out.WriteByte(',')
		}
		_, _ = out.WriteString(key.Raw + ":" + raw)
		return true
	})
	if out.Len() == 1 {
		return ""
	}
	_ = out.WriteByte('}')
	return out.String()
}

func pickJSONScalar(value gjson.Result) string {
	if value.Type == gjson.Null || value.Type == gjson.JSON {
		return ""
	}
	return value.Raw
}

// pickEmptyJSONArray 只留空数组：看得出失败前没有产出，又不带内容。
func pickEmptyJSONArray(value gjson.Result) string {
	if !value.IsArray() || strings.Trim(value.Raw, "[] \t\r\n") != "" {
		return ""
	}
	return "[]"
}

func pickOpenAIStreamFailureError(value gjson.Result) string {
	if value.IsObject() {
		return openAIStreamFailureErrorFields.pick(value)
	}
	return pickJSONScalar(value)
}
