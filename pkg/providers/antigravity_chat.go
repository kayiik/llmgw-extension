package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"slices"

	translate "github.com/kayiik/llm-translate"
	core "github.com/kayiik/llmgw-core"
)

// antigravityChatPayload applies the gateway's Chat field policy for
// Antigravity to a Chat Completions body. It returns the payload the
// gateway's Chat facade hands the legacy adapter, which is the messages
// and, when set, max_tokens, temperature and tools, so the request reaches
// Cloud Code Assist as the gateway sends it, with a response_format that
// asks for JSON besides; see antigravityResponseFormat.
//
// Every other field is dropped, as the gateway drops it, and reported at
// its path. A field that changes the structure of the answer, such as n or
// a response_format Gemini cannot be asked for, is a material loss unless
// it asks for what Antigravity does anyway; any other field, such as top_p,
// stop or max_completion_tokens, is an advisory one. Fields are read in
// order, so the losses do not depend on map order.
func antigravityChatPayload(request core.Request) (map[string]any, []core.Loss, error) {
	body, err := antigravityChatBody(request)
	if err != nil {
		return nil, nil, err
	}
	// The gateway sends an absent message list as an empty one.
	payload := map[string]any{"messages": []any{}}
	var losses []core.Loss
	for _, field := range slices.Sorted(maps.Keys(body)) {
		value := body[field]
		switch field {
		case "model", "stream":
			// The request's model and the operation decide these.
			continue
		case "messages", "max_tokens", "temperature", "tools":
			if value != nil {
				payload[field] = value
			}
			continue
		case "response_format":
			// mapAntigravityRequest sends a format asking for JSON as
			// Gemini's structured output. Text, which Gemini answers in
			// anyway, and a format Gemini cannot be asked for are dropped
			// below.
			if format, ok := antigravityResponseFormat(value); ok && format.mimeType != "" {
				payload[field] = value
				losses = append(losses, format.losses...)
				continue
			}
		}
		if value == nil {
			continue
		}
		loss := core.Loss{Path: field, Class: translate.LossDropped, Severity: translate.LossAdvisory, Detail: "Antigravity does not send this Chat field"}
		if structuralChatField(field) {
			if chatFieldDefault(field, value) {
				loss.Detail = "Antigravity already behaves as this value asks"
			} else {
				loss.Severity = translate.LossMaterial
			}
		}
		losses = append(losses, loss)
	}
	return payload, translate.NewReport(losses...).Losses, nil
}

// antigravityFormat is the structured output a response_format asks Gemini
// for, and the losses of what Gemini takes no part of.
type antigravityFormat struct {
	// mimeType is application/json for JSON, and empty for text.
	mimeType string
	// schema is a json_schema format's JSON Schema, as the request holds it.
	schema map[string]any
	losses []core.Loss
}

// antigravityResponseFormat maps a Chat response_format to the generation
// config Gemini CLI sends Code Assist for structured output: responseMimeType
// application/json for json_object and json_schema, and a json_schema
// format's schema, as written, in responseJsonSchema, which takes JSON
// Schema itself where responseSchema takes only an OpenAPI subset of it. A
// text format maps to nothing, since Gemini answers in text anyway.
//
// Gemini takes a response schema without a name or a description, and has
// no strict mode, so a json_schema format's name and description, and its
// strict unless that is false, are reported as advisory losses: the answer
// still has the structure the schema describes. ok is false for a format
// Gemini cannot be asked for: one that is not an object, of another type,
// without a schema object, or with a member that neither the format nor its
// json_schema defines.
func antigravityResponseFormat(value any) (format antigravityFormat, ok bool) {
	object, isObject := value.(map[string]any)
	if !isObject {
		return antigravityFormat{}, false
	}
	switch object["type"] {
	case "text":
		return antigravityFormat{}, antigravityOnlyMembers(object, "type")
	case "json_object":
		return antigravityFormat{mimeType: "application/json"}, antigravityOnlyMembers(object, "type")
	case "json_schema":
		definition, isObject := object["json_schema"].(map[string]any)
		schema, isSchema := definition["schema"].(map[string]any)
		if !isObject || !isSchema || !antigravityOnlyMembers(object, "type", "json_schema") ||
			!antigravityOnlyMembers(definition, "name", "description", "schema", "strict") {
			return antigravityFormat{}, false
		}
		format = antigravityFormat{mimeType: "application/json", schema: schema}
		for _, member := range []string{"description", "name"} {
			if definition[member] != nil {
				format.losses = append(format.losses, core.Loss{
					Path: "response_format.json_schema." + member, Class: translate.LossDropped, Severity: translate.LossAdvisory,
					Detail: "Gemini takes a response schema without a " + member,
				})
			}
		}
		if strict := definition["strict"]; strict != nil && strict != false {
			format.losses = append(format.losses, core.Loss{
				Path: "response_format.json_schema.strict", Class: translate.LossDropped, Severity: translate.LossAdvisory,
				Detail: "Gemini has no strict mode for a response schema",
			})
		}
		return format, true
	}
	return antigravityFormat{}, false
}

// antigravityOnlyMembers reports an object whose members that are set are
// all among allowed. A null member counts as absent, as it does in the
// formats llm-translate converts.
func antigravityOnlyMembers(object map[string]any, allowed ...string) bool {
	for name, member := range object {
		if member != nil && !slices.Contains(allowed, name) {
			return false
		}
	}
	return true
}

// antigravityChatBody decodes the JSON object body. Numbers decode as
// float64, as the gateway decodes a Chat body, so a number in a tool schema
// reaches Cloud Code Assist as the gateway sends it.
func antigravityChatBody(request core.Request) (map[string]any, error) {
	mediaType, _, err := mime.ParseMediaType(request.ContentType)
	if err != nil || mediaType != core.ContentTypeJSON {
		return nil, &core.ProviderError{Message: "an Antigravity request body must be JSON", Class: core.ProviderErrorInvalidRequest, Cause: err}
	}
	decoder := json.NewDecoder(bytes.NewReader(request.Body))
	var body map[string]any
	err = decoder.Decode(&body)
	if err == nil {
		if _, trailing := decoder.Token(); trailing != io.EOF {
			err = errors.New("the body continues after its JSON object")
		}
	}
	if err != nil || body == nil {
		return nil, &core.ProviderError{Message: "the Antigravity request body is not a JSON object", Class: core.ProviderErrorInvalidRequest, Cause: err}
	}
	return body, nil
}
