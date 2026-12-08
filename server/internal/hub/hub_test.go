// SPDX-License-Identifier: AGPL-3.0-only

package hub

import (
	"encoding/json"
	"sync"
	"testing"
)

func recv(t *testing.T, s *Subscriber) Message {
	t.Helper()
	select {
	case data := <-s.C():
		var m Message
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	default:
		t.Fatal("no message queued")
		return Message{}
	}
}

func TestPublishByTopic(t *testing.T) {
	h := New()
	a, b := h.Subscribe(4), h.Subscribe(4)
	defer a.Close()
	defer b.Close()
	if a.Set("nonsense", true) {
		t.Fatal("unknown topic accepted")
	}
	a.Set(TopicJobs, true)
	b.Set(TopicMetrics, true)
	h.Publish(TopicJobs, "job.updated", map[string]int{"progress": 10})
	m := recv(t, a)
	if m.Type != "job.updated" || m.Topic != TopicJobs || m.Time.IsZero() {
		t.Fatalf("unexpected message %+v", m)
	}
	if len(b.C()) != 0 {
		t.Fatal("message delivered to another topic")
	}
	a.Set(TopicJobs, false)
	h.Publish(TopicJobs, "job.updated", nil)
	if len(a.C()) != 0 {
		t.Fatal("message delivered after unsubscribing")
	}
	b.Send("subscribed", []string{TopicMetrics})
	if m := recv(t, b); m.Type != "subscribed" || m.Topic != "" {
		t.Fatalf("unexpected direct message %+v", m)
	}
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	h := New()
	slow, fast := h.Subscribe(2), h.Subscribe(16)
	slow.Set(TopicEvents, true)
	fast.Set(TopicEvents, true)
	for i := 0; i < 5; i++ {
		h.Publish(TopicEvents, "event", i) // must not block
	}
	select {
	case <-slow.Lagged():
	default:
		t.Fatal("slow subscriber not dropped")
	}
	if len(fast.C()) != 5 || h.Count(TopicEvents) != 1 {
		t.Fatalf("fast subscriber got %d messages, %d subscribers left", len(fast.C()), h.Count(TopicEvents))
	}
	slow.Close() // idempotent after the drop
	fast.Close()
	fast.Close()
	if h.Count(TopicEvents) != 0 {
		t.Fatal("subscribers left after Close")
	}
}

func TestWatch(t *testing.T) {
	h := New()
	var mu sync.Mutex
	var seen []int
	h.Watch(func(topic string, n int) {
		if topic == TopicMetrics {
			mu.Lock()
			seen = append(seen, n)
			mu.Unlock()
		}
	})
	a, b := h.Subscribe(1), h.Subscribe(1)
	a.Set(TopicMetrics, true)
	a.Set(TopicMetrics, true) // no change, no callback
	b.Set(TopicMetrics, true)
	b.Set(TopicJobs, true)
	a.Close()
	b.Set(TopicMetrics, false)
	mu.Lock()
	defer mu.Unlock()
	want := []int{1, 2, 1, 0}
	if len(seen) != len(want) {
		t.Fatalf("got %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("got %v, want %v", seen, want)
		}
	}
}
