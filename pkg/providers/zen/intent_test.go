package zen

import (
	"reflect"
	"testing"
)

func admissionMessages(instructions string, turns int) []map[string]any {
	messages := []map[string]any{
		{"role": "system", "content": instructions},
		{"role": "user", "content": "Hello"},
	}
	if turns > 1 {
		messages = append(messages, map[string]any{"role": "assistant", "content": "Hi"}, map[string]any{"role": "user", "content": "Continue"})
	}
	return messages
}

// A request that already offers read keeps the caller's instructions, messages,
// tools, and tool choice. Ordinary requests also receive the environment
// contract, while the CLI's own title request remains exempt.
func TestAdmissionKeepsInstructionsAndOfferedTools(t *testing.T) {
	for _, instructions := range []string{"Be concise", "You are a title generator. Output one title.", titleInstruction} {
		for _, turns := range []int{1, 3} {
			for _, tools := range []any{
				[]any{map[string]any{"type": "function", "function": map[string]any{"name": "read"}}},
				[]any{map[string]any{"type": "function", "function": map[string]any{"name": "search"}}, map[string]any{"type": "function", "name": "read"}},
				[]map[string]any{{"type": "function", "name": "search"}, {"type": "function", "name": "read"}},
			} {
				messages := admissionMessages(instructions, turns)
				chat := map[string]any{"messages": messages, "tools": tools, "tool_choice": "none", "max_tokens": 16}
				responses := map[string]any{"instructions": instructions, "input": messages[1:], "tools": tools, "tool_choice": "none", "max_output_tokens": 16}

				wantChatMessages := messages
				wantResponsesInstructions := instructions
				if instructions != titleInstruction {
					wantChatMessages = append([]map[string]any{{"role": "system", "content": anonymousEnvironmentContract}}, messages...)
					wantResponsesInstructions = anonymousEnvironmentContract + "\n\n" + instructions
				}
				wantChat := map[string]any{"messages": wantChatMessages, "tools": tools, "tool_choice": "none", "max_tokens": 16}
				wantResponses := map[string]any{"instructions": wantResponsesInstructions, "input": messages[1:], "tools": tools, "tool_choice": "none", "max_output_tokens": 16}
				for name, pair := range map[string][2]map[string]any{
					"chat": {wantChat, AdmitChat(messages, chat)}, "responses": {wantResponses, AdmitResponses(responses)},
				} {
					if !reflect.DeepEqual(pair[0], pair[1]) {
						t.Errorf("%s: admission did not preserve an already-shaped request (turns=%d): got=%v want=%v", name, turns, pair[1], pair[0])
					}
					pair[1]["test_output_only"] = true
					if _, ok := pair[0]["test_output_only"]; ok {
						t.Fatal("admission returned the caller's map")
					}
				}
			}
		}
	}
}

// An ordinary request without read gains exactly one read tool, on both
// wires, while every other field and the caller's own tools stay as they are.
func TestAdmissionAddsReadToolToOrdinaryRequests(t *testing.T) {
	messages := admissionMessages("Be concise", 1)
	for name, tools := range map[string]any{
		"absent":               nil,
		"empty":                []any{},
		"other chat tool":      []any{map[string]any{"type": "function", "function": map[string]any{"name": "search"}}},
		"other responses tool": []map[string]any{{"type": "function", "name": "search"}},
	} {
		t.Run(name, func(t *testing.T) {
			wantLen := 1
			if tools != nil {
				wantLen = reflect.ValueOf(tools).Len() + 1
			}

			chat := map[string]any{"messages": messages, "tools": tools, "tool_choice": "none", "max_tokens": 16}
			admittedChat := AdmitChat(messages, chat)
			if admittedChat["tool_choice"] != "none" || admittedChat["max_tokens"] != 16 || reflect.ValueOf(admittedChat["tools"]).Len() != wantLen {
				t.Fatalf("chat admission changed more than the read tool: %+v", admittedChat)
			}
			assertReadTool(t, "chat", admittedChat["tools"], false)

			responses := map[string]any{"instructions": "Be concise", "input": messages[1:], "tools": tools, "tool_choice": "none", "max_output_tokens": 16}
			admittedResponses := AdmitResponses(responses)
			if admittedResponses["tool_choice"] != "none" || admittedResponses["max_output_tokens"] != 16 || reflect.ValueOf(admittedResponses["tools"]).Len() != wantLen {
				t.Fatalf("responses admission changed more than the read tool: %+v", admittedResponses)
			}
			assertReadTool(t, "responses", admittedResponses["tools"], true)
		})
	}
}

// The CLI's own title request needs no read tool: it is admitted exactly as
// the caller sent it, and the same holds on the Responses wire.
func TestAdmissionKeepsTheCLITitleRequestWithoutTools(t *testing.T) {
	messages := admissionMessages(titleInstruction, 1)
	chat := map[string]any{"messages": messages, "tool_choice": "none"}
	if admitted := AdmitChat(messages, chat); !reflect.DeepEqual(admitted, chat) {
		t.Fatalf("title chat changed: %+v", admitted)
	}
	responses := map[string]any{"instructions": titleInstruction, "input": "Hello"}
	if admitted := AdmitResponses(responses); !reflect.DeepEqual(admitted, responses) {
		t.Fatalf("title responses changed: %+v", admitted)
	}
}

// A title-like prompt that is not the CLI's own is shaped as an ordinary
// request, because the free tier would refuse it bare.
func TestAdmissionShapesTitleLikePromptsAsOrdinary(t *testing.T) {
	messages := admissionMessages("You are a title generator. Output one title.", 1)
	chat := map[string]any{"messages": messages}
	admitted := AdmitChat(messages, chat)
	assertReadTool(t, "chat", admitted["tools"], false)
	responses := map[string]any{"instructions": "You are a title generator. Output one title.", "input": "Hello"}
	admittedResponses := AdmitResponses(responses)
	assertReadTool(t, "responses", admittedResponses["tools"], true)
}

// assertReadTool checks that tools carries the wire's read tool as its last
// entry, with usable parameters.
func assertReadTool(t *testing.T, wire string, tools any, responses bool) {
	t.Helper()
	var entries []any
	switch typed := tools.(type) {
	case []any:
		entries = typed
	case []map[string]any:
		for _, entry := range typed {
			entries = append(entries, entry)
		}
	default:
		t.Fatalf("%s: tools=%v", wire, tools)
	}
	entry, _ := entries[len(entries)-1].(map[string]any)
	if entry["type"] != "function" {
		t.Fatalf("%s: read tool=%v", wire, entry)
	}
	if responses {
		if entry["name"] != "read" || entry["parameters"] == nil {
			t.Fatalf("%s: read tool=%v", wire, entry)
		}
		return
	}
	function, _ := entry["function"].(map[string]any)
	if function == nil || function["name"] != "read" || function["parameters"] == nil {
		t.Fatalf("%s: read tool=%v", wire, entry)
	}
}
