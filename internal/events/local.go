package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
)

const localQueue = 1024

type localMsg struct {
	tenant string
	typ    string
	data   json.RawMessage
}

// Local is an in-process bus for a process running without Redis. It has the
// Publisher's Publish and the Hub's On, so callers use either through the same
// call sites. Handlers run in publish order on one goroutine of Local's own,
// never on the publisher's: publishers hold locks the handlers also take, and a
// handler on the publisher's goroutine would deadlock the ring path.
//
// A nil *Local is a valid no-op, like a nil Publisher or Hub.
type Local struct {
	log *slog.Logger
	q   chan localMsg

	mu       sync.RWMutex
	handlers map[string][]func(tenant string, data json.RawMessage)

	done chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

// NewLocal starts the in-process bus. Call Close to stop its goroutine.
func NewLocal() *Local {
	l := &Local{
		log:      slog.Default().With("component", "events.local"),
		q:        make(chan localMsg, localQueue),
		handlers: map[string][]func(string, json.RawMessage){},
		done:     make(chan struct{}),
	}
	l.wg.Add(1)
	go l.run()
	return l
}

// Publish encodes data at once (the caller may reuse it) and queues it. It never
// blocks: a full queue drops the message and logs, as a lost pub/sub message
// would. After Close it drops silently.
func (l *Local) Publish(_ context.Context, tenantID, typ string, data any) {
	if l == nil {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		l.log.Warn("events: encode failed", "type", typ, "err", err)
		return
	}
	select {
	case <-l.done:
		return
	default:
	}
	select {
	case l.q <- localMsg{tenant: tenantID, typ: typ, data: raw}:
	default:
		l.log.Warn("events: local bus full, dropping message", "type", typ)
	}
}

// On registers a handler for an event type. It is safe to call before or after
// publishing starts and from any goroutine; a handler added later sees only
// messages dequeued after it was added. Handlers must not call Close.
func (l *Local) On(typ string, fn func(tenant string, data json.RawMessage)) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.handlers[typ] = append(l.handlers[typ], fn)
	l.mu.Unlock()
}

// Close stops the drain goroutine, waiting for a handler already running, and
// discards what is still queued. Safe to call more than once and on nil.
func (l *Local) Close() {
	if l == nil {
		return
	}
	l.once.Do(func() { close(l.done) })
	l.wg.Wait()
}

func (l *Local) run() {
	defer l.wg.Done()
	for {
		select {
		case <-l.done:
			return
		case m := <-l.q:
			// done wins over a queued message once closed.
			select {
			case <-l.done:
				return
			default:
			}
			l.deliver(m)
		}
	}
}

func (l *Local) deliver(m localMsg) {
	l.mu.RLock()
	fns := l.handlers[m.typ]
	l.mu.RUnlock()
	for _, fn := range fns {
		l.call(fn, m)
	}
}

// call keeps one panicking handler from killing the bus for everyone.
func (l *Local) call(fn func(string, json.RawMessage), m localMsg) {
	defer func() {
		if r := recover(); r != nil {
			l.log.Error("events: local handler panicked", "type", m.typ, "panic", r)
		}
	}()
	fn(m.tenant, m.data)
}
