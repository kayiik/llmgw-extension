package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kayiik/llmgw-extension/internal/buildinfo"
	"github.com/kayiik/llmgw-extension/pkg/providers"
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

	var (
		port              int
		host              string
		secret            string
		codexClientID     string
		antigravityID     string
		antigravitySecret string
		copilotGhCLI      bool
	)
	// An unreadable value in the environment fails the start, but only once
	// the flags are parsed, so -h still works.
	copilotGhCLIDefault, copilotGhCLIErr := boolFromEnv(copilotGhCLIEnv)

	flag.IntVar(&port, "port", 18888, "port to listen on")
	flag.StringVar(&host, "host", "127.0.0.1", "host to bind to")
	flag.StringVar(&secret, "secret", os.Getenv("LLMGW_EXTENSION_SECRET"), "shared secret for authentication")
	flag.StringVar(&codexClientID, "codex-client-id", envOrDefault("LLMGW_OPENAI_CODEX_CLIENT_ID", "app_EMoamEEZ73f0CkXaXp7hrann"), "OpenAI Codex OAuth client ID")
	flag.StringVar(&antigravityID, "antigravity-client-id", os.Getenv("LLMGW_GOOGLE_ANTIGRAVITY_CLIENT_ID"), "Google Antigravity OAuth client ID")
	flag.StringVar(&antigravitySecret, "antigravity-client-secret", os.Getenv("LLMGW_GOOGLE_ANTIGRAVITY_CLIENT_SECRET"), "Google Antigravity OAuth client secret")
	flag.BoolVar(&copilotGhCLI, "copilot-gh-cli", copilotGhCLIDefault,
		"serve Copilot requests that carry no credential with this host's GitHub CLI login (gh auth token), "+
			"so anyone who can reach the daemon acts as that GitHub user (default from "+copilotGhCLIEnv+", else off)")
	flag.Parse()
	if copilotGhCLIErr != nil {
		log.Fatal(copilotGhCLIErr)
	}
	addr := fmt.Sprintf("%s:%d", host, port)

	if warning := secretWarning(secret, addr); warning != "" {
		log.Println(warning)
	}
	if copilotGhCLI {
		log.Println("WARNING: Copilot requests without a credential are served with this host's GitHub CLI login")
	}

	srv := server.NewServer(secret)

	// 1. Codex
	codexV, err := providers.NewCodexVertical(codexClientID, "", nil)
	if err != nil {
		log.Fatalf("failed to init codex vertical: %v", err)
	}
	srv.Register(codexV)

	// 2. Antigravity
	antigravityV, err := providers.NewAntigravityVertical(antigravityID, antigravitySecret, nil)
	if err != nil {
		log.Fatalf("failed to init antigravity vertical: %v", err)
	}
	srv.Register(antigravityV)

	// 3. Copilot
	copilotV, err := providers.NewCopilotVertical(nil, providers.WithCopilotGhCLI(copilotGhCLI))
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
	zenV, err := providers.NewZenAnonVertical(nil)
	if err != nil {
		log.Fatalf("failed to init zenanon vertical: %v", err)
	}
	srv.Register(zenV)

	// 6. Anthropic Setup Token
	anthropicV, err := providers.NewAnthropicSetupVertical(nil)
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

// newHTTPServer serves handler on addr. A caller has 10 seconds to send a
// request's headers, and a connection left idle for two minutes is closed,
// so neither a stalled client nor an abandoned connection is held forever.
// Nothing bounds a request once its headers are in: a stream lasts as long
// as its provider keeps sending, and a ReadTimeout or a WriteTimeout would
// cut it off.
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
// the host's own processes, on 0.0.0.0, as in the container image, anyone
// on the network. The server trims the secret, so blanks are no secret.
func secretWarning(secret, addr string) string {
	if strings.TrimSpace(secret) != "" {
		return ""
	}
	return "WARNING: running without a shared secret (-secret or LLMGW_EXTENSION_SECRET); " +
		"the daemon on " + addr + " serves any caller that can reach it, unauthenticated"
}

func envOrDefault(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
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
func boolFromEnv(name string) (bool, error) {
	switch value := os.Getenv(name); value {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, fmt.Errorf("%s must be true, false, 1 or 0, not %q", name, value)
	}
}
