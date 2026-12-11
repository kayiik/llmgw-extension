package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kayiik/llm-provider-auth/tokenstore"
	core "github.com/kayiik/llmgw-core"
	"github.com/kayiik/llmgw-core/extension"
	"github.com/kayiik/llmgw-core/oauthflow"
	"github.com/kayiik/llmgw-extension/internal/buildinfo"
	"github.com/kayiik/llmgw-extension/internal/capture"
)

// maxRequestBodyBytes is the largest inbound body an invoke or stream may
// carry: a provider request, capped at the same 64 MiB the gateway and the
// upstream responses already use. maxControlBodyBytes caps the small JSON
// control bodies — refresh and OAuth — which carry only token records.
const (
	maxRequestBodyBytes = 64 << 20
	maxControlBodyBytes = 1 << 20
)

// requestBodyReadTimeout bounds how long a caller may take to deliver a
// request body once its headers are in. The size caps alone never trip on
// a body that trickles or stalls, so without a deadline such a caller
// holds its handler and connection indefinitely. The caller is a gateway
// sending a body it already holds in memory, over loopback or a local
// network, so a minute is generous even for a full-size body. It is a
// per-request read deadline, cleared as soon as the body is read, so an
// invoke or a stream that runs longer is not cut.
const requestBodyReadTimeout = time.Minute

type Vertical interface {
	core.Provider
	Info() extension.ProviderInfo
}

type Refreshable interface {
	Refresh(ctx context.Context, record tokenstore.Record) (tokenstore.Record, error)
}

type OAuthCapable interface {
	OAuthDriver() oauthflow.Driver
}

// AllowanceCapable is optional: inference and catalog implementations need not
// collect provider allowances, and unsupported providers retain a 404 response.
type AllowanceCapable interface {
	Allowance(context.Context, *core.Credential) (extension.AllowanceResponse, error)
}

type Server struct {
	// bodyReadTimeout is requestBodyReadTimeout; a field so tests can
	// shorten it.
	bodyReadTimeout time.Duration
	secret          string
	// authorization is the Authorization header that carries the secret.
	authorization []byte
	verticals     map[string]Vertical
}

func NewServer(secret string) *Server {
	secret = strings.TrimSpace(secret)
	return &Server{
		bodyReadTimeout: requestBodyReadTimeout,
		secret:          secret,
		authorization:   []byte("Bearer " + secret),
		verticals:       make(map[string]Vertical),
	}
}

func (s *Server) Register(v Vertical) {
	s.verticals[v.Info().ID] = v
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/extension/v1/info", s.handleInfo)
	mux.HandleFunc("/extension/v1/", s.handleProvider)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.secret != "" && !s.authorized(r) {
			writeUnauthorized(w)
			return
		}
		answer := &answerWriter{ResponseWriter: w}
		defer recoverInternal(answer, r)
		mux.ServeHTTP(answer, r.WithContext(capture.WithID(r.Context(), r.Header.Get(capture.ForwardHeader))))
	})
}

// authorized reports a request whose Authorization header carries the
// secret. The comparison takes as long however many of its bytes match, so
// its timing does not tell a caller how much of a guess was right.
func (s *Server) authorized(r *http.Request) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), s.authorization) == 1
}

// writeUnauthorized refuses a request without the secret, with a JSON body
// a client parses as it parses any refusal and the challenge a 401 must
// carry.
func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeRefusal(w, http.StatusUnauthorized, "unauthorized")
}

// writeBodyRefusal answers a body that could not be read: 413 when it
// passed the daemon's cap, 400 for anything else, with the message the
// caller would have got for that failure.
func writeBodyRefusal(w http.ResponseWriter, err error, invalid string) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeRefusal(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeRefusal(w, http.StatusBadRequest, invalid)
}

// boundBodyRead sets the deadline for the body's arrival and returns the
// function that clears it. The caller clears it as soon as the body is
// read: from then on the handler is answering, not reading, and a stream
// must not be cut by a deadline set for the upload. Where the transport
// cannot set a deadline (a test recorder), the read proceeds unbounded in
// time, as before, rather than failing.
func (s *Server) boundBodyRead(w http.ResponseWriter) func() {
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(s.bodyReadTimeout)); err != nil {
		return func() {}
	}
	return func() { _ = controller.SetReadDeadline(time.Time{}) }
}

// readRequestBody reads an invoke or stream body of at most
// maxRequestBodyBytes, answering 413 when the caller sends more instead of
// reading an unbounded body into memory.
func (s *Server) readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	defer s.boundBodyRead(w)()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		writeBodyRefusal(w, err, "failed to read body")
		return nil, false
	}
	return body, true
}

// decodeControlBody decodes a refresh or OAuth JSON body of at most
// maxControlBodyBytes, answering 413 when the caller sends more. Decoding
// one JSON value need not consume the body to its end, so the deadline is
// cleared explicitly rather than left on the connection.
func (s *Server) decodeControlBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer s.boundBodyRead(w)()
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxControlBodyBytes)).Decode(dst); err != nil {
		writeBodyRefusal(w, err, "invalid request")
		return false
	}
	return true
}

// writeRefusal answers a request the daemon refuses before any provider
// serves it with the JSON body {"error": message}, labelled as JSON, which
// a client parses as it parses every other refusal.
func writeRefusal(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", core.ContentTypeJSON)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	body, _ := json.Marshal(map[string]string{"error": message})
	_, _ = w.Write(append(body, '\n'))
}

// answerWriter notes whether an answer has begun, so that a handler that
// panics before it has can still be answered.
type answerWriter struct {
	http.ResponseWriter
	started bool
}

func (w *answerWriter) WriteHeader(status int) {
	w.started = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *answerWriter) Write(data []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(data)
}

// Flush passes a stream's frames on as they come.
func (w *answerWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		w.started = true
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection's writer.
func (w *answerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recoverInternal answers a handler that panicked with 500, as any failure
// of the daemon's own. Left to net/http, the connection would drop, which a
// gateway takes for a daemon that did not answer. An answer that has begun
// cannot change its status, so it is cut off as net/http cuts it off, and a
// stream that broke never looks complete. http.ErrAbortHandler, with which a
// handler cuts off its own answer, is passed on and never answered.
func recoverInternal(w *answerWriter, r *http.Request) {
	recovered := recover()
	if recovered == nil {
		return
	}
	if recovered == http.ErrAbortHandler || w.started {
		panic(recovered)
	}
	log.Printf("llmgw-extension: panic serving %s %s: %v\n%s", r.Method, r.URL.Path, recovered, debug.Stack())
	// Headers set for the answer that never came, such as a stream's, must
	// not describe the error.
	clear(w.Header())
	writeStatus(w, http.StatusInternalServerError, "internal error")
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	list := []extension.ProviderInfo{}
	for _, v := range s.verticals {
		list = append(list, v.Info())
	}
	// The verticals are kept in a map, whose order changes from call to
	// call; a gateway gets the same list every time.
	slices.SortFunc(list, func(a, b extension.ProviderInfo) int { return strings.Compare(a.ID, b.ID) })
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(extension.InfoResponse{
		Version:   buildinfo.Version,
		Providers: list,
	})
}

func (s *Server) handleProvider(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/extension/v1/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		writeRefusal(w, http.StatusNotFound, "not found")
		return
	}
	providerID := parts[0]
	action := parts[1]

	v, ok := s.verticals[providerID]
	if !ok {
		writeRefusal(w, http.StatusNotFound, "provider not found")
		return
	}

	switch action {
	case "models":
		s.handleModels(w, r, v)
	case "allowance":
		s.handleAllowance(w, r, v)
	case "invoke":
		s.handleInvoke(w, r, v)
	case "stream":
		s.handleStream(w, r, v)
	case "refresh":
		s.handleRefresh(w, r, v)
	case "oauth":
		s.handleOAuth(w, r, v, parts[2:])
	default:
		writeRefusal(w, http.StatusNotFound, "action not found")
	}
}

func (s *Server) handleAllowance(w http.ResponseWriter, r *http.Request, v Vertical) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	reader, ok := v.(AllowanceCapable)
	if !ok {
		writeRefusal(w, http.StatusNotFound, "allowance not supported")
		return
	}
	result, err := reader.Allowance(r.Context(), extension.CredentialFromHeaders(r.Header))
	if err != nil {
		// Optional collection errors must not expose upstream/credential details
		// or become a catalog/inference failure.
		result = extension.AllowanceResponse{Status: "unknown"}
	}
	w.Header().Set("Content-Type", core.ContentTypeJSON)
	_ = json.NewEncoder(w).Encode(result)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request, v Vertical) {
	if r.Method != http.MethodGet {
		writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cred := extension.CredentialFromHeaders(r.Header)
	models, err := v.ListModels(r.Context(), cred)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(extension.ModelsResponse{Models: models})
}

// operationContext is the context of an invoke or stream: the request's,
// carrying the timeout the product sent, which the providers apply to their
// requests.
func operationContext(r *http.Request) context.Context {
	return extension.WithTimeout(r.Context(), extension.TimeoutFromHeader(r.Header))
}

func (s *Server) handleInvoke(w http.ResponseWriter, r *http.Request, v Vertical) {
	if r.Method != http.MethodPost {
		writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, ok := s.readRequestBody(w, r)
	if !ok {
		return
	}
	req := core.Request{
		Surface:     core.ModelSurface(r.Header.Get(extension.HeaderSurface)),
		Model:       r.Header.Get(extension.HeaderModel),
		Body:        body,
		ContentType: r.Header.Get("Content-Type"),
		Credential:  extension.CredentialFromHeaders(r.Header),
	}
	resp, err := v.Invoke(operationContext(r), req)
	if err != nil {
		writeError(w, err)
		return
	}
	extension.SetLossesHeader(w.Header(), resp.Losses)
	if resp.ContentType != "" {
		w.Header().Set("Content-Type", resp.ContentType)
	} else {
		w.Header().Set("Content-Type", core.ContentTypeJSON)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp.Body)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request, v Vertical) {
	if r.Method != http.MethodPost {
		writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, ok := s.readRequestBody(w, r)
	if !ok {
		return
	}
	req := core.Request{
		Surface:     core.ModelSurface(r.Header.Get(extension.HeaderSurface)),
		Model:       r.Header.Get(extension.HeaderModel),
		Body:        body,
		ContentType: r.Header.Get("Content-Type"),
		Credential:  extension.CredentialFromHeaders(r.Header),
	}
	stream, err := v.Stream(operationContext(r), req)
	if err != nil {
		writeError(w, err)
		return
	}
	defer stream.Close()

	// The gateway reads a stream's losses from the answer's headers as the
	// stream opens, so they go out with the status line, as an invoke's do.
	// The request's losses are known before the first frame.
	extension.SetLossesHeader(w.Header(), core.StreamLosses(stream))
	w.Header().Set("Content-Type", core.ContentTypeEventStream)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	for {
		chunk, err := stream.Next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			// The answer began with 200, which it cannot take back. Aborting
			// the handler cuts the connection before the chunked body's last
			// chunk, so the gateway reads an unexpected EOF and reports the
			// stream broken off rather than complete. A gateway that left
			// needs no word in the log.
			if r.Context().Err() == nil {
				log.Printf("llmgw-extension: stream %s broke off: %v", r.URL.Path, err)
			}
			panic(http.ErrAbortHandler)
		}
		if len(chunk) > 0 {
			_, _ = w.Write(chunk)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request, v Vertical) {
	if r.Method != http.MethodPost {
		writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	refreshable, ok := v.(Refreshable)
	if !ok {
		writeRefusal(w, http.StatusBadRequest, "provider does not support refresh")
		return
	}
	var req extension.RefreshRequest
	if !s.decodeControlBody(w, r, &req) {
		return
	}
	refreshed, err := refreshable.Refresh(r.Context(), req.Record)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		terminal := tokenstore.IsTerminal(err)
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(extension.RefreshResponse{
			Terminal: terminal,
			Error:    err.Error(),
		})
		return
	}
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(extension.RefreshResponse{Record: refreshed})
}

func (s *Server) handleOAuth(w http.ResponseWriter, r *http.Request, v Vertical, subparts []string) {
	if len(subparts) == 0 {
		writeRefusal(w, http.StatusNotFound, "oauth action missing")
		return
	}
	oauthCapable, ok := v.(OAuthCapable)
	if !ok {
		writeRefusal(w, http.StatusBadRequest, "provider does not support oauth")
		return
	}
	driver := oauthCapable.OAuthDriver()
	w.Header().Set("Content-Type", "application/json")

	switch subparts[0] {
	case "start":
		if r.Method != http.MethodPost {
			writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req extension.OAuthStartRequest
		if !s.decodeControlBody(w, r, &req) {
			return
		}
		auth, err := driver.Start(r.Context(), oauthflow.StartRequest{
			Method:      req.Method,
			RedirectURI: req.RedirectURI,
			Params:      req.Params,
		})
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(extension.OAuthStartResponse{Error: err.Error()})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(extension.OAuthStartResponse{Authorization: auth})

	case "poll":
		if r.Method != http.MethodPost {
			writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		deviceDriver, ok := driver.(oauthflow.DeviceDriver)
		if !ok {
			writeRefusal(w, http.StatusBadRequest, "driver does not support device flow")
			return
		}
		var req extension.OAuthPollRequest
		if !s.decodeControlBody(w, r, &req) {
			return
		}
		pollResult, err := deviceDriver.Poll(r.Context(), req.Flow)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(extension.OAuthPollResponse{Error: err.Error()})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(extension.OAuthPollResponse{Result: pollResult})

	case "exchange":
		if r.Method != http.MethodPost {
			writeRefusal(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		codeDriver, ok := driver.(oauthflow.CodeDriver)
		if !ok {
			writeRefusal(w, http.StatusBadRequest, "driver does not support code exchange")
			return
		}
		var req extension.OAuthExchangeRequest
		if !s.decodeControlBody(w, r, &req) {
			return
		}
		record, err := codeDriver.Exchange(r.Context(), req.Flow, req.Code)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(extension.OAuthExchangeResponse{Error: err.Error()})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(extension.OAuthExchangeResponse{Record: record})

	default:
		writeRefusal(w, http.StatusNotFound, "unknown oauth action")
	}
}

// writeError answers a failed operation with the status errorStatus gives
// it, in the protocol's ErrorResponse, which is where a gateway reads the
// reason. An upstream's Retry-After goes with it, so a gateway waits as long
// as the upstream asked.
func writeError(w http.ResponseWriter, err error) {
	if delay := core.ClassifyError(err).RetryAfter; delay > 0 {
		w.Header().Set("Retry-After", retryAfterSeconds(delay))
	}
	writeStatus(w, errorStatus(err), err.Error())
}

// errorStatus is the status that answers err, which is what a gateway acts
// on: a 429 or a 5xx may be repeated, counts against the provider's circuit
// and permits failover, while any other 4xx is final.
//
// An upstream's error status is kept; another status it reported would not
// read as a failure, so the class decides instead. A refusal is the
// request's fault, so it gets a 4xx although no upstream answered: 400 for a
// request, field, surface or model the provider will not serve, 401 for a
// credential it cannot use and 403 for an account it may not serve. An
// upstream that gave no answer, or none the provider can use, gets 502.
// Anything else, a configuration error or an error that does not classify
// itself, is the daemon's own failure and stays 500.
func errorStatus(err error) int {
	if status := core.ClassifyError(err).StatusCode; status >= 400 && status <= 599 {
		return status
	}
	var surface *core.SurfaceError
	if errors.As(err, &surface) {
		return http.StatusBadRequest
	}
	var failure *core.ProviderError
	if !errors.As(err, &failure) {
		return http.StatusInternalServerError
	}
	switch failure.Class {
	case core.ProviderErrorInvalidRequest, core.ProviderErrorUnsupported:
		return http.StatusBadRequest
	case core.ProviderErrorAuth:
		return http.StatusUnauthorized
	case core.ProviderErrorForbidden:
		return http.StatusForbidden
	case core.ProviderErrorRateLimited:
		return http.StatusTooManyRequests
	case core.ProviderErrorTransport, core.ProviderErrorUpstream:
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}

// writeStatus answers with status and an ErrorResponse whose Code repeats
// it.
func writeStatus(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", core.ContentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(extension.ErrorResponse{Error: extension.ErrorDetail{Message: message, Code: status}})
}

// retryAfterSeconds is delay as a Retry-After value in whole seconds,
// rounded up so that a gateway never comes back before the upstream asked.
func retryAfterSeconds(delay time.Duration) string {
	seconds := delay / time.Second
	if delay%time.Second != 0 {
		seconds++
	}
	return strconv.FormatInt(int64(seconds), 10)
}
