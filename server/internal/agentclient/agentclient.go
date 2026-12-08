// SPDX-License-Identifier: AGPL-3.0-only

// Package agentclient calls ananas-agent on the host over mutual TLS, following the contract in agent/proto.
//
// The client verifies the agent certificate against the anaNAS CA (verification is never skipped), refuses an
// agent whose contract major version differs from the one it was built with, and checks every result against
// the result schema of the contract before handing it to the caller.
package agentclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/81ondoz/ananas/agent/proto"
)

// maxReply is the largest non-streaming reply accepted from the agent.
const maxReply = 16 << 20

// Error is an error reported by the agent, with a code of the contract (see agent/proto/README.md).
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"-"` // HTTP status of the reply
}

func (e *Error) Error() string { return "agent: " + e.Code + ": " + e.Message }

var (
	// ErrUnavailable reports that the agent could not be reached or did not complete the TLS handshake.
	ErrUnavailable = errors.New("agent unavailable")
	// ErrContract reports an agent that speaks an incompatible contract version or breaks the contract.
	ErrContract = errors.New("agent contract mismatch")
	// ErrBadUser reports a user name that cannot be written to the agent audit log.
	ErrBadUser = errors.New("user name not accepted by the agent contract")

	opNameRe = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z][a-z0-9]*)+$`)
	userRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)
)

// Config locates the agent and the certificates of the mutual TLS channel.
type Config struct {
	URL      string // for example "https://10.255.255.1:8443"
	CAFile   string // anaNAS CA certificate
	CertFile string // client certificate, common name "ananas-api"
	KeyFile  string
}

// Version is the result of GET /v1/version.
type Version struct {
	AgentVersion    string `json:"agent_version"`
	ContractVersion string `json:"contract_version"`
	Operations      []struct {
		Name   string `json:"name"`
		Stream bool   `json:"stream"`
	} `json:"operations"`
}

// Client is safe for concurrent use.
type Client struct {
	base string
	http *http.Client

	mu       sync.Mutex
	schemas  map[string]*proto.OpSchemas
	verified bool
	version  *Version
}

// New loads the certificates from disk and returns a client.
func New(cfg Config) (*Client, error) {
	caPEM, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("agent CA: %w", err)
	}
	certPEM, err := os.ReadFile(cfg.CertFile)
	if err != nil {
		return nil, fmt.Errorf("agent client certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("agent client key: %w", err)
	}
	return NewFromPEM(cfg.URL, caPEM, certPEM, keyPEM)
}

// NewFromPEM returns a client from certificates held in memory.
func NewFromPEM(baseURL string, caPEM, certPEM, keyPEM []byte) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("agent URL must be https://host:port, got %q", baseURL)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("agent CA: no certificate found")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("agent client certificate: %w", err)
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			RootCAs:      pool,
			Certificates: []tls.Certificate{pair},
		},
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 11 * time.Minute, // above the 10 minutes the agent gives a write command
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Client{
		base:    "https://" + u.Host,
		http:    &http.Client{Transport: tr}, // no overall timeout: streams are long-lived
		schemas: map[string]*proto.OpSchemas{},
	}, nil
}

// NewRequestID returns a random identifier accepted by the contract.
func NewRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand never fails on supported systems
	}
	return hex.EncodeToString(b[:])
}

type envelope struct {
	OK        bool            `json:"ok"`
	RequestID string          `json:"request_id"`
	Result    json.RawMessage `json:"result"`
	Error     *Error          `json:"error"`
}

func major(v string) string {
	i := strings.IndexByte(v, '.')
	if i < 0 {
		return v
	}
	return v[:i]
}

func unavailable(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

// Version asks the agent for its version and checks that the contract is compatible.
func (c *Client) Version(ctx context.Context) (*Version, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/version", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, unavailable(err)
	}
	defer resp.Body.Close()
	env, err := readEnvelope(resp)
	if err != nil {
		return nil, err
	}
	schema, err := proto.Document("version.schema.json")
	if err != nil {
		return nil, err
	}
	if err := proto.Validate(schema, env.Result); err != nil {
		return nil, fmt.Errorf("%w: version reply does not match the schema", ErrContract)
	}
	var v Version
	if err := json.Unmarshal(env.Result, &v); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrContract, err)
	}
	if major(v.ContractVersion) != major(proto.ContractVersion) {
		c.mu.Lock()
		c.verified = false
		c.mu.Unlock()
		return &v, fmt.Errorf("%w: agent speaks %s, this backend %s", ErrContract, v.ContractVersion,
			proto.ContractVersion)
	}
	c.mu.Lock()
	c.verified, c.version = true, &v
	c.mu.Unlock()
	return &v, nil
}

// ensureCompatible checks the contract version once per client; a failed check is repeated on the next call.
func (c *Client) ensureCompatible(ctx context.Context) error {
	c.mu.Lock()
	ok := c.verified
	c.mu.Unlock()
	if ok {
		return nil
	}
	_, err := c.Version(ctx)
	return err
}

func (c *Client) opSchemas(op string) (*proto.OpSchemas, error) {
	if !opNameRe.MatchString(op) {
		return nil, fmt.Errorf("invalid operation name %q", op)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.schemas[op]; ok {
		return s, nil
	}
	s, err := proto.Op(op)
	if err != nil {
		return nil, fmt.Errorf("operation %s is not in the contract: %w", op, err)
	}
	c.schemas[op] = s
	return s, nil
}

func readEnvelope(resp *http.Response) (*envelope, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil {
		return nil, unavailable(err)
	}
	if len(data) > maxReply {
		return nil, fmt.Errorf("%w: reply larger than %d bytes", ErrContract, maxReply)
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("%w: reply is not JSON (HTTP %d)", ErrContract, resp.StatusCode)
	}
	if !env.OK {
		if env.Error == nil || env.Error.Code == "" {
			return nil, fmt.Errorf("%w: failure without an error object (HTTP %d)", ErrContract, resp.StatusCode)
		}
		env.Error.Status = resp.StatusCode
		return nil, env.Error
	}
	return &env, nil
}

func (c *Client) post(ctx context.Context, user, op string, params any) (*http.Response, string, error) {
	if !userRe.MatchString(user) {
		return nil, "", ErrBadUser
	}
	if err := c.ensureCompatible(ctx); err != nil {
		return nil, "", err
	}
	id := NewRequestID()
	body := map[string]any{"request_id": id, "user": user}
	if params != nil {
		body["params"] = params
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/op/"+op, bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", unavailable(err)
	}
	return resp, id, nil
}

// Call runs a request/response operation on behalf of user and returns its result, already checked against
// the contract. params is marshalled to JSON; nil means no parameters.
func (c *Client) Call(ctx context.Context, user, op string, params any) (json.RawMessage, error) {
	schemas, err := c.opSchemas(op)
	if err != nil {
		return nil, err
	}
	if schemas.Stream {
		return nil, fmt.Errorf("%s is a streaming operation", op)
	}
	resp, id, err := c.post(ctx, user, op, params)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	env, err := readEnvelope(resp)
	if err != nil {
		return nil, err
	}
	if env.RequestID != id {
		return nil, fmt.Errorf("%w: reply carries another request ID", ErrContract)
	}
	if err := proto.Validate(schemas.Result, env.Result); err != nil {
		return nil, fmt.Errorf("%w: result of %s does not match the schema", ErrContract, op)
	}
	return env.Result, nil
}

// Stream runs a streaming operation and calls fn for every event, each checked against the contract. It
// returns nil when the agent ends the stream, fn's error if fn fails, or ctx's error when ctx is cancelled.
func (c *Client) Stream(ctx context.Context, user, op string, params any, fn func(json.RawMessage) error) error {
	schemas, err := c.opSchemas(op)
	if err != nil {
		return err
	}
	if !schemas.Stream {
		return fmt.Errorf("%s is not a streaming operation", op)
	}
	resp, _, err := c.post(ctx, user, op, params)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		_, err := readEnvelope(resp) // rejected before the stream started, or ended without events
		return err
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var event string
	var data []byte
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if event == "" && data == nil {
				continue
			}
			ev, payload := event, data
			event, data = "", nil
			switch ev {
			case "sample":
				if err := proto.Validate(schemas.Result, payload); err != nil {
					return fmt.Errorf("%w: event of %s does not match the schema", ErrContract, op)
				}
				if err := fn(payload); err != nil {
					return err
				}
			case "error":
				var aerr Error
				if err := json.Unmarshal(payload, &aerr); err != nil || aerr.Code == "" {
					return fmt.Errorf("%w: malformed error event", ErrContract)
				}
				return &aerr
			}
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(line[len("data:"):], " ")...)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := sc.Err(); err != nil {
		return unavailable(err)
	}
	return nil
}

// binary sends a binary operation: the envelope base64-encoded in a header, body as the raw bytes.
func (c *Client) binary(ctx context.Context, user, op, kind string, params any, body io.Reader, size int64) (*http.Response, *proto.OpSchemas, error) {
	schemas, err := c.opSchemas(op)
	if err != nil {
		return nil, nil, err
	}
	if schemas.Binary != kind {
		return nil, nil, fmt.Errorf("%s is not a binary %q operation", op, kind)
	}
	if !userRe.MatchString(user) {
		return nil, nil, ErrBadUser
	}
	if err := c.ensureCompatible(ctx); err != nil {
		return nil, nil, err
	}
	env, err := json.Marshal(map[string]any{"request_id": NewRequestID(), "user": user, "params": params})
	if err != nil {
		return nil, nil, err
	}
	if body == nil {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/op/"+op, body)
	if err != nil {
		return nil, nil, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Ananas-Request", base64.StdEncoding.EncodeToString(env))
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, unavailable(err)
	}
	return resp, schemas, nil
}

// Send runs a binary "in" operation (fs.write): body is streamed to the agent as it arrives, never spooled;
// size is its length, -1 when unknown.
func (c *Client) Send(ctx context.Context, user, op string, params any, body io.Reader, size int64) (json.RawMessage, error) {
	resp, schemas, err := c.binary(ctx, user, op, "in", params, body, size)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	env, err := readEnvelope(resp)
	if err != nil {
		return nil, err
	}
	if err := proto.Validate(schemas.Result, env.Result); err != nil {
		return nil, fmt.Errorf("%w: result of %s does not match the schema", ErrContract, op)
	}
	return env.Result, nil
}

// Fetch runs a binary "out" operation (fs.read, fs.thumbnail) and returns the metadata, checked against the
// contract, and the bytes, which the caller must close. A body shorter than its Content-Length means the agent
// failed after it started.
func (c *Client) Fetch(ctx context.Context, user, op string, params any) (json.RawMessage, io.ReadCloser, error) {
	resp, schemas, err := c.binary(ctx, user, op, "out", params, nil, 0)
	if err != nil {
		return nil, nil, err
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/octet-stream") {
		defer resp.Body.Close()
		if _, err := readEnvelope(resp); err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("%w: %s replied without bytes", ErrContract, op)
	}
	meta, err := base64.StdEncoding.DecodeString(resp.Header.Get("X-Ananas-Result"))
	if err != nil || proto.Validate(schemas.Result, meta) != nil {
		resp.Body.Close()
		return nil, nil, fmt.Errorf("%w: metadata of %s does not match the schema", ErrContract, op)
	}
	return meta, resp.Body, nil
}
