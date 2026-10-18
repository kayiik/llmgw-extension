package zen

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestRequestClassificationRequiresTheCLITitlePrompt(t *testing.T) {
	ordinaryChat := []map[string]any{{"role": "user", "content": "Suggest a title generator"}}
	if got := ClassifyChat(ordinaryChat); got != RequestOrdinary {
		t.Fatalf("ordinary chat=%q", got)
	}
	if got := ClassifyChat([]map[string]any{{"role": "system", "content": "You help with titles"}}); got != RequestOrdinary {
		t.Fatalf("non-canonical system message=%q", got)
	}
	// A title-like prompt that is not the CLI's own is ordinary: it must gain
	// the read tool to be admitted.
	if got := ClassifyChat([]map[string]any{{"role": "developer", "content": "You are a title generator. Output one title."}}); got != RequestOrdinary {
		t.Fatalf("title-like chat=%q", got)
	}
	if got := ClassifyChat([]map[string]any{{"role": "system", "content": titleInstruction}}); got != RequestTitle {
		t.Fatalf("CLI title chat=%q", got)
	}
	if got := ClassifyResponses(map[string]any{"instructions": "Be concise", "input": "hello"}); got != RequestOrdinary {
		t.Fatalf("ordinary responses=%q", got)
	}
	if got := ClassifyResponses(map[string]any{"instructions": " You are a title generator ", "input": "hello"}); got != RequestOrdinary {
		t.Fatalf("title-like responses=%q", got)
	}
	if got := ClassifyResponses(map[string]any{"instructions": titleInstruction, "input": "hello"}); got != RequestTitle {
		t.Fatalf("CLI title responses=%q", got)
	}
}

// The constant is the captured CLI prompt byte for byte, LF newlines included;
// this guards the artifact against edits and against a checkout that would
// otherwise hand CRLF to the comparison.
func TestTitleInstructionMatchesTheCLIPrompt(t *testing.T) {
	sum := sha256.Sum256([]byte(titleInstruction))
	if got := hex.EncodeToString(sum[:]); got != "d2f45520a3d99f523c139cde9409420ed6662514b506ca4aba76df659bfe5997" {
		t.Fatalf("titleInstruction sha256=%s", got)
	}
	if strings.ContainsRune(titleInstruction, '\r') {
		t.Fatal("titleInstruction contains carriage returns")
	}
}
