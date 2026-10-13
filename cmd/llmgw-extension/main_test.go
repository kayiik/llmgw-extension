package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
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

// The server bounds how long a caller may take to send its headers and how
// long a connection may idle, and nothing else: a read or write deadline
// would cut off a stream that is still flowing.
func TestHTTPServerBoundsOnlyHeadersAndIdleConnections(t *testing.T) {
	server := newHTTPServer("127.0.0.1:18888", http.NotFoundHandler())
	if server.Addr != "127.0.0.1:18888" || server.ReadHeaderTimeout != 10*time.Second || server.IdleTimeout != 120*time.Second ||
		server.ReadTimeout != 0 || server.WriteTimeout != 0 {
		t.Fatalf("server on %q: header timeout %s, idle timeout %s, read timeout %s, write timeout %s",
			server.Addr, server.ReadHeaderTimeout, server.IdleTimeout, server.ReadTimeout, server.WriteTimeout)
	}
}

// A daemon without a secret, blanks included, warns that it serves whoever
// reaches the address it binds, and names that address; one with a secret
// does not warn.
func TestSecretWarningNamesTheBoundAddress(t *testing.T) {
	for _, secret := range []string{"", " \t"} {
		if warning := secretWarning(secret, "0.0.0.0:18888"); !strings.Contains(warning, "the daemon on 0.0.0.0:18888 serves any caller") {
			t.Errorf("secret %q: warning %q", secret, warning)
		}
	}
	if warning := secretWarning("fixture-secret", "0.0.0.0:18888"); warning != "" {
		t.Errorf("warning with a secret: %q", warning)
	}
}
