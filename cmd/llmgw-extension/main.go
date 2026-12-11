package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kayiik/llmgw-extension/internal/buildinfo"
	"github.com/kayiik/llmgw-extension/internal/capture"
	"github.com/kayiik/llmgw-extension/pkg/providers"
	"github.com/kayiik/llmgw-extension/pkg/providers/zen"
	"github.com/kayiik/llmgw-extension/pkg/server"
)

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "version", "--version", "-version":
			buildinfo.Write(os.Stdout)
			return
		}
	}

	start, err := parseSettings(flag.CommandLine, os.Args[1:], os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	// A daemon bound where the network can reach it must have a secret:
	// without one it would serve any caller, unauthenticated.
	if err := requireSecret(start.secret, start.host); err != nil {
		log.Fatal(err)
	}
	if os.Getenv("LLMGW_CAPTURE_DIR") != "" && start.secret == "" {
		log.Fatal("selected extension capture requires the existing shared secret")
	}
	if err := capture.ConfigureFromEnv(); err != nil {
		log.Fatalf("configure selected extension capture: %v", err)
	}
	addr := start.addr()

	if warning := secretWarning(start.secret, addr); warning != "" {
		log.Println(warning)
	}
	if start.copilotGhCLI {
		log.Println("WARNING: Copilot requests without a credential are served with this host's GitHub CLI login")
	}

	srv := server.NewServer(start.secret)

	// 1. Codex
	codexV, err := providers.NewCodexVertical(start.codexClientID, "", capture.Wrap(&http.Client{Timeout: 90 * time.Second}, "openai_codex"))
	if err != nil {
		log.Fatalf("failed to init codex vertical: %v", err)
	}
	srv.Register(codexV)

	// 2. Antigravity
	antigravityV, err := providers.NewAntigravityVertical(start.antigravityID, start.antigravitySecret, capture.Wrap(&http.Client{Timeout: 90 * time.Second}, "google_antigravity"))
	if err != nil {
		log.Fatalf("failed to init antigravity vertical: %v", err)
	}
	srv.Register(antigravityV)

	// 3. Copilot
	copilotV, err := providers.NewCopilotVertical(capture.Wrap(&http.Client{Timeout: 90 * time.Second}, "github_copilot"), providers.WithCopilotGhCLI(start.copilotGhCLI))
	if err != nil {
		log.Fatalf("failed to init copilot vertical: %v", err)
	}
	srv.Register(copilotV)

	// 4. Edge TTS
	edgeV, err := providers.NewEdgeTTSVertical(nil)
	if err != nil {
		log.Fatalf("failed to init edgetts vertical: %v", err)
	}
	srv.Register(edgeV)

	// 5. Zen Anonymous
	zenV, err := providers.NewZenAnonVertical(newZenAnonymousHTTPClient())
	if err != nil {
		log.Fatalf("failed to init zenanon vertical: %v", err)
	}
	srv.Register(zenV)

	// 6. Anthropic Setup Token
	anthropicV, err := providers.NewAnthropicSetupVertical(capture.Wrap(&http.Client{Timeout: 90 * time.Second}, "anthropic_setup_token"))
	if err != nil {
		log.Fatalf("failed to init anthropicsetup vertical: %v", err)
	}
	srv.Register(anthropicV)

	httpServer := newHTTPServer(addr, srv.Handler())

	go func() {
		log.Printf("llmgw-extension server listening on http://%s", addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Println("shutting down llmgw-extension server...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
	log.Println("llmgw-extension server stopped")
}

func newZenAnonymousHTTPClient() *http.Client {
	return capture.Wrap(zen.NewHTTPClient(90*time.Second), "opencode_zen_anonymous")
}

// newHTTPServer serves handler on addr. A caller has 10 seconds to send a
// request's headers, and a connection left idle for two minutes is closed,
// so neither a stalled client nor an abandoned connection is held forever.
// There is no server-wide ReadTimeout or WriteTimeout: a stream lasts as
// long as its provider keeps sending, and either would cut it off. The
// body's arrival is bounded instead by a per-request read deadline in the
// server package, cleared once the body is in.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// secretWarning is the warning a daemon without a shared secret logs, or
// empty when it has one. It names the address the daemon binds, because
// every caller that can reach that address is served: on a loopback address
// the host's own processes. A non-loopback bind without a secret never
// reaches this warning: requireSecret refuses that start first. The server
// trims the secret, so blanks are no secret.
func secretWarning(secret, addr string) string {
	if strings.TrimSpace(secret) != "" {
		return ""
	}
	return "WARNING: running without a shared secret (-secret or LLMGW_EXTENSION_SECRET); " +
		"the daemon on " + addr + " serves any caller that can reach it, unauthenticated"
}

// isLoopbackHost reports whether host binds loopback only: an IP in
// 127.0.0.0/8 or ::1, or the name "localhost". Any other host — including an
// empty one, which listens on every interface, and a name this process does
// not resolve — is treated as reachable from the network.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireSecret refuses a start with no shared secret on a host the network
// can reach: without one the daemon would serve any caller, unauthenticated.
// A loopback bind keeps working without a secret, with only the warning, so
// local development does not need one. There is no opt-out: set a secret,
// or bind loopback.
func requireSecret(secret, host string) error {
	if strings.TrimSpace(secret) != "" || isLoopbackHost(host) {
		return nil
	}
	return fmt.Errorf("refusing to start without a shared secret (-secret or LLMGW_EXTENSION_SECRET) "+
		"on non-loopback host %q: set a secret, or bind loopback (-host 127.0.0.1)", host)
}

// settings are what the daemon starts with: its flags, which the
// environment can default.
type settings struct {
	port              int
	host              string
	secret            string
	codexClientID     string
	antigravityID     string
	antigravitySecret string
	copilotGhCLI      bool
}

// The variables that supply the two secrets when their flags are not given.
const (
	secretEnv            = "LLMGW_EXTENSION_SECRET"
	antigravitySecretEnv = "LLMGW_GOOGLE_ANTIGRAVITY_CLIENT_SECRET"
)

// parseSettings reads args as the daemon's flags, with getenv supplying
// their defaults. A secret's variable is read once the flags are parsed
// rather than made its flag's default, because the flag package prints
// every default in its usage, and -h would print the secret. An unreadable
// boolean in the environment fails the start only after parsing, so -h
// still works.
func parseSettings(flags *flag.FlagSet, args []string, getenv func(string) string) (settings, error) {
	var start settings
	copilotGhCLIDefault, copilotGhCLIErr := boolFromEnv(getenv, copilotGhCLIEnv)
	flags.IntVar(&start.port, "port", 18888, "port to listen on")
	flags.StringVar(&start.host, "host", "127.0.0.1", "host to bind to")
	flags.StringVar(&start.secret, "secret", "", "shared secret for authentication (default from "+secretEnv+")")
	flags.StringVar(&start.codexClientID, "codex-client-id", valueOr(getenv("LLMGW_OPENAI_CODEX_CLIENT_ID"), "app_EMoamEEZ73f0CkXaXp7hrann"), "OpenAI Codex OAuth client ID")
	flags.StringVar(&start.antigravityID, "antigravity-client-id", getenv("LLMGW_GOOGLE_ANTIGRAVITY_CLIENT_ID"), "Google Antigravity OAuth client ID override (default: bundled native application)")
	flags.StringVar(&start.antigravitySecret, "antigravity-client-secret", "", "Google Antigravity OAuth client secret (default from "+antigravitySecretEnv+")")
	flags.BoolVar(&start.copilotGhCLI, "copilot-gh-cli", copilotGhCLIDefault,
		"serve Copilot requests that carry no credential with this host's GitHub CLI login (gh auth token), "+
			"so anyone who can reach the daemon acts as that GitHub user (default from "+copilotGhCLIEnv+", else off)")
	if err := flags.Parse(args); err != nil {
		return settings{}, err
	}
	if copilotGhCLIErr != nil {
		return settings{}, copilotGhCLIErr
	}
	start.secret = valueOr(start.secret, getenv(secretEnv))
	start.antigravitySecret = valueOr(start.antigravitySecret, getenv(antigravitySecretEnv))
	return start, nil
}

// addr is the address the daemon listens on. JoinHostPort brackets an IPv6
// host, which a plain host:port would leave ambiguous.
func (s settings) addr() string { return net.JoinHostPort(s.host, strconv.Itoa(s.port)) }

func valueOr(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// copilotGhCLIEnv names the environment variable that gives -copilot-gh-cli
// its default.
const copilotGhCLIEnv = "LLMGW_EXTENSION_COPILOT_GH_CLI"

// boolFromEnv reads the environment variable name: true or 1, false or 0,
// and false when it is unset or empty. Any other value is an error rather
// than false, so a mistyped setting cannot quietly leave a feature in the
// state its operator meant to change.
func boolFromEnv(getenv func(string) string, name string) (bool, error) {
	switch value := getenv(name); value {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be true, false, 1 or 0, not %q", name, value)
	}
}
