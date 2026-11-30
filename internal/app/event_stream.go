// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netriun/nexus/internal/events"
	"github.com/netriun/nexus/internal/secure"
)

const eventHeartbeat = 25 * time.Second
const eventAccessInterval = 30 * time.Second
const eventStreamLimit = 5
const eventPermitTTL = 2 * time.Minute

// One Valkey lease per live stream enforces the user limit across API replicas.
// Dead replicas release their slots by expiry; normal disconnects remove them.
const eventPermitScript = `
local t=redis.call('TIME')
local now=t[1]*1000+math.floor(t[2]/1000)
redis.call('ZREMRANGEBYSCORE',KEYS[1],'-inf',now)
if ARGV[1]=='acquire' then
 if redis.call('ZCARD',KEYS[1])>=tonumber(ARGV[4]) then return 0 end
elseif not redis.call('ZSCORE',KEYS[1],ARGV[2]) then return 0 end
redis.call('ZADD',KEYS[1],now+tonumber(ARGV[3]),ARGV[2])
redis.call('PEXPIRE',KEYS[1],ARGV[3])
return 1`

func (a *App) CloseEvents() {
	if a.EventHub != nil {
		a.EventHub.Close()
	}
}

func (a *App) eventsStream(w http.ResponseWriter, r *http.Request) {
	if a.EventHub == nil || a.EventStore == nil {
		problem(w, 503, "Event stream unavailable")
		return
	}
	select {
	case <-a.EventHub.Done():
		problem(w, 503, "Event stream stopping")
		return
	default:
	}
	var after *int64
	if values := r.Header.Values("Last-Event-ID"); len(values) > 0 {
		raw := strings.TrimSpace(values[0])
		id, err := strconv.ParseInt(raw, 10, 64)
		if len(values) != 1 || err != nil || id < 0 || strings.IndexFunc(raw, func(c rune) bool { return c < '0' || c > '9' }) >= 0 {
			problem(w, 400, "Last-Event-ID must be a nonnegative integer")
			return
		}
		after = &id
	}
	user := current(r)
	key := fmt.Sprintf("events:streams:%s:%d:%d", a.InstallationID, user.WorkspaceID, user.ID)
	permit := secure.Token()
	quotaCtx, quotaStop := context.WithTimeout(r.Context(), 5*time.Second)
	admitted, err := a.Redis.Eval(quotaCtx, eventPermitScript, []string{key}, "acquire", permit, eventPermitTTL.Milliseconds(), eventStreamLimit).Int()
	quotaStop()
	if err != nil {
		problem(w, 503, "Event stream admission unavailable")
		return
	}
	if admitted != 1 {
		w.Header().Set("Retry-After", "25")
		problem(w, 429, "Too many open event streams; close another tab or stream")
		return
	}
	defer func() {
		ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		a.Redis.ZRem(ctx, key, permit)
	}()
	wake, unsubscribe := a.EventHub.Subscribe(user.WorkspaceID)
	defer unsubscribe()
	readCtx, readStop := context.WithTimeout(r.Context(), 10*time.Second)
	defer readStop()
	ids, err := a.Policy.AccessibleAccountIDs(readCtx, user, CapabilityAccountView)
	if err != nil {
		problem(w, 503, "Event access unavailable")
		return
	}
	batch, err := a.EventStore.Read(readCtx, user.WorkspaceID, ids, after)
	if err != nil {
		problem(w, 503, "Event history unavailable")
		return
	}
	readStop()
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		problem(w, 503, "Streaming is not supported by this transport")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	cursor := batch.Head
	if after != nil {
		cursor = *after
	}
	// An ID-only block checkpoints a fresh connection without a synthetic data
	// event. EventSource retains it for Last-Event-ID even when no data is present.
	if _, err := fmt.Fprintf(w, "retry: 3000\nid: %d\n: connected\n\n", cursor); err != nil {
		return
	}
	send := func(name string, id int64, data any) error {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", id, name, raw); err != nil {
			return err
		}
		return controller.Flush()
	}
	deliver := func(batch events.Batch, reason string) error {
		if batch.Reset {
			cursor = batch.Head
			return send("reset", cursor, map[string]any{"type": "reset", "id": cursor, "reason": reason})
		}
		for _, event := range batch.Events {
			if err := send(event.Type, event.ID, event); err != nil {
				return err
			}
			cursor = event.ID
		}
		return nil
	}
	if err := controller.Flush(); err != nil {
		return
	}
	if err := deliver(batch, "history_gap"); err != nil {
		return
	}
	heartbeat := time.NewTicker(eventHeartbeat)
	defer heartbeat.Stop()
	access := time.NewTicker(eventAccessInterval)
	defer access.Stop()
	for {
		beat := false
		select {
		case <-r.Context().Done():
			return
		case <-a.EventHub.Done():
			return
		case <-wake:
		case <-access.C:
		case <-heartbeat.C:
			beat = true
		}
		// Recheck session, role and account policy on every wake, reconnect and timer,
		// before reading rows. A stale administrator role must not retain access.
		readCtx, stop := context.WithTimeout(r.Context(), 10*time.Second)
		fresh, authErr := a.authenticatedUser(readCtx, sessionToken(r))
		if authErr != nil || fresh.ID != user.ID || fresh.WorkspaceID != user.WorkspaceID {
			stop()
			return
		}
		nextIDs, readErr := a.Policy.AccessibleAccountIDs(readCtx, fresh, CapabilityAccountView)
		if readErr != nil {
			stop()
			return
		}
		changed := !slices.Equal(ids, nextIDs)
		ids = nextIDs
		position := &cursor
		if changed {
			position = nil
		}
		next, readErr := a.EventStore.Read(readCtx, user.WorkspaceID, ids, position)
		stop()
		if readErr != nil {
			return
		}
		if changed {
			next.Reset = true
		}
		reason := "history_gap"
		if changed {
			reason = "access_changed"
		}
		if err := deliver(next, reason); err != nil {
			return
		}
		if beat {
			renewCtx, renewStop := context.WithTimeout(r.Context(), 5*time.Second)
			retained, renewErr := a.Redis.Eval(renewCtx, eventPermitScript, []string{key}, "renew", permit, eventPermitTTL.Milliseconds(), eventStreamLimit).Int()
			renewStop()
			if renewErr != nil || retained != 1 {
				return
			}
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		}
	}
}
