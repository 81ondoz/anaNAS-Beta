// SPDX-License-Identifier: AGPL-3.0-only

// Package apierr defines the error type every agent operation returns to the caller.
package apierr

import "fmt"

// Error codes of the agent contract. They are part of the wire format.
const (
	BadRequest    = "bad_request"    // malformed envelope or body
	InvalidParams = "invalid_params" // parameters rejected by the schema or by a validator
	ForbiddenPool = "forbidden_pool" // name outside the pools declared as NAS
	Forbidden     = "forbidden"      // client not allowed
	UnknownOp     = "unknown_op"
	NotFound      = "not_found"      // pool, dataset or file does not exist
	NotInstalled  = "not_installed"  // a required host tool is missing
	ExecFailed    = "exec_failed"    // a host command failed
	AuditFailed   = "audit_failed"   // the audit record could not be written
	AlreadyExists = "already_exists" // the pool or dataset exists already
	DiskInUse     = "disk_in_use"    // a disk carries data and cannot be given to ZFS
	Busy          = "busy"           // the object is in use or the state does not allow the operation
	NoSpace       = "no_space"       // the pool has no room for the change
	Blocked       = "blocked"        // the NAS account is blocked by the ransomware guard (contract 1.12)
	Locked        = "locked"         // a lock date (ananas:lock-until) forbids the change (contract 1.13)
	Precondition  = "precondition"   // the host is not ready for the change: DNS, the clock (contract 1.14)
	Internal      = "internal"
)

// Error is the error returned by operations and serialised in the response envelope.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// New builds an Error with a formatted message.
func New(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// From converts any error into an *Error; unknown errors become Internal.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*Error); ok {
		return e
	}
	return &Error{Code: Internal, Message: err.Error()}
}
