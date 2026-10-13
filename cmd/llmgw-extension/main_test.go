package main

import (
	"strings"
	"testing"
)

// A boolean setting is true or 1, false or 0, or unset. Anything else stops
// the daemon with an error that names the variable, rather than being read
// as false and leaving the feature as the operator did not mean it to be.
func TestBoolFromEnvAcceptsOnlyTrueFalseOneAndZero(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "1": true} {
		t.Setenv(copilotGhCLIEnv, value)
		if got, err := boolFromEnv(copilotGhCLIEnv); err != nil || got != want {
			t.Errorf("%q: %t, %v; want %t", value, got, err, want)
		}
	}
	for _, value := range []string{"yes", "on", "TRUE", "t", "2", " 1"} {
		t.Setenv(copilotGhCLIEnv, value)
		if got, err := boolFromEnv(copilotGhCLIEnv); err == nil || got || !strings.Contains(err.Error(), copilotGhCLIEnv) {
			t.Errorf("%q: %t, %v; want an error naming %s", value, got, err, copilotGhCLIEnv)
		}
	}
}
