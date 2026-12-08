// SPDX-License-Identifier: AGPL-3.0-only

// Package metrics relays the host metrics stream of the agent (sys.metrics.stream) to the hub. One stream is
// shared by every client, and it runs only while somebody is subscribed to the metrics topic.
package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/hub"
)

// virtualPrefixes are the per-guest interfaces Proxmox creates; the agent reports every interface but "lo".
var virtualPrefixes = []string{"veth", "tap", "fwbr", "fwpr", "fwln"}

// Streamer is the part of the agent client the pump uses.
type Streamer interface {
	Stream(ctx context.Context, user, op string, params any, fn func(json.RawMessage) error) error
}

// Pump connects the agent stream to the hub.
type Pump struct {
	Agent      Streamer
	Hub        *hub.Hub
	Events     *eventlog.Log // may be nil
	IntervalMS int           // sample interval asked to the agent; default 2000
	Retry      time.Duration // pause before reconnecting; default 5 s

	mu      sync.Mutex
	history []map[string]any
}

// historySize is ten minutes of samples at the default interval.
const historySize = 300

// History returns the most recent samples, oldest first. The pump runs only while somebody watches, so the
// history may end in the past: every sample carries its own time.
func (p *Pump) History() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]map[string]any{}, p.history...)
}

// FilterSample removes the per-guest virtual interfaces from a sample.
func FilterSample(raw json.RawMessage) (map[string]any, error) {
	var sample map[string]any
	if err := json.Unmarshal(raw, &sample); err != nil {
		return nil, err
	}
	nets, _ := sample["network"].([]any)
	kept := make([]any, 0, len(nets))
next:
	for _, n := range nets {
		name, _ := n.(map[string]any)["interface"].(string)
		for _, p := range virtualPrefixes {
			if strings.HasPrefix(name, p) {
				continue next
			}
		}
		kept = append(kept, n)
	}
	sample["network"] = kept
	return sample, nil
}

// Run relays samples until ctx is cancelled.
func (p *Pump) Run(ctx context.Context) {
	interval, retry := p.IntervalMS, p.Retry
	if interval == 0 {
		interval = 2000
	}
	if retry == 0 {
		retry = 5 * time.Second
	}
	demand := make(chan struct{}, 1)
	p.Hub.Watch(func(topic string, _ int) {
		if topic == hub.TopicMetrics {
			select {
			case demand <- struct{}{}:
			default:
			}
		}
	})
	connected := true // so that the first failure is reported once
	for ctx.Err() == nil {
		if p.Hub.Count(hub.TopicMetrics) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-demand:
			}
			continue
		}
		streamCtx, cancel := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		go func() { // stop the stream when the last subscriber leaves
			defer close(watchDone)
			for {
				select {
				case <-streamCtx.Done():
					return
				case <-demand:
					if p.Hub.Count(hub.TopicMetrics) == 0 {
						cancel()
						return
					}
				}
			}
		}()
		first := true
		err := p.Agent.Stream(streamCtx, "system", "sys.metrics.stream", map[string]int{"interval_ms": interval},
			func(raw json.RawMessage) error {
				sample, err := FilterSample(raw)
				if err != nil {
					return err
				}
				if first {
					first = false
					if !connected {
						connected = true
						p.event(ctx, eventlog.Info, "agent.up", "The host agent is reachable again")
					}
					p.Hub.Publish(hub.TopicMetrics, "agent.status", map[string]any{"connected": true})
				}
				p.mu.Lock()
				if p.history = append(p.history, sample); len(p.history) > historySize {
					p.history = p.history[1:]
				}
				p.mu.Unlock()
				p.Hub.Publish(hub.TopicMetrics, "metrics.sample", sample)
				return nil
			})
		stoppedByUs := streamCtx.Err() != nil
		cancel()
		<-watchDone // so that it cannot swallow a later demand signal
		if ctx.Err() != nil {
			return
		}
		if stoppedByUs && (err == nil || errors.Is(err, context.Canceled)) {
			continue // nobody is listening any more
		}
		// Clients get a short reason; addresses and TLS details stay out of the message.
		msg := "the agent closed the metrics stream"
		var aerr *agentclient.Error
		switch {
		case errors.Is(err, agentclient.ErrUnavailable):
			msg = "unreachable"
		case errors.Is(err, agentclient.ErrContract):
			msg = "incompatible contract version"
		case errors.As(err, &aerr):
			msg = "agent error: " + aerr.Code
		case err != nil:
			msg = "stream error"
		}
		p.Hub.Publish(hub.TopicMetrics, "agent.status", map[string]any{"connected": false, "error": msg})
		if connected {
			connected = false
			p.event(ctx, eventlog.Warning, "agent.down", "The host agent is not reachable: "+msg)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

func (p *Pump) event(ctx context.Context, level, kind, message string) {
	if p.Events != nil {
		_ = p.Events.Add(ctx, level, kind, "system", eventlog.Object{}, message, nil)
	}
}
