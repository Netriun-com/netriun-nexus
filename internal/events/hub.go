// SPDX-License-Identifier: AGPL-3.0-only

package events

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

type Hub struct {
	pid         atomic.Uint32
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	mu          sync.Mutex
	subscribers map[int64]map[chan struct{}]struct{}
}

// NewHub owns exactly one listener connection at a time, outside the query pool.
// Its lifetime is explicitly closed by the web process, not a startup timeout.
func NewHub(config *pgx.ConnConfig) *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	h := &Hub{ctx: ctx, cancel: cancel, done: make(chan struct{}), subscribers: map[int64]map[chan struct{}]struct{}{}}
	config = config.Copy()
	config.RuntimeParams["application_name"] = "nexus-events-listener:" + config.RuntimeParams["search_path"]
	go h.run(config)
	return h
}
func (h *Hub) BackendPID() uint32 { return h.pid.Load() }

func (h *Hub) Done() <-chan struct{} { return h.ctx.Done() }
func (h *Hub) Close()                { h.cancel(); <-h.done }
func (h *Hub) Subscribe(workspace int64) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subscribers[workspace] == nil {
		h.subscribers[workspace] = map[chan struct{}]struct{}{}
	}
	h.subscribers[workspace][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subscribers[workspace], ch)
		if len(h.subscribers[workspace]) == 0 {
			delete(h.subscribers, workspace)
		}
	}
}
func (h *Hub) wake(workspace int64, all bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ws, streams := range h.subscribers {
		if !all && ws != workspace {
			continue
		}
		for ch := range streams {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}
func (h *Hub) run(config *pgx.ConnConfig) {
	defer close(h.done)
	delay := 100 * time.Millisecond
	for h.ctx.Err() == nil {
		connect, cancel := context.WithTimeout(h.ctx, 5*time.Second)
		conn, err := pgx.ConnectConfig(connect, config)
		if err == nil {
			_, err = conn.Exec(connect, "LISTEN nexus_events")
		}
		cancel()
		if err == nil {
			delay = 100 * time.Millisecond
			h.pid.Store(conn.PgConn().PID())
			// Heal every stream after a listener outage/initial LISTEN race. Each stream
			// rechecks authentication and policy before reading its own durable rows.
			h.wake(0, true)
			for h.ctx.Err() == nil {
				notification, waitErr := conn.WaitForNotification(h.ctx)
				if waitErr != nil {
					break
				}
				parts := strings.Split(notification.Payload, ":")
				if len(parts) != 2 {
					continue
				}
				ws, parseErr := strconv.ParseInt(parts[0], 10, 64)
				if parseErr != nil || ws <= 0 {
					continue
				}
				id, parseErr := strconv.ParseInt(parts[1], 10, 64)
				if parseErr != nil || id <= 0 {
					continue
				}
				h.wake(ws, false)
			}
		}
		h.pid.Store(0)
		if conn != nil {
			closeCtx, stop := context.WithTimeout(context.Background(), time.Second)
			conn.Close(closeCtx)
			stop()
		}
		if h.ctx.Err() != nil {
			return
		}
		slog.Warn("event listener disconnected; reconnecting")
		timer := time.NewTimer(delay)
		select {
		case <-h.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, 5*time.Second)
	}
}
