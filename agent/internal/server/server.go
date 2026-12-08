// SPDX-License-Identifier: AGPL-3.0-only

// Package server exposes the operation registry over HTTPS with mutual TLS.
//
//	POST /v1/op/<family>.<action>   run an operation (JSON envelope, or text/event-stream for streams)
//	GET  /v1/version                agent and contract versions, registered operations
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/config"
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/proto"
)

const maxBody = 1 << 20

var opNameRe = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z][a-z0-9]*)+$`)

// Server is the HTTP front end of a registry.
type Server struct {
	reg          *registry.Registry
	allowed      map[string]bool
	agentVersion string
	request      *jsonschema.Schema
}

// New builds a Server that accepts only client certificates whose common name is in allowedClients.
func New(reg *registry.Registry, allowedClients []string, agentVersion string) (*Server, error) {
	schema, err := proto.Document("request.schema.json")
	if err != nil {
		return nil, err
	}
	s := &Server{reg: reg, allowed: map[string]bool{}, agentVersion: agentVersion, request: schema}
	for _, cn := range allowedClients {
		s.allowed[cn] = true
	}
	return s, nil
}

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/op/{name}", s.handleOp)
	mux.HandleFunc("GET /v1/version", s.handleVersion)
	return mux
}

type envelope struct {
	OK        bool          `json:"ok"`
	RequestID string        `json:"request_id"`
	Result    any           `json:"result,omitempty"`
	Error     *apierr.Error `json:"error,omitempty"`
}

type requestBody struct {
	RequestID string          `json:"request_id"`
	User      string          `json:"user"`
	Params    json.RawMessage `json:"params"`
}

func statusOf(code string) int {
	switch code {
	case apierr.BadRequest, apierr.InvalidParams:
		return http.StatusBadRequest
	case apierr.Forbidden, apierr.ForbiddenPool, apierr.Blocked, apierr.Locked:
		return http.StatusForbidden
	case apierr.UnknownOp, apierr.NotFound:
		return http.StatusNotFound
	case apierr.AlreadyExists, apierr.DiskInUse, apierr.Busy:
		return http.StatusConflict
	case apierr.NoSpace:
		return http.StatusInsufficientStorage
	case apierr.Precondition:
		return http.StatusPreconditionFailed
	case apierr.NotInstalled:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, requestID string, e *apierr.Error) {
	writeJSON(w, statusOf(e.Code), envelope{RequestID: requestID, Error: e})
}

// clientName returns the common name of the verified client certificate if it is allowed.
func (s *Server) clientName(r *http.Request) (string, bool) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		return "", false
	}
	cn := r.TLS.PeerCertificates[0].Subject.CommonName
	return cn, s.allowed[cn]
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.clientName(r); !ok {
		writeError(w, "", apierr.New(apierr.Forbidden, "client certificate not allowed"))
		return
	}
	writeJSON(w, http.StatusOK, envelope{OK: true, Result: map[string]any{
		"agent_version":    s.agentVersion,
		"contract_version": proto.ContractVersion,
		"operations":       s.reg.List(),
	}})
}

func (s *Server) handleOp(w http.ResponseWriter, r *http.Request) {
	client, ok := s.clientName(r)
	if !ok {
		writeError(w, "", apierr.New(apierr.Forbidden, "client certificate not allowed"))
		return
	}
	name := r.PathValue("name")
	if !opNameRe.MatchString(name) {
		writeError(w, "", apierr.New(apierr.UnknownOp, "unknown operation"))
		return
	}
	if kind := s.reg.Binary(name); kind != "" {
		s.binary(w, r, name, kind, client)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, "", apierr.New(apierr.BadRequest, "body unreadable or larger than %d bytes", maxBody))
		return
	}
	req, aerr := s.envelope(raw, client, r.RemoteAddr)
	if aerr != nil {
		writeError(w, "", aerr)
		return
	}

	if s.reg.IsStream(name) {
		s.stream(w, r, name, req)
		return
	}
	result, aerr := s.reg.Invoke(r.Context(), name, req)
	if aerr != nil {
		writeError(w, req.ID, aerr)
		return
	}
	writeJSON(w, http.StatusOK, envelope{OK: true, RequestID: req.ID, Result: result})
}

// envelope checks a request envelope against its schema and decodes it.
func (s *Server) envelope(raw []byte, client, remote string) (registry.Request, *apierr.Error) {
	if err := proto.Validate(s.request, raw); err != nil {
		return registry.Request{}, apierr.New(apierr.BadRequest, "request envelope rejected by the schema")
	}
	var body requestBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return registry.Request{}, apierr.New(apierr.BadRequest, "invalid JSON")
	}
	return registry.Request{ID: body.RequestID, User: body.User, Client: client, Remote: remote, Params: body.Params}, nil
}

// RequestHeader carries the base64 JSON envelope of a binary operation, whose body is the raw bytes; ResultHeader
// carries the base64 JSON metadata of a binary reply.
const (
	RequestHeader = "X-Ananas-Request"
	ResultHeader  = "X-Ananas-Result"
	// MaxChunk bounds the body of a binary operation.
	MaxChunk = 64 << 20
)

// binary runs a binary operation. Errors raised before the bytes start are a normal JSON envelope; an error
// after that aborts the connection, so the caller sees a short body against Content-Length.
func (s *Server) binary(w http.ResponseWriter, r *http.Request, name, kind, client string) {
	raw, err := base64.StdEncoding.DecodeString(r.Header.Get(RequestHeader))
	if err != nil || len(raw) == 0 || len(raw) > maxBody {
		writeError(w, "", apierr.New(apierr.BadRequest, "missing or malformed %s header", RequestHeader))
		return
	}
	req, aerr := s.envelope(raw, client, r.RemoteAddr)
	if aerr != nil {
		writeError(w, "", aerr)
		return
	}
	var body io.Reader = http.NoBody
	if kind == "in" {
		// A chunk from a slow browser may take longer than the server read timeout.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(30 * time.Minute))
		body = http.MaxBytesReader(w, r.Body, MaxChunk)
	}
	opened := false
	open := func(meta any) (io.Writer, error) {
		data, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		opened = true
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(ResultHeader, base64.StdEncoding.EncodeToString(data))
		w.Header().Set("X-Request-Id", req.ID)
		w.WriteHeader(http.StatusOK)
		return w, nil
	}
	result, aerr := s.reg.InvokeBinary(r.Context(), name, req, body, open)
	switch {
	case opened && aerr != nil:
		panic(http.ErrAbortHandler)
	case opened:
	case aerr != nil:
		writeError(w, req.ID, aerr)
	default:
		writeJSON(w, http.StatusOK, envelope{OK: true, RequestID: req.ID, Result: result})
	}
}

// stream runs a streaming operation as server-sent events. Errors raised before the first event are returned
// as a normal JSON envelope; later ones as a final "error" event.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, name string, req registry.Request) {
	rc := http.NewResponseController(w)
	started := false
	send := func(event string, v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if !started {
			started = true
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Request-Id", req.ID)
			w.WriteHeader(http.StatusOK)
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return err
		}
		return rc.Flush()
	}
	aerr := s.reg.InvokeStream(r.Context(), name, req, func(v any) error { return send("sample", v) })
	if aerr == nil {
		if !started {
			writeJSON(w, http.StatusOK, envelope{OK: true, RequestID: req.ID, Result: map[string]any{}})
		}
		return
	}
	if !started {
		writeError(w, req.ID, aerr)
		return
	}
	_ = send("error", aerr)
}

// TLSConfig builds the server-side mutual TLS configuration: TLS 1.3 only, and a client certificate signed by
// the anaNAS CA is mandatory. The common-name allowlist is enforced per request by the Server.
func TLSConfig(c config.TLS) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("server certificate: %w", err)
	}
	caPEM, err := os.ReadFile(c.CAFile)
	if err != nil {
		return nil, fmt.Errorf("CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("CA certificate: no certificate found in " + c.CAFile)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}, nil
}

// NewHTTPServer returns an http.Server with conservative limits. WriteTimeout is left unset because metric
// streams are long-lived.
func NewHTTPServer(addr string, h http.Handler, tlsConfig *tls.Config) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
}

// Run serves until ctx is cancelled, then shuts down gracefully. A non-empty device binds the socket to it.
func Run(ctx context.Context, srv *http.Server, device string) error {
	lc := net.ListenConfig{Control: bindControl(device)}
	ln, err := lc.Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return srv.Close()
		}
		return nil
	}
}
