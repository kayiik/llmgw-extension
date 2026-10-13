package providers

import (
	"encoding/json"
	"maps"
	"slices"

	translate "github.com/kayiik/llm-translate"
	core "github.com/kayiik/llmgw-core"
)

// codexChatFields applies the gateway's Chat field policy to a Chat
// Completions body. It returns the payload the Codex conversion takes, which
// is the messages, the tools, the tool choice and whether tool calls run in
// parallel, a response format asking for JSON, and a prompt cache key, and
// the fields it dropped as advisory losses at their paths.
//
// The official Codex client sends no length or sampling hints, so
// max_tokens, temperature, top_p, stop and every other field the Codex
// Responses transport cannot carry are dropped rather than refused. A field
// that changes the structure of the answer is refused, unless its value is
// what Codex does anyway, and then it is dropped too, or it is a
// response_format the conversion sends as the Responses text.format. Fields
// are read in order, so the refusal and the losses do not depend on map
// order.
func codexChatFields(body map[string]any) (map[string]any, []core.Loss, error) {
	chat := make(map[string]any, 6)
	var losses []core.Loss
	for _, field := range slices.Sorted(maps.Keys(body)) {
		value := body[field]
		switch field {
		case "model", "stream":
			// The request's model and the operation decide these.
			continue
		case "messages":
			chat[field] = value
			continue
		case "tools", "tool_choice", "parallel_tool_calls":
			// Codex takes these over Responses as the official client
			// sends them there.
			if value != nil {
				chat[field] = value
				continue
			}
		case "response_format":
			// Codex takes structured output as the Responses text.format,
			// which the official client sends for an output schema. Any
			// other format but text is refused below.
			if codexTextFormat(value) {
				chat[field] = value
				continue
			}
		case "prompt_cache_key":
			if key, _ := value.(string); key != "" {
				chat[field] = key
				continue
			}
		}
		if value == nil {
			continue
		}
		detail := "the Codex Responses transport does not carry this Chat field"
		if structuralChatField(field) {
			if !chatFieldDefault(field, value) {
				return nil, nil, &core.ProviderError{
					Message: "Chat field " + field + " is not supported by the Codex Responses transport",
					Class:   core.ProviderErrorUnsupported, Classification: core.ProviderErrorClassification{FailoverEligible: true},
				}
			}
			detail = "Codex already behaves as this value asks"
		}
		losses = append(losses, core.Loss{Path: field, Class: translate.LossDropped, Severity: translate.LossAdvisory, Detail: detail})
	}
	return chat, losses, nil
}

// structuralChatField reports a Chat field that changes the structure of
// the answer, which neither Codex nor Antigravity drops silently.
func structuralChatField(field string) bool {
	switch field {
	case "response_format", "n", "logprobs", "top_logprobs", "audio", "modalities", "prediction", "tool_choice", "parallel_tool_calls":
		return true
	}
	return false
}

// codexTextFormat reports a response_format that the Responses conversion
// sends as text.format: a JSON object, or a JSON schema with no member but
// those both APIs define. llm-translate decides, so Codex carries exactly
// the formats the conversion carries, and refuses the ones it would report
// as a material loss rather than send.
func codexTextFormat(value any) bool {
	return translate.ChatToResponses("", nil, map[string]any{"response_format": value}, false)["text"] != nil
}

// chatFieldDefault reports a structural field set to what Codex and
// Antigravity do anyway: one choice, no log probabilities, parallel and
// automatic tool calls, text only.
func chatFieldDefault(field string, value any) bool {
	switch field {
	case "n":
		return codexChatInt(value) == 1
	case "logprobs", "parallel_tool_calls":
		enabled, ok := value.(bool)
		return ok && enabled == (field == "parallel_tool_calls")
	case "tool_choice":
		return value == "auto"
	case "modalities":
		list, ok := value.([]any)
		return ok && len(list) == 1 && list[0] == "text"
	case "response_format":
		format, ok := value.(map[string]any)
		return ok && format["type"] == "text"
	}
	return false
}

// codexChatInt reads a JSON number as the gateway reads it, truncating a
// fraction.
func codexChatInt(value any) int {
	switch number := value.(type) {
	case float64:
		return int(number)
	case int:
		return number
	case int64:
		return int(number)
	case json.Number:
		if parsed, err := number.Int64(); err == nil {
			return int(parsed)
		}
		if parsed, err := number.Float64(); err == nil {
			return int(parsed)
		}
	}
	return 0
}
