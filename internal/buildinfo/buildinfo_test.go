package buildinfo

import (
	"bytes"
	"testing"
)

func TestWrite(t *testing.T) {
	originalVersion, originalCommit, originalBuildTime := Version, Commit, BuildTime
	t.Cleanup(func() {
		Version, Commit, BuildTime = originalVersion, originalCommit, originalBuildTime
	})
	Version, Commit, BuildTime = "1.2.3", "abc123", "2026-09-28T00:00:00Z"

	var output bytes.Buffer
	Write(&output)
	want := "llmgw-extension 1.2.3\ncommit abc123\nbuild_time 2026-09-28T00:00:00Z\n"
	if output.String() != want {
		t.Fatalf("unexpected build identity:\n%s", output.String())
	}
}
