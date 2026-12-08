// SPDX-License-Identifier: AGPL-3.0-only

package module

import (
	"encoding/json"
	"mime"
	"net/http"

	"github.com/81ondoz/ananas/server/internal/auth"
)

// Web are the services of the API a module's routes use.
type Web struct {
	User     func(r *http.Request) auth.User
	Fresh    func(w http.ResponseWriter, r *http.Request) bool // a recent confirmation, or it answers 403
	Upstream func(w http.ResponseWriter, r *http.Request, err error)
}

// MaxBody is the largest JSON body a route reads.
const MaxBody = 1 << 20

// WriteJSON writes v as the JSON reply.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes the shared Error reply of api/openapi.yaml.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// Decode reads one strict JSON body into v; it writes the error reply and returns false.
func Decode(w http.ResponseWriter, r *http.Request, v any) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		WriteError(w, 415, "unsupported_media_type", "The body must be application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		WriteError(w, 400, "bad_request", "Malformed JSON body")
		return false
	}
	return true
}
