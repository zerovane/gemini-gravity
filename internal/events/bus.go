package events

import (
	"sync"
	"time"
)

// Event represents an internal lifecycle or telemetry notification.
type Event struct {
	Type      string         `json:"type"`
	Timestamp time.Time      `json:"ts"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// Handler consumes published events asynchronously.
type Handler func(Event)

// Bus is a lightweight in-process event bus (Phase 1 extension point for future UI/monitors).
type Bus struct {
	mu       sync.RWMutex
	handlers []Handler
}

func NewBus() *Bus {
	return &Bus{}
}

func (b *Bus) Subscribe(h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers = append(b.handlers, h)
}

func (b *Bus) Publish(eventType string, payload map[string]any) {
	b.mu.RLock()
	hs := make([]Handler, len(b.handlers))
	copy(hs, b.handlers)
	b.mu.RUnlock()

	ev := Event{
		Type:      eventType,
		Timestamp: time.Now().UTC(),
		Payload:   payload,
	}
	for _, h := range hs {
		go h(ev)
	}
}
