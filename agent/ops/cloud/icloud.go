// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// iCloud sign-in: the Apple ID password is used for one sign-in and never saved. The agent writes
// it, obscured, into a configuration file in tmpfs owned by the service user, and drives rclone's own sign-in
// (SRP, then the 2FA code) through "rclone rcd" on a unix socket, so neither the password nor the code is on
// a command line. When the code is accepted the trust token and cookies are saved and the file is removed;
// a sign-in left waiting expires after ten minutes and disappears at the next reboot anyway.

const pendingValid = 10 * time.Minute

type icloudPending struct {
	Service string    `json:"service"`
	State   string    `json:"state"`
	Created time.Time `json:"created"`
}

func (d Deps) pendingDir(id string) string  { return filepath.Join(d.Tmp, id) }
func (d Deps) pendingMeta(id string) string { return filepath.Join(d.Tmp, id+".json") }

func (d Deps) pendingFresh(id string) bool {
	var p icloudPending
	if readJSON(d.pendingMeta(id), &p) != nil {
		return false
	}
	if d.now().Sub(p.Created) > pendingValid {
		d.dropPending(id)
		return false
	}
	return true
}

func (d Deps) dropPending(id string) {
	_ = os.RemoveAll(d.pendingDir(id))
	_ = os.Remove(d.pendingMeta(id))
}

// configOut is rclone's answer to a configuration step (fs.ConfigOut).
type configOut struct {
	State  string `json:"State"`
	Error  string `json:"Error"`
	Option *struct {
		Name string `json:"Name"`
		Help string `json:"Help"`
	} `json:"Option"`
}

func (d Deps) icloudStart(ctx context.Context, p remoteParams) (any, error) {
	if !appleIDRe.MatchString(p.AppleID) {
		return nil, badParams("invalid Apple ID")
	}
	if p.Password == "" || len(p.Password) > 256 || strings.ContainsAny(p.Password, "\r\n\x00") {
		return nil, badParams("invalid password")
	}
	service := p.Service
	if service == "" {
		service = "drive"
	}
	if service != "drive" && service != "photos" {
		return nil, badParams("the iCloud service is drive or photos")
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	d.dropPending(p.Remote)
	if err := os.MkdirAll(d.Tmp, 0o711); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot prepare the sign-in")
	}
	dir := d.pendingDir(p.Remote)
	conf := filepath.Join(dir, "rclone.conf")
	data, err := section{"type": "iclouddrive", "apple_id": p.AppleID, "service": service, "password": obscure(p.Password)}.render(p.Remote)
	if err != nil {
		return nil, badParams("invalid Apple ID")
	}
	if os.Mkdir(dir, 0o700) != nil || os.WriteFile(conf, data, 0o600) != nil || d.chown(conf, cred) != nil || d.chown(dir, cred) != nil {
		d.dropPending(p.Remote)
		return nil, apierr.New(apierr.Internal, "cannot prepare the sign-in")
	}
	out, err := d.configStep(ctx, p.Remote, map[string]any{"nonInteractive": true})
	if err != nil {
		d.dropPending(p.Remote)
		return nil, err
	}
	return d.afterStep(p.Remote, service, out)
}

func (d Deps) remoteVerify(ctx context.Context, raw json.RawMessage) (any, error) {
	var p remoteParams
	if err := json.Unmarshal(raw, &p); err != nil || checkID("remote", p.Remote) != nil {
		return nil, badParams("invalid parameters")
	}
	code := strings.ToLower(strings.TrimSpace(p.Code))
	if !codeRe.MatchString(code) {
		return nil, badParams("the code is six digits (or sms, or the number of a phone)")
	}
	var pend icloudPending
	if !d.pendingFresh(p.Remote) || readJSON(d.pendingMeta(p.Remote), &pend) != nil {
		return nil, apierr.New(apierr.Busy, "no sign-in waits for a code for %s: start it again", p.Remote)
	}
	out, err := d.configStep(ctx, p.Remote, map[string]any{"nonInteractive": true, "continue": true, "state": pend.State, "result": code})
	if err != nil {
		return nil, err
	}
	return d.afterStep(p.Remote, pend.Service, out)
}

// configStep runs one step of rclone's configuration of the pending remote.
func (d Deps) configStep(ctx context.Context, id string, opt map[string]any) (configOut, error) {
	cred, err := d.svc()
	if err != nil {
		return configOut{}, err
	}
	raw, err := d.RC(ctx, cred, d.pendingDir(id), "config/update", map[string]any{"name": id, "parameters": map[string]any{}, "opt": opt})
	if err != nil {
		return configOut{}, err
	}
	var out configOut
	if json.Unmarshal(raw, &out) != nil {
		return configOut{}, apierr.New(apierr.ExecFailed, "rclone answered the sign-in with something unexpected")
	}
	return out, nil
}

// afterStep saves the account when rclone has finished, or records the question it asks next.
func (d Deps) afterStep(id, service string, out configOut) (any, error) {
	if out.Error != "" {
		d.dropPending(id) // the obscured password never outlives a failed step
		return nil, apierr.New(apierr.Forbidden, "iCloud refused the sign-in: %s", firstWords(out.Error))
	}
	if out.State != "" {
		if strings.ContainsAny(out.State, "\r\n\x00") || len(out.State) > 4096 {
			d.dropPending(id)
			return nil, apierr.New(apierr.ExecFailed, "rclone answered the sign-in with something unexpected")
		}
		raw, _ := json.Marshal(icloudPending{Service: service, State: out.State, Created: d.now().UTC()})
		if err := writeRoot(d.pendingMeta(id), raw); err != nil {
			d.dropPending(id)
			return nil, apierr.New(apierr.Internal, "cannot save the sign-in")
		}
		res := map[string]any{"remote": id, "type": "iclouddrive", "state": "pending_code"}
		if out.Option != nil {
			res["question"] = firstWords(out.Option.Help)
		}
		return res, nil
	}
	root, err := os.OpenRoot(d.pendingDir(id))
	if err != nil {
		return nil, apierr.New(apierr.Internal, "the sign-in left no configuration")
	}
	defer root.Close()
	data, err := root.ReadFile("rclone.conf")
	s, ok := parseSection(data, id)
	if err != nil || !ok || s["trust_token"] == "" {
		d.dropPending(id)
		return nil, apierr.New(apierr.ExecFailed, "iCloud gave no trust token: sign in again")
	}
	keep := section{"type": "iclouddrive", "apple_id": s["apple_id"], "service": service}
	for _, k := range keepKeys {
		if s[k] != "" {
			keep[k] = s[k]
		}
	}
	if err := d.saveRemote(id, keep, remoteMeta{Type: "iclouddrive", Service: service, AuthenticatedAt: d.now().UTC()}); err != nil {
		return nil, err
	}
	d.dropPending(id)
	return Remote{Remote: id, Type: "iclouddrive", Service: service, State: "ready"}, nil
}

// reapPending removes every sign-in that waits longer than pendingValid, and the private directory of one
// whose metadata was never written, so the obscured password is gone after ten minutes even when nothing
// lists the remotes (the LXC is down).
func (d Deps) reapPending() {
	entries, _ := os.ReadDir(d.Tmp)
	for _, e := range entries {
		id := strings.TrimSuffix(e.Name(), ".json")
		if !idRe.MatchString(id) {
			continue
		}
		if _, err := os.Stat(d.pendingMeta(id)); err == nil {
			d.pendingFresh(id) // drops it when stale
			continue
		}
		if info, err := e.Info(); err == nil && d.now().Sub(info.ModTime()) > pendingValid {
			d.dropPending(id)
		}
	}
}
