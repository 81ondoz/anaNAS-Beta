// SPDX-License-Identifier: AGPL-3.0-only

// Package registry is the whitelist of agent operations. An operation can be invoked only if it is registered
// and has a schema in agent/proto; its parameters are validated against that schema before the handler runs,
// and every invocation, accepted or rejected, is written to the audit log.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/proto"
)

// Handler runs a request/response operation. params has already passed schema validation.
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// StreamHandler runs a streaming operation, calling emit for every event until ctx is cancelled or it is done.
type StreamHandler func(ctx context.Context, params json.RawMessage, emit func(any) error) error

// BinaryHandler runs a binary operation. body is the raw request body (empty for an "out" operation).
// An "out" operation calls open once with the metadata of the bytes and writes them to the returned writer; it
// then returns a nil result. An error returned after open has been called aborts the reply.
type BinaryHandler func(ctx context.Context, params json.RawMessage, body io.Reader, open func(meta any) (io.Writer, error)) (any, error)

// Op describes one operation. Exactly one of Handler, Stream and Binary is set.
type Op struct {
	Name    string
	Handler Handler
	Stream  StreamHandler
	Binary  BinaryHandler
	// NoLock exempts a write from the family lock: file operations run as the user, the kernel orders them,
	// and one slow upload must not hold back every other user.
	NoLock bool
	// AuditIf, when set, skips the audit record of a successful call it returns false for: an upload chunk
	// that does not end the file (one line per file), a guard.events that had no event to give
	//. It sees the parameters and the result. Failures are always recorded.
	AuditIf func(params json.RawMessage, result any) bool
	// Sensitive keeps the parameters (a password) out of the audit log.
	Sensitive bool
}

// Request is the caller-supplied part of an invocation.
type Request struct {
	ID     string
	User   string
	Client string // common name of the mTLS client certificate, or "local" for the self-test
	Remote string
	Params json.RawMessage
}

// Info is the public description of a registered operation.
type Info struct {
	Name   string `json:"name"`
	Stream bool   `json:"stream"`
	Binary string `json:"binary,omitempty"`
}

type entry struct {
	op      Op
	schemas *proto.OpSchemas
}

// Registry holds the registered operations.
type Registry struct {
	ops   map[string]entry
	locks map[string]*sync.Mutex // one per family: its write operations run one at a time
	audit audit.Logger
	now   func() time.Time
}

// New returns an empty registry that writes to the given audit log.
func New(log audit.Logger) *Registry {
	return &Registry{ops: map[string]entry{}, locks: map[string]*sync.Mutex{}, audit: log, now: time.Now}
}

// Register adds operations. It fails if one has no schema, is registered twice, or disagrees with its schema
// about being a streaming operation.
func (r *Registry) Register(ops ...Op) error {
	for _, op := range ops {
		if _, dup := r.ops[op.Name]; dup {
			return fmt.Errorf("operation %s registered twice", op.Name)
		}
		if n := btoi(op.Handler != nil) + btoi(op.Stream != nil) + btoi(op.Binary != nil); n != 1 {
			return fmt.Errorf("operation %s must have exactly one handler", op.Name)
		}
		schemas, err := proto.Op(op.Name)
		if err != nil {
			return fmt.Errorf("operation %s: %w", op.Name, err)
		}
		if schemas.Stream != (op.Stream != nil) {
			return fmt.Errorf("operation %s: handler kind does not match x-ananas-stream", op.Name)
		}
		if (schemas.Binary != "") != (op.Binary != nil) {
			return fmt.Errorf("operation %s: handler kind does not match x-ananas-binary", op.Name)
		}
		r.ops[op.Name] = entry{op: op, schemas: schemas}
		if fam := family(op.Name); r.locks[fam] == nil {
			r.locks[fam] = &sync.Mutex{}
		}
	}
	return nil
}

// List returns the registered operations sorted by name.
func (r *Registry) List() []Info {
	out := make([]Info, 0, len(r.ops))
	for name, e := range r.ops {
		out = append(out, Info{Name: name, Stream: e.op.Stream != nil, Binary: e.schemas.Binary})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// IsStream reports whether name is a registered streaming operation.
func (r *Registry) IsStream(name string) bool {
	e, ok := r.ops[name]
	return ok && e.op.Stream != nil
}

// Binary returns "in" or "out" for a registered binary operation, "" otherwise.
func (r *Registry) Binary(name string) string {
	e, ok := r.ops[name]
	if !ok || e.op.Binary == nil {
		return ""
	}
	return e.schemas.Binary
}

// ResultSchema returns the result schema of a registered operation.
func (r *Registry) ResultSchema(name string) (*jsonschema.Schema, bool) {
	e, ok := r.ops[name]
	if !ok {
		return nil, false
	}
	return e.schemas.Result, true
}

// Invoke validates and runs a request/response operation.
func (r *Registry) Invoke(ctx context.Context, name string, req Request) (any, *apierr.Error) {
	start := r.now()
	var result any
	e, params, aerr := r.prepare(name, req)
	if aerr == nil && e.op.Handler == nil {
		aerr = apierr.New(apierr.BadRequest, "%s is a streaming operation", name)
	}
	if aerr == nil {
		result, aerr = r.safely(name, e.op, func() (any, error) { return e.op.Handler(ctx, params) })
	}
	if lerr := r.recordIf(e, name, req, start, result, aerr); lerr != nil {
		return nil, lerr
	}
	if aerr != nil {
		return nil, aerr
	}
	return result, nil
}

// InvokeBinary validates and runs a binary operation (see BinaryHandler).
func (r *Registry) InvokeBinary(ctx context.Context, name string, req Request, body io.Reader, open func(meta any) (io.Writer, error)) (any, *apierr.Error) {
	start := r.now()
	var result any
	e, params, aerr := r.prepare(name, req)
	if aerr == nil && e.op.Binary == nil {
		aerr = apierr.New(apierr.BadRequest, "%s is not a binary operation", name)
	}
	if aerr == nil {
		result, aerr = r.safely(name, e.op, func() (any, error) { return e.op.Binary(ctx, params, body, open) })
	}
	if lerr := r.recordIf(e, name, req, start, result, aerr); lerr != nil {
		return nil, lerr
	}
	if aerr != nil {
		return nil, aerr
	}
	return result, nil
}

// safely runs a handler under its family lock. A panic is turned into an internal error, so the call is still
// audited and answered: a decision of the agent never goes unrecorded.
func (r *Registry) safely(name string, op Op, run func() (any, error)) (result any, aerr *apierr.Error) {
	defer r.lock(name, op)()
	defer func() {
		if p := recover(); p != nil {
			log.Printf("%s: handler panic: %v\n%s", name, p, debug.Stack())
			result, aerr = nil, apierr.New(apierr.Internal, "internal error")
		}
	}()
	res, err := run()
	return res, apierr.From(err)
}

// lock takes the family lock of a write and returns its release. Reads and NoLock operations never wait;
// two writes of one family never interleave (two smb.conf renders, a user change during a share change).
func (r *Registry) lock(name string, op Op) func() {
	if readOnly(name) || op.NoLock {
		return func() {}
	}
	mu := r.locks[family(name)]
	mu.Lock()
	return mu.Unlock
}

func (r *Registry) recordIf(e entry, name string, req Request, start time.Time, result any, aerr *apierr.Error) *apierr.Error {
	if aerr == nil && e.op.AuditIf != nil && !e.op.AuditIf(req.Params, result) {
		return nil
	}
	return r.record(name, req, start, aerr)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// InvokeStream validates and runs a streaming operation. Rejections are audited immediately; an accepted
// stream is audited when it starts and again when it ends.
func (r *Registry) InvokeStream(ctx context.Context, name string, req Request, emit func(any) error) *apierr.Error {
	start := r.now()
	e, params, aerr := r.prepare(name, req)
	if aerr == nil && e.op.Stream == nil {
		aerr = apierr.New(apierr.BadRequest, "%s is not a streaming operation", name)
	}
	// The start record: without it a stream that never ends would leave no trace.
	if lerr := r.record(name, req, start, aerr); lerr != nil {
		return lerr
	}
	if aerr != nil {
		return aerr
	}
	err := e.op.Stream(ctx, params, emit)
	if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		err = nil // the client went away: a normal end for a stream
	}
	aerr = apierr.From(err)
	if lerr := r.record(name+"#end", req, start, aerr); lerr != nil && aerr == nil {
		return lerr
	}
	return aerr
}

func (r *Registry) prepare(name string, req Request) (entry, json.RawMessage, *apierr.Error) {
	e, ok := r.ops[name]
	if !ok {
		return entry{}, nil, apierr.New(apierr.UnknownOp, "unknown operation")
	}
	params := req.Params
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	if err := proto.Validate(e.schemas.Params, params); err != nil {
		return entry{}, nil, apierr.New(apierr.InvalidParams, "%s", schemaMessage(err))
	}
	return e, params, nil
}

func (r *Registry) record(name string, req Request, start time.Time, aerr *apierr.Error) *apierr.Error {
	entry := audit.Entry{
		Time:       start.UTC().Format(time.RFC3339Nano),
		RequestID:  req.ID,
		User:       req.User,
		Client:     req.Client,
		Remote:     req.Remote,
		Op:         name,
		OK:         aerr == nil,
		DurationMS: r.now().Sub(start).Milliseconds(),
	}
	if aerr != nil {
		entry.ErrorCode = aerr.Code
	}
	if e, ok := r.ops[name]; !ok || !e.op.Sensitive {
		entry.SetParams(req.Params)
	}
	if err := r.audit.Log(entry); err != nil {
		// Fail closed: an operation that cannot be audited is not answered.
		return apierr.New(apierr.AuditFailed, "audit log unavailable")
	}
	return nil
}

// schemaMessage renders a schema validation error as a short list of "location: problem" items. It never
// echoes the offending values back to the caller.
func schemaMessage(err error) string {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return "parameters are not valid JSON"
	}
	var items []string
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			loc := "/"
			for i, p := range e.InstanceLocation {
				if i == 0 {
					loc = ""
				}
				loc += "/" + p
			}
			items = append(items, fmt.Sprintf("%s: %s", loc, kindName(e)))
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	if len(items) > 5 {
		items = append(items[:5], "...")
	}
	msg := "parameters rejected by the schema"
	for _, it := range items {
		msg += "; " + it
	}
	return msg
}

func kindName(e *jsonschema.ValidationError) string {
	path := e.ErrorKind.KeywordPath()
	if len(path) == 0 {
		return "invalid"
	}
	return "fails '" + path[len(path)-1] + "'"
}

func family(name string) string {
	f, _, _ := strings.Cut(name, ".")
	return f
}

// readOnly tells the operations that change nothing on the host by their action name.
func readOnly(name string) bool {
	for _, s := range []string{".list", ".status", ".read", ".info"} {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}
