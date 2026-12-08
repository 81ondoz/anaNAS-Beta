// SPDX-License-Identifier: AGPL-3.0-only

package notifications

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/module"
)

// Channel types.
const (
	Email    = "email"
	Telegram = "telegram"
	Ntfy     = "ntfy"
	Webhook  = "webhook"
)

// Config is what a channel shows. The secret (SMTP password, bot token, ntfy token, HMAC key) is apart.
type Config struct {
	Host     string   `json:"host,omitempty"`
	Port     int      `json:"port,omitempty"`
	Security string   `json:"security,omitempty"` // starttls or tls
	Username string   `json:"username,omitempty"`
	From     string   `json:"from,omitempty"`
	To       []string `json:"to,omitempty"`
	APIURL   string   `json:"api_url,omitempty"`
	ChatID   string   `json:"chat_id,omitempty"`
	Server   string   `json:"server_url,omitempty"`
	Topic    string   `json:"topic,omitempty"`
	URL      string   `json:"url,omitempty"`
}

type channel struct {
	ID      string
	Type    string
	Label   string
	Enabled bool
	Config  Config
	Secret  []byte
}

var (
	hostRe     = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$|^\[[0-9A-Fa-f:.]+\]$`)
	userRe     = regexp.MustCompile(`^[^\x00-\x1f\x7f]{1,128}$`)
	chatRe     = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z0-9_]{5,32})$`)
	botTokenRe = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,100}$`)
	topicRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func httpURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" || len(raw) > 512 {
		return errors.New("an http or https URL without credentials")
	}
	return nil
}

// validate checks the configuration of a channel type; secret tells whether a secret is (or stays) set.
func validate(typ string, c *Config, secret bool) error {
	switch typ {
	case Email:
		if !hostRe.MatchString(c.Host) {
			return errors.New("host is a host name or address")
		}
		if c.Security != "starttls" && c.Security != "tls" {
			return errors.New("security is starttls or tls")
		}
		if c.Port == 0 {
			c.Port = map[string]int{"starttls": 587, "tls": 465}[c.Security]
		}
		if c.Port < 1 || c.Port > 65535 {
			return errors.New("port is 1 to 65535")
		}
		if c.Username != "" && (!userRe.MatchString(c.Username) || !secret) {
			return errors.New("a user name needs a password")
		}
		if _, err := mail.ParseAddress(c.From); err != nil || strings.ContainsAny(c.From, "\r\n") {
			return errors.New("from is an e-mail address")
		}
		if len(c.To) == 0 || len(c.To) > 10 {
			return errors.New("to lists one to ten addresses")
		}
		for _, a := range c.To {
			if _, err := mail.ParseAddress(a); err != nil || strings.ContainsAny(a, "\r\n") {
				return fmt.Errorf("not an e-mail address: %q", a)
			}
		}
	case Telegram:
		if c.APIURL == "" {
			c.APIURL = "https://api.telegram.org"
		}
		if err := httpURL(c.APIURL); err != nil {
			return fmt.Errorf("api_url: %w", err)
		}
		if !chatRe.MatchString(c.ChatID) {
			return errors.New("chat_id is a number or an @channel name")
		}
		if !secret {
			return errors.New("the bot token is required")
		}
	case Ntfy:
		if err := httpURL(c.Server); err != nil {
			return fmt.Errorf("server_url: %w", err)
		}
		if !topicRe.MatchString(c.Topic) {
			return errors.New("topic is up to 64 letters, digits, dashes or underscores")
		}
	case Webhook:
		if err := httpURL(c.URL); err != nil {
			return fmt.Errorf("url: %w", err)
		}
	default:
		return errors.New("type is email, telegram, ntfy or webhook")
	}
	// Only the fields of the type are kept.
	keep := Config{}
	switch typ {
	case Email:
		keep = Config{Host: c.Host, Port: c.Port, Security: c.Security, Username: c.Username, From: c.From, To: c.To}
	case Telegram:
		keep = Config{APIURL: c.APIURL, ChatID: c.ChatID}
	case Ntfy:
		keep = Config{Server: c.Server, Topic: c.Topic}
	case Webhook:
		keep = Config{URL: c.URL}
	}
	*c = keep
	return nil
}

func (s *Service) channel(ctx context.Context, id string) (*channel, error) {
	var c channel
	var cfg string
	err := s.DB.QueryRowContext(ctx, `SELECT id, type, label, enabled, config, secret FROM notify_channels WHERE id = ?`, id).
		Scan(&c.ID, &c.Type, &c.Label, &c.Enabled, &cfg, &c.Secret)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(cfg), &c.Config); err != nil {
		return nil, err
	}
	return &c, nil
}

func secretContext(id string) string { return "notify-channel:" + id }

func (h handlers) channelList(w http.ResponseWriter, r *http.Request) {
	rows, err := h.DB.QueryContext(r.Context(), `SELECT id, type, label, enabled, config, secret IS NOT NULL, last_sent, last_error FROM notify_channels ORDER BY id`)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, typ, label, cfg, lastErr string
		var enabled, hasSecret bool
		var last int64
		if err := rows.Scan(&id, &typ, &label, &enabled, &cfg, &hasSecret, &last, &lastErr); err != nil {
			h.Upstream(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "type": typ, "label": label, "enabled": enabled, "config": json.RawMessage(cfg),
			"has_secret": hasSecret, "last_sent": last, "last_error": lastErr})
	}
	if err := rows.Err(); err != nil {
		h.Upstream(w, r, err)
		return
	}
	module.WriteJSON(w, 200, map[string]any{"channels": out})
}

func (h handlers) channelPut(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      string  `json:"id"`
		Type    string  `json:"type"`
		Label   string  `json:"label"`
		Enabled *bool   `json:"enabled"`
		Config  Config  `json:"config"`
		Secret  *string `json:"secret"` // absent keeps the stored one, "" removes it
	}
	if !module.Decode(w, r, &in) {
		return
	}
	create := r.Method == http.MethodPost
	var old *channel
	if !create {
		in.ID = chi.URLParam(r, "id")
		var err error
		if old, err = h.channel(r.Context(), in.ID); errors.Is(err, sql.ErrNoRows) {
			module.WriteError(w, 404, "not_found", "No such channel")
			return
		} else if err != nil {
			h.Upstream(w, r, err)
			return
		}
		if in.Type == "" {
			in.Type = old.Type
		}
	}
	if !idRe.MatchString(in.ID) || !labelRe.MatchString(in.Label) {
		module.WriteError(w, 400, "invalid_params", "An id is a lowercase letter followed by up to 30 letters, digits or dashes; a label has 1 to 64 printable characters")
		return
	}
	if old != nil && in.Type != old.Type {
		module.WriteError(w, 400, "invalid_params", "The type of a channel cannot change")
		return
	}
	var sealed []byte
	switch {
	case in.Secret == nil && old != nil:
		sealed = old.Secret
	case in.Secret != nil && *in.Secret != "":
		if len(*in.Secret) > 512 || strings.ContainsAny(*in.Secret, "\r\n\x00") {
			module.WriteError(w, 400, "invalid_params", "The secret has at most 512 characters on one line")
			return
		}
		if in.Type == Telegram && !botTokenRe.MatchString(*in.Secret) {
			module.WriteError(w, 400, "invalid_params", "Not a Telegram bot token")
			return
		}
		if h.Box == nil {
			module.WriteError(w, 503, "unavailable", errNoBox.Error())
			return
		}
		sealed = h.Box.Seal([]byte(*in.Secret), secretContext(in.ID))
	}
	if err := validate(in.Type, &in.Config, len(sealed) > 0); err != nil {
		module.WriteError(w, 400, "invalid_params", err.Error())
		return
	}
	enabled := in.Enabled == nil || *in.Enabled
	cfg, _ := json.Marshal(in.Config)
	var res sql.Result
	var err error
	if create {
		res, err = h.DB.ExecContext(r.Context(), `INSERT OR IGNORE INTO notify_channels (id, type, label, config, secret, enabled, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			in.ID, in.Type, in.Label, string(cfg), sealed, enabled, h.Now().UnixMilli())
	} else {
		res, err = h.DB.ExecContext(r.Context(), `UPDATE notify_channels SET label = ?, config = ?, secret = ?, enabled = ? WHERE id = ?`,
			in.Label, string(cfg), sealed, enabled, in.ID)
	}
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		module.WriteError(w, 409, "already_exists", "A channel with this id exists")
		return
	}
	h.event(r, "notifications.channel.saved", "channel", in.ID, "Notification channel "+in.ID+" saved")
	status := 200
	if create {
		status = 201
	}
	module.WriteJSON(w, status, map[string]any{"id": in.ID, "type": in.Type, "label": in.Label, "enabled": enabled,
		"config": in.Config, "has_secret": len(sealed) > 0, "last_sent": 0, "last_error": ""})
}

func (h handlers) channelDelete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	res, err := h.DB.ExecContext(r.Context(), `DELETE FROM notify_channels WHERE id = ?`, id)
	if err != nil {
		h.Upstream(w, r, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		module.WriteError(w, 404, "not_found", "No such channel")
		return
	}
	// The rules forget the channel.
	rules, _ := h.rules(r.Context())
	for _, ru := range rules {
		keep := []string{}
		for _, c := range ru.Channels {
			if c != id {
				keep = append(keep, c)
			}
		}
		if len(keep) != len(ru.Channels) {
			raw, _ := json.Marshal(keep)
			_, _ = h.DB.ExecContext(r.Context(), `UPDATE notify_rules SET channels = ? WHERE id = ?`, string(raw), ru.ID)
		}
	}
	h.event(r, "notifications.channel.deleted", "channel", id, "Notification channel "+id+" deleted")
	w.WriteHeader(204)
}

func (h handlers) channelTest(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := h.channel(r.Context(), id); errors.Is(err, sql.ErrNoRows) {
		module.WriteError(w, 404, "not_found", "No such channel")
		return
	} else if err != nil {
		h.Upstream(w, r, err)
		return
	}
	msg := message{Title: "anaNAS test notification", Text: "This is a test sent by " + h.User(r).Username + ".",
		Severity: eventlog.Info, Event: eventlog.Event{Type: "notifications.test", Severity: eventlog.Info, Time: h.Now().UTC(),
			Message: "Test notification", Data: json.RawMessage("{}")}}
	err := h.send(r.Context(), id, msg)
	h.channelResult(r.Context(), id, err)
	out := map[string]any{"sent": err == nil, "error": ""}
	if err != nil {
		out["error"] = err.Error()
	}
	module.WriteJSON(w, 200, out)
}

// ---- sending ----

type message struct {
	Title    string
	Text     string
	Severity string
	Event    eventlog.Event
}

func messageOf(ev eventlog.Event) message {
	title := "anaNAS " + ev.Severity + ": " + ev.Type
	text := ev.Message + "\n" + ev.Time.UTC().Format(time.RFC1123)
	return message{Title: title, Text: text, Severity: ev.Severity, Event: ev}
}

// oneLine keeps a header value on one printable line.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

func (s *Service) send(ctx context.Context, id string, msg message) error {
	c, err := s.channel(ctx, id)
	if err != nil {
		return err
	}
	if !c.Enabled {
		return errors.New("the channel is switched off")
	}
	var secret string
	if len(c.Secret) > 0 {
		if s.Box == nil {
			return errNoBox
		}
		plain, err := s.Box.Open(c.Secret, secretContext(c.ID))
		if err != nil {
			return errors.New("the channel secret does not open: save it again")
		}
		secret = string(plain)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch c.Type {
	case Email:
		return s.sendMail(ctx, c.Config, secret, msg)
	case Telegram:
		body, _ := json.Marshal(map[string]any{"chat_id": c.Config.ChatID, "text": msg.Title + "\n" + msg.Text})
		err := s.post(ctx, strings.TrimRight(c.Config.APIURL, "/")+"/bot"+secret+"/sendMessage", body, map[string]string{"Content-Type": "application/json"})
		if err != nil && secret != "" {
			err = errors.New(strings.ReplaceAll(err.Error(), secret, "<token>")) // the token is part of the URL
		}
		return err
	case Ntfy:
		hdr := map[string]string{"Title": oneLine(msg.Title), "Priority": map[string]string{eventlog.Error: "5", eventlog.Warning: "4"}[msg.Severity],
			"Tags": msg.Severity, "Content-Type": "text/plain; charset=utf-8"}
		if hdr["Priority"] == "" {
			hdr["Priority"] = "3"
		}
		if secret != "" {
			hdr["Authorization"] = "Bearer " + secret
		}
		return s.post(ctx, strings.TrimRight(c.Config.Server, "/")+"/"+c.Config.Topic, []byte(msg.Text), hdr)
	case Webhook:
		body, _ := json.Marshal(map[string]any{"title": msg.Title, "text": msg.Text, "event": msg.Event})
		hdr := map[string]string{"Content-Type": "application/json", "X-anaNAS-Event": oneLine(msg.Event.Type)}
		if secret != "" {
			m := hmac.New(sha256.New, []byte(secret))
			m.Write(body)
			hdr["X-anaNAS-Signature"] = "sha256=" + hex.EncodeToString(m.Sum(nil))
		}
		return s.post(ctx, c.Config.URL, body, hdr)
	}
	return fmt.Errorf("unknown channel type %q", c.Type)
}

func (s *Service) post(ctx context.Context, target string, body []byte, hdr map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the server answered HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *Service) sendMail(ctx context.Context, c Config, password string, msg message) error {
	addr := net.JoinHostPort(strings.Trim(c.Host, "[]"), strconv.Itoa(c.Port))
	conf := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.TLS != nil {
		conf = s.TLS.Clone()
	}
	conf.ServerName = strings.Trim(c.Host, "[]")
	d := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if c.Security == "tls" {
		conn, err = (&tls.Dialer{NetDialer: d, Config: conf}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	cl, err := smtp.NewClient(conn, conf.ServerName)
	if err != nil {
		conn.Close()
		return err
	}
	defer cl.Close()
	if c.Security == "starttls" {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return errors.New("the server does not offer STARTTLS")
		}
		if err := cl.StartTLS(conf); err != nil {
			return err
		}
	}
	if c.Username != "" {
		if err := cl.Auth(smtp.PlainAuth("", c.Username, password, conf.ServerName)); err != nil {
			return err
		}
	}
	from, _ := mail.ParseAddress(c.From)
	if err := cl.Mail(from.Address); err != nil {
		return err
	}
	to := make([]string, 0, len(c.To))
	for _, a := range c.To {
		p, _ := mail.ParseAddress(a)
		if err := cl.Rcpt(p.Address); err != nil {
			return err
		}
		to = append(to, p.String())
	}
	wc, err := cl.Data()
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s\r\n",
		from.String(), strings.Join(to, ", "), mime.QEncoding.Encode("utf-8", oneLine(msg.Title)), time.Now().Format(time.RFC1123Z), msg.Text)
	if _, err := io.WriteString(wc, b.String()); err != nil {
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return cl.Quit()
}
