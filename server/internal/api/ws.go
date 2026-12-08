// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/hub"
	"github.com/81ondoz/ananas/server/internal/jobs"
)

const (
	wsQueue        = 256
	wsReadLimit    = 4096
	wsWriteTimeout = 10 * time.Second
	wsRecheck      = 30 * time.Second
)

// websocket serves GET /api/v1/ws. The client sends
//
//	{"type":"subscribe","topics":["metrics","jobs","events"]}
//	{"type":"unsubscribe","topics":[...]}
//	{"type":"ping"}
//
// and receives hub messages {"type","topic","time","data"}. The session cookie authenticates the upgrade and
// the library refuses a cross-origin Origin header; the session is checked again while the socket is open.
func (s *server) websocket(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		writeError(w, 401, "unauthenticated", "Sign in first")
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has already replied
	}
	defer conn.CloseNow()
	conn.SetReadLimit(wsReadLimit)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	sub := s.Hub.Subscribe(wsQueue)
	defer sub.Close()
	if sess, err := s.Auth.Authenticate(ctx, cookie.Value); err == nil {
		s.wsFilter(ctx, sub, sess.User)
	} else {
		conn.Close(websocket.StatusPolicyViolation, "session expired")
		return
	}

	// Reader: commands from the client.
	readErr := make(chan error, 1)
	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				readErr <- err
				return
			}
			var cmd struct {
				Type   string   `json:"type"`
				Topics []string `json:"topics"`
			}
			if err := json.Unmarshal(data, &cmd); err != nil || len(cmd.Topics) > 8 {
				readErr <- errBadCommand
				return
			}
			switch cmd.Type {
			case "subscribe", "unsubscribe":
				for _, t := range cmd.Topics {
					if !sub.Set(t, cmd.Type == "subscribe") {
						readErr <- errBadCommand
						return
					}
				}
				sub.Send("subscribed", map[string]any{"topics": sub.Topics()})
			case "ping":
				sub.Send("pong", nil)
			default:
				readErr <- errBadCommand
				return
			}
		}
	}()

	sub.Send("hello", map[string]any{"topics": []string{hub.TopicMetrics, hub.TopicJobs, hub.TopicEvents}})
	recheck := time.NewTicker(wsRecheck)
	defer recheck.Stop()
	for {
		select {
		case payload := <-sub.C():
			wctx, wcancel := context.WithTimeout(ctx, wsWriteTimeout)
			err := conn.Write(wctx, websocket.MessageText, payload)
			wcancel()
			if err != nil {
				return
			}
		case <-sub.Lagged():
			conn.Close(websocket.StatusPolicyViolation, "client too slow")
			return
		case err := <-readErr:
			if errors.Is(err, errBadCommand) {
				conn.Close(websocket.StatusUnsupportedData, "unknown command")
			}
			return
		case <-recheck.C:
			if _, err := s.Auth.Authenticate(ctx, cookie.Value); errors.Is(err, auth.ErrNoSession) {
				conn.Close(websocket.StatusPolicyViolation, "session expired")
				return
			}
		case <-ctx.Done():
			conn.Close(websocket.StatusGoingAway, "server shutting down")
			return
		}
	}
}

var errBadCommand = errors.New("bad websocket command")

// wsFilter limits a session without system.audit (role user) to its own jobs, with their log lines, and to the
// events it is the actor of, as GET /jobs and /events. Metrics are for every role that has
// system.read.
func (s *server) wsFilter(ctx context.Context, sub *hub.Subscriber, u auth.User) {
	if s.reg.Allowed(u.Role, "system.audit") {
		return
	}
	metrics := s.reg.Allowed(u.Role, "system.read")
	own := map[string]bool{} // the user's job IDs; read and written only by the filter, under the hub's lock
	if s.Jobs != nil {
		if list, err := s.Jobs.ListBy(ctx, u.Username, true, 500); err == nil {
			for _, j := range list {
				own[j.ID] = true
			}
		}
	}
	sub.SetFilter(func(topic, _ string, data any) bool {
		switch v := data.(type) {
		case *jobs.Job:
			if v.CreatedBy == u.Username {
				own[v.ID] = true
			}
			return own[v.ID]
		case map[string]any:
			if topic == hub.TopicJobs {
				id, _ := v["job_id"].(string)
				return own[id]
			}
		case eventlog.Event:
			return v.Actor == u.Username
		}
		return topic == hub.TopicMetrics && metrics
	})
}
