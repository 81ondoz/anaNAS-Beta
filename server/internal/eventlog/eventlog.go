// SPDX-License-Identifier: AGPL-3.0-only

// Package eventlog is the persistent list of typed events: {type, actor, object, severity, data}.
// It feeds the events widget and the notification centre; entries are also pushed on the hub. Modules emit
// events here instead of calling each other.
//
// It is not the security audit trail of host operations: that one is written by the agent on the host.
package eventlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"time"

	"github.com/81ondoz/ananas/server/internal/hub"
)

// Severities.
const (
	Info    = "info"
	Warning = "warning"
	Error   = "error"
)

// Object is what an event is about, for example {share, Team}. The zero value means no single object.
type Object struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Event is one entry. Level and Kind repeat Severity and Type for clients written before.
type Event struct {
	ID       int64           `json:"id"`
	Time     time.Time       `json:"time"`
	Type     string          `json:"type"`
	Severity string          `json:"severity"`
	Actor    string          `json:"actor"`
	Object   *Object         `json:"object"`
	Message  string          `json:"message"`
	Data     json.RawMessage `json:"data"`
	Level    string          `json:"level"`
	Kind     string          `json:"kind"`
}

func newEvent(id int64, t time.Time, severity, typ, actor string, obj Object, message string, data json.RawMessage) Event {
	e := Event{ID: id, Time: t, Type: typ, Severity: severity, Actor: actor, Message: message, Data: data,
		Level: severity, Kind: typ}
	if obj != (Object{}) {
		e.Object = &obj
	}
	return e
}

// Log is safe for concurrent use.
type Log struct {
	db  *sql.DB
	hub *hub.Hub
	now func() time.Time

	mu        sync.Mutex
	listeners map[string][]func(Event)
}

// Listen calls fn, in its own goroutine, for every event of type typ (or of any type, for "*") added after it: modules react to each
// other's events instead of calling each other.
func (l *Log) Listen(typ string, fn func(Event)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listeners == nil {
		l.listeners = map[string][]func(Event){}
	}
	l.listeners[typ] = append(l.listeners[typ], fn)
}

// New returns a Log. hub may be nil.
func New(db *sql.DB, h *hub.Hub) *Log { return &Log{db: db, hub: h, now: time.Now} }

// Add records an event. Failures are returned but callers normally ignore them: losing an event must not
// fail the operation that produced it.
func (l *Log) Add(ctx context.Context, severity, typ, actor string, obj Object, message string, data any) error {
	if data == nil {
		data = struct{}{}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	now := l.now()
	res, err := l.db.ExecContext(context.WithoutCancel(ctx),
		`INSERT INTO events (time, level, kind, actor, object_type, object_id, message, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		now.UnixMilli(), severity, typ, actor, obj.Type, obj.ID, message, string(raw))
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	ev := newEvent(id, now.UTC(), severity, typ, actor, obj, message, raw)
	if l.hub != nil {
		l.hub.Publish(hub.TopicEvents, "event", ev)
	}
	l.mu.Lock()
	fns := append(append([]func(Event){}, l.listeners[typ]...), l.listeners["*"]...)
	l.mu.Unlock()
	for _, fn := range fns {
		go fn(ev)
	}
	return nil
}

// List returns the newest events first. before, when positive, pages back from that event ID.
func (l *Log) List(ctx context.Context, limit int, before int64) ([]Event, error) {
	return l.ListBy(ctx, "", limit, before)
}

// ListBy is List with only the events of one actor; "" is every actor (what role user sees).
func (l *Log) ListBy(ctx context.Context, actor string, limit int, before int64) ([]Event, error) {
	if limit < 1 || limit > 500 {
		limit = 100
	}
	if before <= 0 {
		before = 1<<63 - 1
	}
	rows, err := l.db.QueryContext(ctx, `SELECT id, time, level, kind, actor, object_type, object_id, message, data
		FROM events WHERE id < ? AND (? = '' OR actor = ?) ORDER BY id DESC LIMIT ?`, before, actor, actor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var id, ms int64
		var severity, typ, who, message, data string
		var obj Object
		if err := rows.Scan(&id, &ms, &severity, &typ, &who, &obj.Type, &obj.ID, &message, &data); err != nil {
			return nil, err
		}
		out = append(out, newEvent(id, time.UnixMilli(ms).UTC(), severity, typ, who, obj, message, json.RawMessage(data)))
	}
	return out, rows.Err()
}

// Prune removes the events older than cutoff.
func (l *Log) Prune(ctx context.Context, cutoff time.Time) error {
	_, err := l.db.ExecContext(ctx, `DELETE FROM events WHERE time < ?`, cutoff.UnixMilli())
	return err
}
