package providers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"

	translate "github.com/kayiik/llm-translate"
	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-extension/pkg/providers/zen"
)

// zenChatForwarded reports a Chat field the gateway's OpenAI-compatible
// transport forwards to Zen, besides the model, messages and stream flag.
func zenChatForwarded(field string) bool {
	switch field {
	case "temperature", "top_p", "max_tokens", "max_completion_tokens", "stop", "tools", "tool_choice",
		"reasoning_effort", "stream_options", "metadata", "parallel_tool_calls", "thinking":
		return true
	}
	return false
}

// zenChat splits a Chat body into its messages and options, as the gateway
// holds a Chat request. The request and the operation decide the model and
// the stream flag, so the body's are dropped.
//
// llm-translate carries a Responses request's max_output_tokens into Chat
// as _max_output_tokens, and the gateway's transport sends it as
// max_completion_tokens unless the request sets a limit of its own, so a
// Responses request a translation.Adapter serves over Chat keeps its limit.
func zenChat(payload map[string]any) ([]map[string]any, map[string]any, error) {
	messages, err := codexMessages(payload["messages"])
	if err != nil {
		return nil, nil, &core.ProviderError{Message: "the OpenCode Zen Chat messages are invalid: " + err.Error(), Class: core.ProviderErrorInvalidRequest, Cause: err}
	}
	options := make(map[string]any, len(payload))
	for key, value := range payload {
		if key != "model" && key != "messages" && key != "stream" {
			options[key] = value
		}
	}
	if limit := options["_max_output_tokens"]; limit != nil {
		delete(options, "_max_output_tokens")
		if options["max_tokens"] == nil && options["max_completion_tokens"] == nil {
			options["max_completion_tokens"] = limit
		}
	}
	return messages, options, nil
}

// zenAdmitChat applies the anonymous admission to a Chat request.
func zenAdmitChat(messages []map[string]any, options map[string]any) ([]map[string]any, map[string]any) {
	admitted := zen.AdmitChat(messages, options)
	if admittedMessages, ok := admitted["messages"].([]map[string]any); ok {
		messages = admittedMessages
		delete(admitted, "messages")
	}
	return messages, admitted
}

// zenChatBody is the body the gateway's transport sends to the Chat
// endpoint: the model, the messages, the stream flag and the forwarded
// fields that are set. Any other field is dropped and reported as an
// advisory loss, except the gateway's internal fields, prefixed "_", which
// never reach a provider.
func zenChatBody(model string, messages []map[string]any, options map[string]any, stream bool) (map[string]any, []core.Loss) {
	body := map[string]any{"model": model, "messages": messages, "stream": stream}
	var losses []core.Loss
	for _, field := range slices.Sorted(maps.Keys(options)) {
		value := options[field]
		switch {
		case value == nil || strings.HasPrefix(field, "_"):
		case zenChatForwarded(field):
			body[field] = value
		default:
			losses = append(losses, core.Loss{
				Path: field, Class: translate.LossDropped, Severity: translate.LossAdvisory,
				Detail: "the OpenCode Zen Chat transport does not forward this field",
			})
		}
	}
	return body, losses
}

// postChat sends a Chat body and returns the open response of a request
// Zen accepted.
func (p *Zen) postChat(ctx context.Context, call zenCall, messages []map[string]any, body map[string]any) (io.ReadCloser, error) {
	header := zenHeaders(call.access, call.identity)
	zenVisionHeader(header, zenChatHasImages(messages))
	response, err := p.post(ctx, "/chat/completions", header, body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 400 {
		raw, _ := readZenResponse(ctx, response)
		return nil, p.statusError(ctx, response, raw, call)
	}
	return response.Body, nil
}

// invokeChat serves Chat on the Chat endpoint. Anonymous access streams
// even a completion, as the gateway does, and assembles it.
func (p *Zen) invokeChat(ctx context.Context, call zenCall) (core.Response, error) {
	messages, options, err := zenChat(call.payload)
	if err != nil {
		return core.Response{}, err
	}
	if call.access.anonymous {
		// The gateway admits an anonymous completion twice: once as a
		// completion and again as the stream it reads it from. The second
		// admission only drops an empty tools list and a tool choice from
		// a first turn, and the request must stay the same.
		messages, options = zenAdmitChat(messages, options)
		messages, options = zenAdmitChat(messages, options)
	}
	body, losses := zenChatBody(call.model, messages, options, call.access.anonymous)
	stream, err := p.postChat(ctx, call, messages, body)
	if err != nil {
		return core.Response{}, err
	}
	defer stream.Close()
	var result []byte
	if call.access.anonymous {
		result, err = p.assembleChat(ctx, stream, call.model)
	} else {
		result, err = readZenChat(ctx, stream)
	}
	if err != nil {
		return core.Response{Losses: losses}, err
	}
	return core.Response{Body: result, ContentType: core.ContentTypeJSON, Losses: losses}, nil
}

// streamChat streams Chat from the Chat endpoint, Zen's records unchanged.
func (p *Zen) streamChat(ctx context.Context, call zenCall) (core.StreamIter, error) {
	messages, options, err := zenChat(call.payload)
	if err != nil {
		return nil, err
	}
	if call.access.anonymous {
		messages, options = zenAdmitChat(messages, options)
	}
	body, losses := zenChatBody(call.model, messages, options, true)
	stream, err := p.postChat(ctx, call, messages, body)
	if err != nil {
		return nil, err
	}
	return &zenStream{events: &zenChatStream{ctx: ctx, body: stream, reader: newSSERecordReader(stream)}, losses: losses}, nil
}

// readZenChat reads a Chat completion and returns it unchanged once it
// checks out as the gateway checks it.
func readZenChat(ctx context.Context, body io.Reader) ([]byte, error) {
	raw, err := readZenBody(ctx, body)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil || len(result) == 0 {
		return nil, zenUpstreamError("OpenCode Zen returned a completion that is not JSON", false, nil)
	}
	if zenSoftError(result) {
		return nil, zenUpstreamError("OpenCode Zen returned an error in a successful response", true, nil)
	}
	choices, _ := result["choices"].([]any)
	if len(choices) == 0 {
		return nil, zenUpstreamError("OpenCode Zen returned a completion without choices", false, nil)
	}
	if _, ok := choices[0].(map[string]any); !ok {
		return nil, zenUpstreamError("OpenCode Zen returned an invalid completion choice", false, nil)
	}
	return raw, nil
}

// zenSoftError reports an error a successful completion carries: a
// nonblank error string, an error object with a nonblank message or none.
func zenSoftError(response map[string]any) bool {
	raw, exists := response["error"]
	if !exists || raw == nil {
		return false
	}
	if message, ok := raw.(string); ok {
		return strings.TrimSpace(message) != ""
	}
	if details, ok := raw.(map[string]any); ok {
		if message, ok := details["message"].(string); ok {
			return strings.TrimSpace(message) != ""
		}
	}
	return true
}

// assembleChat reads a Chat stream into one completion, as the gateway
// answers an anonymous Chat request: the first id, creation time and model
// a chunk carries, the last usage, and the first choice's role, content,
// reasoning and tool calls. The gateway keeps no tool call, which leaves a
// client that did not ask for a stream without the calls it must run, so
// each call is assembled from its fragments here; see zenToolCalls.
//
// A completion that calls a tool finishes with "tool_calls". Its content is
// the stream's text, or null when there is none, as in OpenAI's own
// completions; reasoning does not stand in for a call. Any other completion
// finishes with the stream's own finish reason, or "stop" when it sent
// none, and answers with its reasoning when it has no text, as the gateway
// does. A stream with neither text nor a tool call fails, and may be
// retried.
func (p *Zen) assembleChat(ctx context.Context, body io.Reader, model string) ([]byte, error) {
	reader := newSSERecordReader(body)
	var id, responseModel, finish string
	var created float64
	var content, reasoning strings.Builder
	var usage map[string]any
	calls := zenToolCalls{indexes: map[int64]*zenToolCall{}, ids: map[string]*zenToolCall{}}
	role := "assistant"
	for {
		record, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, zenStreamFailure(ctx, err)
		}
		var chunk map[string]any
		if record.data == "[DONE]" || zenUnmarshal(record.data, &chunk) != nil {
			continue
		}
		if value, ok := chunk["id"].(string); ok && id == "" {
			id = value
		}
		if value, ok := chunk["created"].(json.Number); ok && created == 0 {
			if number, err := value.Float64(); err == nil {
				created = number
			}
		}
		if value, ok := chunk["model"].(string); ok && responseModel == "" {
			responseModel = value
		}
		if value, ok := chunk["usage"].(map[string]any); ok && value != nil {
			usage = value
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		if value, ok := choice["finish_reason"].(string); ok && value != "" {
			finish = value
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		if value, ok := delta["role"].(string); ok && value != "" {
			role = value
		}
		if value, ok := delta["content"].(string); ok {
			content.WriteString(value)
		}
		if value, ok := delta["reasoning"].(string); ok {
			reasoning.WriteString(value)
		} else if value, ok := delta["reasoning_content"].(string); ok {
			reasoning.WriteString(value)
		}
		calls.add(delta["tool_calls"])
	}
	if id == "" {
		id = "chatcmpl-" + model
	}
	if created == 0 {
		created = float64(p.now().Unix())
	}
	if responseModel == "" {
		responseModel = model
	}
	text := content.String()
	message := map[string]any{"role": role}
	if toolCalls := calls.completion(); len(toolCalls) > 0 {
		message["content"], message["tool_calls"] = nil, toolCalls
		if strings.TrimSpace(text) != "" {
			message["content"] = text
		}
		finish = "tool_calls"
	} else {
		if strings.TrimSpace(text) == "" && reasoning.Len() > 0 {
			text = reasoning.String()
		}
		if strings.TrimSpace(text) == "" {
			return nil, zenUpstreamError("the OpenCode Zen stream produced no content", true, nil)
		}
		message["content"] = text
		if finish == "" {
			finish = "stop"
		}
	}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	completion := map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": responseModel,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
	}
	if usage != nil {
		completion["usage"] = usage
	}
	return json.Marshal(completion)
}

// zenUnmarshal decodes JSON as json.Unmarshal does, except that numbers
// stay json.Number, so what a completion carries on from its stream, such
// as usage or tool arguments sent as an object, keeps Zen's digits.
func zenUnmarshal(data string, value any) error {
	decoder := json.NewDecoder(strings.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("the JSON value continues")
	}
	return nil
}

// zenToolCalls assembles the tool calls of a Chat stream's first choice
// from the fragments its deltas carry. Zen sends a call's id, type and name
// with most of its arguments, and the rest of them later under the same
// index. A fragment joins the call its index names; one without an index,
// as some upstreams send, joins the call its id names, and one with
// neither joins the call before it. A call keeps its first id and name and
// joins its argument fragments, but arguments sent as JSON rather than as a
// string, such as an object, are the whole arguments.
type zenToolCalls struct {
	calls   []*zenToolCall
	indexes map[int64]*zenToolCall
	ids     map[string]*zenToolCall
	// last is the call the latest fragment joined, and next the index of a
	// call that arrives without one: past every index before it.
	last *zenToolCall
	next int64
}

// zenToolCall is one call zenToolCalls assembles.
type zenToolCall struct {
	index     int64
	id, name  string
	arguments strings.Builder
}

// add joins the tool_calls of one delta.
func (c *zenToolCalls) add(value any) {
	fragments, _ := value.([]any)
	for _, raw := range fragments {
		fragment, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		call := c.call(fragment)
		function, _ := fragment["function"].(map[string]any)
		if name, _ := function["name"].(string); name != "" && call.name == "" {
			call.name = name
		}
		switch arguments := function["arguments"].(type) {
		case nil:
		case string:
			call.arguments.WriteString(arguments)
		default:
			if text, err := zenJSONText(arguments); err == nil {
				call.arguments.Reset()
				call.arguments.WriteString(text)
			}
		}
		c.last = call
	}
}

// call returns the call a fragment joins, and starts one when it joins
// none.
func (c *zenToolCalls) call(fragment map[string]any) *zenToolCall {
	id, _ := fragment["id"].(string)
	index, indexed := zenToolCallIndex(fragment["index"])
	var call *zenToolCall
	switch {
	case indexed:
		call = c.indexes[index]
	case id != "":
		call = c.ids[id]
	default:
		call = c.last
	}
	if call == nil {
		if !indexed {
			index = c.next
		}
		call = &zenToolCall{index: index}
		c.calls = append(c.calls, call)
		c.next = max(c.next, index+1)
		if indexed {
			c.indexes[index] = call
		}
	}
	if id != "" && call.id == "" {
		call.id = id
		c.ids[id] = call
	}
	return call
}

// completion returns the calls as a completion's message holds them, each of
// type function, in the order of their indexes.
func (c *zenToolCalls) completion() []any {
	calls := slices.Clone(c.calls)
	slices.SortStableFunc(calls, func(a, b *zenToolCall) int { return cmp.Compare(a.index, b.index) })
	result := make([]any, 0, len(calls))
	for _, call := range calls {
		result = append(result, map[string]any{
			"id": call.id, "type": "function",
			"function": map[string]any{"name": call.name, "arguments": call.arguments.String()},
		})
	}
	return result
}

// zenToolCallIndex reads a fragment's index: a whole number, not below zero.
func zenToolCallIndex(value any) (int64, bool) {
	number, _ := value.(json.Number)
	index, err := number.Int64()
	return index, err == nil && index >= 0
}

// zenJSONText encodes a decoded JSON value as JSON text, HTML unescaped as
// zenEncode leaves it.
func zenJSONText(value any) (string, error) {
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(text.String(), "\n"), nil
}
