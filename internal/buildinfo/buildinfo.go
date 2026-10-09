package buildinfo

import (
	"fmt"
	"io"
)

// These values are replaced by release builds through -ldflags.
var (
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

// Write emits stable, machine-readable release identity lines.
func Write(w io.Writer) {
	fmt.Fprintf(w, "llmgw-extension %s\ncommit %s\nbuild_time %s\n", Version, Commit, BuildTime)
}
