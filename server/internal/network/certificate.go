// SPDX-License-Identifier: AGPL-3.0-only

package network

import (
	"errors"
	"net/http"

	"github.com/81ondoz/ananas/server/internal/certs"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
)

// EvCertificate is a change of the interface name or of the certificate mode.
const EvCertificate = "network.certificate.changed"

func (h handlers) certsOK(w http.ResponseWriter) bool {
	if h.Certs == nil {
		module.WriteError(w, 503, "certificates_unavailable", "The interface certificate is not managed by this service")
		return false
	}
	return true
}

func (h handlers) certStatus(w http.ResponseWriter, r *http.Request) {
	if h.certsOK(w) {
		module.WriteJSON(w, 200, h.Certs.Status(r.Context()))
	}
}

type certBody struct {
	Mode string      `json:"mode"`
	Name string      `json:"name"`
	ACME *certs.ACME `json:"acme"`
	// Token of the DNS API; omitted keeps the stored one, for the same provider and account only.
	Token *string `json:"token"`
	// AcceptTerms says the administrator accepted the terms of the ACME CA, which the interface links.
	AcceptTerms bool `json:"accept_terms"`
}

func (h handlers) certError(w http.ResponseWriter, err error) {
	var pe *certs.ParamError
	switch {
	case errors.As(err, &pe), errors.Is(err, certs.ErrBadName):
		module.WriteError(w, 400, "invalid_params", err.Error())
	case errors.Is(err, certs.ErrFile):
		module.WriteError(w, 409, "managed_by_file", err.Error())
	case errors.Is(err, certs.ErrBusy):
		module.WriteError(w, 409, "busy", err.Error())
	default:
		h.Logger.Error("interface certificate", "err", err)
		module.WriteError(w, 500, "internal", "Internal error")
	}
}

// certPut changes the interface name and the mode. A self-signed certificate is in use when the reply comes; an
// ACME one is issued in the background (202): the status shows when it arrives or why it failed.
// It needs a fresh confirmation: the name is the relying party of the passkeys, a new name
// makes a new CA, and ACME hands the token of the DNS API to a provider.
func (h handlers) certPut(w http.ResponseWriter, r *http.Request) {
	var in certBody
	if !h.certsOK(w) || !module.Decode(w, r, &in) || !h.Fresh(w, r) {
		return
	}
	user := h.User(r).Username
	var err error
	status := 200
	switch in.Mode {
	case certs.ModeSelfSigned:
		err = h.Certs.SetSelfSigned(r.Context(), in.Name)
	case certs.ModeFile:
		if h.Certs.CertFile == "" {
			err = &certs.ParamError{Msg: "mode file needs tls.cert_file in api.yaml"}
		} else {
			err = h.Certs.SetName(r.Context(), in.Name)
		}
	case certs.ModeACME:
		switch {
		case in.ACME == nil:
			err = &certs.ParamError{Msg: "acme is required"}
		case !in.AcceptTerms:
			err = &certs.ParamError{Msg: "accept_terms must be true: the terms of the ACME CA apply to its certificates"}
		default:
			err, status = h.Certs.SetACME(r.Context(), in.Name, *in.ACME, in.Token, user), 202
		}
	default:
		err = &certs.ParamError{Msg: "mode must be self_signed, acme or file"}
	}
	if err != nil {
		h.certError(w, err)
		return
	}
	h.event(r.Context(), eventlog.Info, EvCertificate, user, "Interface certificate set to "+in.Mode+" for "+nameOr(in.Name),
		map[string]string{"mode": in.Mode, "name": in.Name})
	module.WriteJSON(w, status, h.Certs.Status(r.Context()))
}

// certRenew issues the certificate again now: at once for a self-signed one, in the background for ACME.
func (h handlers) certRenew(w http.ResponseWriter, r *http.Request) {
	if !h.certsOK(w) {
		return
	}
	st := h.Certs.Status(r.Context())
	switch st.Mode {
	case certs.ModeSelfSigned:
		if err := h.Certs.SetSelfSigned(r.Context(), st.Name); err != nil {
			h.certError(w, err)
			return
		}
		module.WriteJSON(w, 200, h.Certs.Status(r.Context()))
	case certs.ModeACME:
		if !h.Certs.StartACME(r.Context(), h.User(r).Username) {
			h.certError(w, certs.ErrBusy)
			return
		}
		module.WriteJSON(w, 202, h.Certs.Status(r.Context()))
	default:
		h.certError(w, certs.ErrFile)
	}
}

// certCA downloads the anaNAS interface CA: what a user installs on a device so the self-signed certificate is
// trusted (and passkeys work). Every signed-in user may fetch it: it is public, and passkeys are for everyone.
func (h handlers) certCA(w http.ResponseWriter, r *http.Request) {
	if !h.certsOK(w) {
		return
	}
	ca := h.Certs.CA(r.Context())
	if ca == "" {
		module.WriteError(w, 404, "not_found", "No anaNAS interface CA: the certificate is managed in api.yaml")
		return
	}
	w.Header().Set("Content-Type", "application/x-x509-ca-cert")
	w.Header().Set("Content-Disposition", `attachment; filename="ananas-interface-ca.crt"`)
	_, _ = w.Write([]byte(ca))
}

func nameOr(n string) string {
	if n == "" {
		return "its addresses"
	}
	return n
}
