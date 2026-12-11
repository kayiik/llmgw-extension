package main

import (
	"bytes"
	"errors"
	"flag"
	"net/http"
	"strings"
	"testing"
	"time"
)

// fixedEnv is an environment that holds only values.
func fixedEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// A boolean setting is true or 1, false or 0, or unset. Anything else stops
// the daemon with an error that names the variable, rather than being read
// as false and leaving the feature as the operator did not mean it to be.
func TestBoolFromEnvAcceptsOnlyTrueFalseOneAndZero(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "1": true} {
		if got, err := boolFromEnv(fixedEnv(map[string]string{copilotGhCLIEnv: value}), copilotGhCLIEnv); err != nil || got != want {
			t.Errorf("%q: %t, %v; want %t", value, got, err, want)
		}
	}
	for _, value := range []string{"yes", "on", "TRUE", "t", "2", " 1"} {
		if got, err := boolFromEnv(fixedEnv(map[string]string{copilotGhCLIEnv: value}), copilotGhCLIEnv); err == nil || got || !strings.Contains(err.Error(), copilotGhCLIEnv) {
			t.Errorf("%q: %t, %v; want an error naming %s", value, got, err, copilotGhCLIEnv)
		}
	}
}

// -h prints every flag's default, so a secret the environment supplies must
// never be one: the usage names the variables, not their values.
func TestHelpNeverPrintsASecret(t *testing.T) {
	env := fixedEnv(map[string]string{secretEnv: "fixture-shared-secret", antigravitySecretEnv: "fixture-client-secret"})
	flags := flag.NewFlagSet("llmgw-extension", flag.ContinueOnError)
	var usage bytes.Buffer
	flags.SetOutput(&usage)
	if _, err := parseSettings(flags, []string{"-h"}, env); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("err = %v, want flag.ErrHelp", err)
	}
	if text := usage.String(); strings.Contains(text, "fixture-shared-secret") || strings.Contains(text, "fixture-client-secret") ||
		!strings.Contains(text, secretEnv) || !strings.Contains(text, antigravitySecretEnv) {
		t.Fatalf("usage = %s", text)
	}
}

// The secrets still come from the environment when their flags are not
// given, and a flag given wins over its variable.
func TestSecretsComeFromTheEnvironmentUnlessFlagged(t *testing.T) {
	env := fixedEnv(map[string]string{secretEnv: "fixture-shared-secret", antigravitySecretEnv: "fixture-client-secret"})
	start, err := parseSettings(flag.NewFlagSet("llmgw-extension", flag.ContinueOnError), nil, env)
	if err != nil || start.secret != "fixture-shared-secret" || start.antigravitySecret != "fixture-client-secret" {
		t.Fatalf("settings = %+v, err = %v", start, err)
	}
	start, err = parseSettings(flag.NewFlagSet("llmgw-extension", flag.ContinueOnError),
		[]string{"-secret", "flag-secret", "-antigravity-client-secret", "flag-client-secret"}, env)
	if err != nil || start.secret != "flag-secret" || start.antigravitySecret != "flag-client-secret" {
		t.Fatalf("settings = %+v, err = %v", start, err)
	}
}

// An IPv6 host is bracketed in the listen address; host:port alone would
// leave it ambiguous.
func TestListenAddressBracketsAnIPv6Host(t *testing.T) {
	for host, want := range map[string]string{"127.0.0.1": "127.0.0.1:18888", "::1": "[::1]:18888", "0.0.0.0": "0.0.0.0:18888"} {
		if got := (settings{host: host, port: 18888}).addr(); got != want {
			t.Errorf("%s: addr = %q, want %q", host, got, want)
		}
	}
}

// The server bounds how long a caller may take to send its headers and how
// long a connection may idle, and nothing else at the server level: a
// server-wide read or write deadline would cut off a stream that is still
// flowing. The body's arrival carries its own per-request deadline.
func TestHTTPServerBoundsOnlyHeadersAndIdleConnections(t *testing.T) {
	server := newHTTPServer("127.0.0.1:18888", http.NotFoundHandler())
	if server.Addr != "127.0.0.1:18888" || server.ReadHeaderTimeout != 10*time.Second || server.IdleTimeout != 120*time.Second ||
		server.ReadTimeout != 0 || server.WriteTimeout != 0 {
		t.Fatalf("server on %q: header timeout %s, idle timeout %s, read timeout %s, write timeout %s",
			server.Addr, server.ReadHeaderTimeout, server.IdleTimeout, server.ReadTimeout, server.WriteTimeout)
	}
}

func TestZenAnonymousDaemonClientUsesDedicatedTransport(t *testing.T) {
	client := newZenAnonymousHTTPClient()
	if client.Timeout != 90*time.Second {
		t.Fatalf("timeout = %s, want 90s", client.Timeout)
	}
	if client.Transport == nil || client.Transport == http.DefaultTransport {
		t.Fatalf("transport = %T, want the dedicated Zen transport", client.Transport)
	}
}

// A daemon without a secret, blanks included, warns that it serves whoever
// reaches the address it binds, and names that address; one with a secret
// does not warn. The warning only ever names a loopback bind: a non-loopback
// bind without a secret refuses to start instead (see
// TestEmptySecretRefusedOnNonLoopbackBind).
func TestSecretWarningNamesTheBoundAddress(t *testing.T) {
	for _, secret := range []string{"", " \t"} {
		if warning := secretWarning(secret, "127.0.0.1:18888"); !strings.Contains(warning, "the daemon on 127.0.0.1:18888 serves any caller") {
			t.Errorf("secret %q: warning %q", secret, warning)
		}
	}
	if warning := secretWarning("fixture-secret", "127.0.0.1:18888"); warning != "" {
		t.Errorf("warning with a secret: %q", warning)
	}
}

// A daemon without a secret refuses to start on any host the network can
// reach — 0.0.0.0 as in the container image, an empty host, which listens
// on every interface, a LAN address, or a name that is not loopback — and
// the refusal names the host and the way out. A loopback bind keeps working
// without a secret, and any bind works with one.
func TestEmptySecretRefusedOnNonLoopbackBind(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "", "::", "192.168.1.10", "example.com"} {
		for _, secret := range []string{"", " \t"} {
			if err := requireSecret(secret, host); err == nil || !strings.Contains(err.Error(), `"`+host+`"`) ||
				!strings.Contains(err.Error(), "-host 127.0.0.1") {
				t.Errorf("secret %q on host %q: err = %v; want a refusal naming the host and the loopback bind", secret, host, err)
			}
		}
	}
	for _, host := range []string{"127.0.0.1", "127.0.0.2", "::1", "localhost"} {
		if err := requireSecret("", host); err != nil {
			t.Errorf("empty secret on loopback host %q: err = %v; want to start", host, err)
		}
	}
	for _, host := range []string{"127.0.0.1", "0.0.0.0", ""} {
		if err := requireSecret("fixture-secret", host); err != nil {
			t.Errorf("secret on host %q: err = %v; want to start", host, err)
		}
	}
}
