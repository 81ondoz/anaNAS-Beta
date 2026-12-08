// SPDX-License-Identifier: AGPL-3.0-only

// Package hub fans messages out to the connected WebSocket clients. Publishers (metrics pump, job manager,
// event log) never block: a subscriber that cannot keep up is dropped and has to reconnect.
package hub

import (
	"encoding/json"
	"sync"
	"time"
)

// Topics a client can subscribe to.
const (
	TopicMetrics = "metrics" // host metrics samples and the state of the agent connection
	TopicJobs    = "jobs"    // job state, progress and log lines
	TopicEvents  = "events"  // entries of the event log
)

// ValidTopic reports whether name is a known topic.
func ValidTopic(name string) bool {
	return name == TopicMetrics || name == TopicJobs || name == TopicEvents
}

// Message is the envelope of everything sent to clients.
type Message struct {
	Type  string    `json:"type"`  // for example "metrics.sample", "job.updated", "event"
	Topic string    `json:"topic"` // empty for control messages addressed to one client
	Time  time.Time `json:"time"`
	Data  any       `json:"data"`
}

// Hub is safe for concurrent use.
type Hub struct {
	mu       sync.Mutex
	subs     map[*Subscriber]struct{}
	watchers []func(topic string, subscribers int)
	now      func() time.Time
}

// New returns an empty hub.
func New() *Hub {
	return &Hub{subs: map[*Subscriber]struct{}{}, now: time.Now}
}

// Subscriber is one client. It starts with no topics.
type Subscriber struct {
	hub    *Hub
	ch     chan []byte
	topics map[string]bool
	lagged chan struct{}
	closed bool
	// filter, when set, keeps only the published messages it accepts (role user sees only its own jobs
	// and events). It runs with the hub locked: it must be quick and never call the hub.
	filter func(topic, typ string, data any) bool
}

// SetFilter sets the filter of the published messages (nil: every message of the subscribed topics).
func (s *Subscriber) SetFilter(f func(topic, typ string, data any) bool) {
	s.hub.mu.Lock()
	s.filter = f
	s.hub.mu.Unlock()
}

// Subscribe registers a client whose queue holds up to buffer messages.
func (h *Hub) Subscribe(buffer int) *Subscriber {
	s := &Subscriber{hub: h, ch: make(chan []byte, buffer), topics: map[string]bool{}, lagged: make(chan struct{})}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

// C delivers the messages, already encoded as JSON.
func (s *Subscriber) C() <-chan []byte { return s.ch }

// Lagged is closed when the subscriber was dropped because its queue was full.
func (s *Subscriber) Lagged() <-chan struct{} { return s.lagged }

// Topics returns the current subscriptions.
func (s *Subscriber) Topics() []string {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	var out []string
	for _, t := range []string{TopicMetrics, TopicJobs, TopicEvents} {
		if s.topics[t] {
			out = append(out, t)
		}
	}
	return out
}

// Set adds or removes one subscription. Unknown topics are ignored and reported as false.
func (s *Subscriber) Set(topic string, on bool) bool {
	if !ValidTopic(topic) {
		return false
	}
	h := s.hub
	h.mu.Lock()
	if s.closed || s.topics[topic] == on {
		h.mu.Unlock()
		return true
	}
	if on {
		s.topics[topic] = true
	} else {
		delete(s.topics, topic)
	}
	n, watchers := h.countLocked(topic), h.watchers
	h.mu.Unlock()
	for _, w := range watchers {
		w(topic, n)
	}
	return true
}

// Send queues a message for this subscriber only (replies to its own commands).
func (s *Subscriber) Send(typ string, data any) {
	payload := s.hub.encode(Message{Type: typ, Data: data})
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.deliverLocked(s, payload)
}

// Close removes the subscriber. It is safe to call more than once.
func (s *Subscriber) Close() {
	h := s.hub
	h.mu.Lock()
	if s.closed {
		h.mu.Unlock()
		return
	}
	changed := h.removeLocked(s)
	watchers := h.watchers
	counts := map[string]int{}
	for _, t := range changed {
		counts[t] = h.countLocked(t)
	}
	h.mu.Unlock()
	for t, n := range counts {
		for _, w := range watchers {
			w(t, n)
		}
	}
}

func (h *Hub) removeLocked(s *Subscriber) (topics []string) {
	s.closed = true
	delete(h.subs, s)
	for t := range s.topics {
		topics = append(topics, t)
	}
	s.topics = map[string]bool{}
	return topics
}

func (h *Hub) countLocked(topic string) int {
	n := 0
	for s := range h.subs {
		if s.topics[topic] {
			n++
		}
	}
	return n
}

func (h *Hub) encode(m Message) []byte {
	if m.Time.IsZero() {
		m.Time = h.now().UTC()
	}
	data, err := json.Marshal(m)
	if err != nil {
		data, _ = json.Marshal(Message{Type: "error", Time: m.Time, Data: "message could not be encoded"})
	}
	return data
}

// deliverLocked queues payload, or drops the subscriber when its queue is full.
func (h *Hub) deliverLocked(s *Subscriber, payload []byte) (dropped []string) {
	if s.closed {
		return nil
	}
	select {
	case s.ch <- payload:
		return nil
	default:
		close(s.lagged)
		return h.removeLocked(s)
	}
}

// Publish sends a message to every subscriber of topic.
func (h *Hub) Publish(topic, typ string, data any) {
	payload := h.encode(Message{Type: typ, Topic: topic, Data: data})
	h.mu.Lock()
	changed := map[string]bool{}
	for s := range h.subs {
		if s.topics[topic] && (s.filter == nil || s.filter(topic, typ, data)) {
			for _, t := range h.deliverLocked(s, payload) {
				changed[t] = true
			}
		}
	}
	counts := map[string]int{}
	for t := range changed {
		counts[t] = h.countLocked(t)
	}
	watchers := h.watchers
	h.mu.Unlock()
	for t, n := range counts {
		for _, w := range watchers {
			w(t, n)
		}
	}
}

// Count returns the number of subscribers of topic.
func (h *Hub) Count(topic string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.countLocked(topic)
}

// Watch registers fn, called with the new subscriber count whenever the audience of a topic changes. fn must
// not block and must not call back into the hub synchronously.
func (h *Hub) Watch(fn func(topic string, subscribers int)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watchers = append(h.watchers, fn)
}
