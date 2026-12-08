// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// OAuth with rclone's own clients and their localhost redirect: the browser lands on an
// address that does not load, the user pastes it into anaNAS, and the agent exchanges the code for the token.
// Client IDs and the obscured secrets are rclone v1.75.2's (backend/onedrive, backend/drive): the saved
// section leaves client_id empty, so rclone refreshes the token with the same client.

type oauthClient struct {
	id, secret, redirect, scope string
	extra                       url.Values
}

var oauthClients = map[string]oauthClient{
	"onedrive": {id: "b15665d9-eda6-4092-8539-0eec376afd59", secret: "_JUdzh3LnKNqSPcf4Wu5fgMFIQOI8glZu_akYgR8yf6egowNBg-R",
		redirect: "http://localhost:53682/", scope: "Files.Read Files.ReadWrite Files.Read.All Files.ReadWrite.All Sites.Read.All offline_access"},
	"drive": {id: "202264815644.apps.googleusercontent.com", secret: "eX8GpZTVx3vxMWVkuuBdDWmAUE6rGhTwVrvG9GhllYccSdj2-mvHVg",
		redirect: "http://127.0.0.1:53682/", scope: "https://www.googleapis.com/auth/drive",
		extra: url.Values{"access_type": {"offline"}, "prompt": {"consent"}}},
}

// DefaultEndpoints are the providers' addresses.
var DefaultEndpoints = map[string]string{
	"onedrive.auth":  "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
	"onedrive.token": "https://login.microsoftonline.com/common/oauth2/v2.0/token",
	"onedrive.drive": "https://graph.microsoft.com/v1.0/me/drive",
	"drive.auth":     "https://accounts.google.com/o/oauth2/auth",
	"drive.token":    "https://oauth2.googleapis.com/token",
}

const oauthValid = 15 * time.Minute

type oauthPending struct {
	Type     string    `json:"type"`
	State    string    `json:"state"`
	Verifier string    `json:"verifier"`
	Created  time.Time `json:"created"`
}

func (d Deps) oauthPath(id string) string { return filepath.Join(d.Var, "oauth", id+".json") }

func (d Deps) oauthStart(_ context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Remote string `json:"remote"`
		Type   string `json:"type"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || checkID("remote", p.Remote) != nil {
		return nil, badParams("invalid parameters")
	}
	c, ok := oauthClients[p.Type]
	if !ok {
		return nil, badParams("the type %q has no browser sign-in", p.Type)
	}
	pend := oauthPending{Type: p.Type, State: randomHex(16), Verifier: randomHex(32), Created: d.now().UTC()}
	data, _ := json.Marshal(pend)
	if err := os.MkdirAll(d.Var, 0o711); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot save the sign-in")
	}
	if err := writeRoot(d.oauthPath(p.Remote), data); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot save the sign-in")
	}
	sum := sha256.Sum256([]byte(pend.Verifier))
	q := url.Values{"client_id": {c.id}, "redirect_uri": {c.redirect}, "response_type": {"code"}, "scope": {c.scope},
		"state": {pend.State}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	for k, v := range c.extra {
		q[k] = v
	}
	return map[string]any{"remote": p.Remote, "auth_url": d.Endpoints[p.Type+".auth"] + "?" + q.Encode(),
		"redirect_prefix": c.redirect, "expires_at": pend.Created.Add(oauthValid)}, nil
}

// oauthFinish checks the pasted address against the pending sign-in and exchanges its code.
func (d Deps) oauthFinish(ctx context.Context, p remoteParams) (any, error) {
	c := oauthClients[p.Type]
	var pend oauthPending
	if readJSON(d.oauthPath(p.Remote), &pend) != nil || pend.Type != p.Type || d.now().Sub(pend.Created) > oauthValid {
		return nil, apierr.New(apierr.Busy, "no sign-in in progress for %s: start it again", p.Remote)
	}
	u, err := url.Parse(strings.TrimSpace(p.RedirectURL))
	if err != nil || len(p.RedirectURL) > 4096 || u.Scheme != "http" || (u.Host != "localhost:53682" && u.Host != "127.0.0.1:53682") {
		return nil, badParams("paste the whole address the browser landed on (it starts with %s)", c.redirect)
	}
	q := u.Query()
	if e := q.Get("error"); e != "" {
		return nil, apierr.New(apierr.Forbidden, "the provider refused the sign-in: %s", firstWords(q.Get("error_description")+" "+e))
	}
	if !equal(q.Get("state"), pend.State) {
		return nil, badParams("the address belongs to another sign-in: start it again")
	}
	code := q.Get("code")
	if code == "" || len(code) > 2048 {
		return nil, badParams("the address has no sign-in code")
	}
	secret, _ := reveal(c.secret)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {c.redirect},
		"client_id": {c.id}, "client_secret": {secret}, "code_verifier": {pend.Verifier}}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	if err := d.post(ctx, d.Endpoints[p.Type+".token"], form, &tok); err != nil {
		return nil, err
	}
	if tok.Error != "" || tok.AccessToken == "" || tok.RefreshToken == "" {
		return nil, apierr.New(apierr.Forbidden, "the code was not accepted: %s", firstWords(tok.Description+" "+tok.Error))
	}
	token, _ := json.Marshal(map[string]string{"access_token": tok.AccessToken, "token_type": tok.TokenType,
		"refresh_token": tok.RefreshToken, "expiry": d.now().Add(time.Duration(tok.ExpiresIn) * time.Second).UTC().Format(time.RFC3339Nano)})
	s := section{"type": p.Type, "token": string(token)}
	if p.Type == "drive" {
		s["scope"] = "drive"
	} else {
		var drive struct {
			ID        string `json:"id"`
			DriveType string `json:"driveType"`
		}
		if err := d.get(ctx, d.Endpoints["onedrive.drive"], tok.AccessToken, &drive); err != nil {
			return nil, err
		}
		if !idSafe(drive.ID) || (drive.DriveType != "personal" && drive.DriveType != "business" && drive.DriveType != "documentLibrary") {
			return nil, apierr.New(apierr.ExecFailed, "OneDrive answered with an unknown drive")
		}
		s["drive_id"], s["drive_type"] = drive.ID, drive.DriveType
	}
	if err := d.saveRemote(p.Remote, s, remoteMeta{Type: p.Type, AuthenticatedAt: d.now().UTC()}); err != nil {
		return nil, err
	}
	_ = os.Remove(d.oauthPath(p.Remote))
	return Remote{Remote: p.Remote, Type: p.Type, State: "ready"}, nil
}

func idSafe(s string) bool {
	return s != "" && len(s) < 256 && !strings.ContainsAny(s, " \t\r\n\x00[]=")
}

func firstWords(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func (d Deps) post(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return apierr.New(apierr.Internal, "bad endpoint")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return d.do(req, out)
}

func (d Deps) get(ctx context.Context, endpoint, bearer string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return apierr.New(apierr.Internal, "bad endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	return d.do(req, out)
}

// do sends a request to a provider and decodes its JSON answer, whatever the status: the errors are in it.
func (d Deps) do(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := d.HTTP.Do(req)
	if err != nil {
		return apierr.New(apierr.ExecFailed, "the provider cannot be reached")
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return apierr.New(apierr.ExecFailed, "the provider answered with HTTP %d", resp.StatusCode)
	}
	return nil
}
