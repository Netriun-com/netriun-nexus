// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/netriun/nexus/internal/events"
	"github.com/netriun/nexus/internal/eventstest"
	"github.com/netriun/nexus/internal/secure"
)

func testEventsStream(t *testing.T, a *App) {
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.DB.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var ws, foreign int64
	if err := a.DB.QueryRow(ctx, `INSERT INTO workspaces(name,slug) VALUES('Events','t25-events') RETURNING id`).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.QueryRow(ctx, `INSERT INTO workspaces(name,slug) VALUES('Foreign events','t25-foreign') RETURNING id`).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	defer a.DB.Exec(context.Background(), `DELETE FROM workspaces WHERE id=ANY($1)`, []int64{ws, foreign})
	user := User{WorkspaceID: ws, Role: "user"}
	if err := a.DB.QueryRow(ctx, `INSERT INTO users(workspace_id,username,email,password_hash,role) VALUES($1,'event-viewer','event-viewer@example.com','unused','user') RETURNING id,session_version`, ws).Scan(&user.ID, &user.Version); err != nil {
		t.Fatal(err)
	}
	token, ok := a.establishSession(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), user)
	if !ok {
		t.Fatal("session")
	}
	accounts := []int64{}
	for i, workspace := range []int64{ws, ws, ws, foreign} {
		var id int64
		if err := a.DB.QueryRow(ctx, `INSERT INTO cloud_accounts(workspace_id,name,provider,credentials) VALUES($1,$2,'aws','unused') RETURNING id`, workspace, fmt.Sprintf("events-%d", i)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		accounts = append(accounts, id)
	}
	exec(`INSERT INTO access_roles(workspace_id,key,name,permissions) VALUES($1,'event-viewer','Event viewer',ARRAY['account.view'])`, ws)
	grant := func(account int64) {
		exec(`INSERT INTO account_access_assignments(workspace_id,principal_type,user_id,cloud_account_id,role_id) SELECT $1,'user',$2,$3,id FROM access_roles WHERE workspace_id=$1 AND key='event-viewer'`, ws, user.ID, account)
	}
	grant(accounts[0])
	grant(accounts[1])
	event := func(workspace, account int64, age string) int64 {
		t.Helper()
		var id int64
		if err := a.DB.QueryRow(ctx, `INSERT INTO resource_events(workspace_id,account_id,type,service,region,resource_id,version,created_at) VALUES($1,$2,'resource.updated','compute','us-east-1',123,7,clock_timestamp()-$3::interval) RETURNING id`, workspace, account, age).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	anchor := event(ws, accounts[0], "0 seconds")
	event(ws, accounts[1], "0 seconds")
	server := httptest.NewServer(a.Handler())
	defer server.Close()
	open := func(last string) *eventstest.Stream {
		t.Helper()
		s := eventstest.Open(t, server.Client(), server.URL+"/api/v1/events", token, last)
		if s.Response.StatusCode != 200 {
			body, _ := io.ReadAll(s.Response.Body)
			t.Fatalf("open: %d %s", s.Response.StatusCode, body)
		}
		if f := s.Next(t, 5*time.Second); f.Comment != "connected" {
			t.Fatalf("initial frame: %+v", f)
		}
		return s
	}
	checkEvent := func(s *eventstest.Stream, id int64) {
		t.Helper()
		f := s.Next(t, 5*time.Second)
		var e events.Event
		if f.ID != strconv.FormatInt(id, 10) || f.Type != "resource.updated" || json.Unmarshal([]byte(f.Data), &e) != nil || e.WorkspaceID != ws || e.AccountID != accounts[0] {
			t.Fatalf("wrong/unauthorized frame: %+v", f)
		}
	}
	t.Run("cookie_auth_and_cursor_validation", func(t *testing.T) {
		for _, tc := range []struct {
			last string
			want int
		}{{"not-an-id", 400}, {"-1", 400}, {"9223372036854775808", 400}} {
			s := eventstest.Open(t, server.Client(), server.URL+"/api/v1/events", token, tc.last)
			if s.Response.StatusCode != tc.want {
				t.Fatalf("cursor %q: %d", tc.last, s.Response.StatusCode)
			}
			s.Close()
		}
		response, err := server.Client().Get(server.URL + "/api/v1/events")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != 401 {
			t.Fatal("anonymous stream accepted")
		}
	})
	t.Run("isolation_notify_is_only_a_wakeup", func(t *testing.T) {
		s := open("")
		defer s.Close()
		event(foreign, accounts[3], "0 seconds")
		event(ws, accounts[2], "0 seconds")
		exec(`SELECT pg_notify('nexus_events',$1)`, fmt.Sprintf("%d:9223372036854775807", ws))
		id := event(ws, accounts[0], "0 seconds")
		checkEvent(s, id)
	})
	t.Run("replay_and_hidden_backlog", func(t *testing.T) {
		start := event(ws, accounts[0], "0 seconds")
		exec(`INSERT INTO resource_events(workspace_id,account_id,type,service,region,resource_id,version) SELECT $1,$2,'resource.updated','compute','us-east-1',123,7 FROM generate_series(1,1001)`, ws, accounts[2])
		id := event(ws, accounts[0], "0 seconds")
		s := open(strconv.FormatInt(start, 10))
		defer s.Close()
		checkEvent(s, id)
	})
	t.Run("relation_updates_repeat_version", func(t *testing.T) {
		var source, target int64
		for i, out := range []*int64{&source, &target} {
			if err := a.DB.QueryRow(ctx, `INSERT INTO resources(workspace_id,account_id,provider,service,kind,region,provider_id) VALUES($1,$2,'aws','compute','instance','us-east-1',$3) RETURNING id`, ws, accounts[0], fmt.Sprintf("relation-%d", i)).Scan(out); err != nil {
				t.Fatal(err)
			}
		}
		s := open("")
		defer s.Close()
		exec(`INSERT INTO resource_relations(from_id,to_id,relation) VALUES($1,$2,'in_subnet')`, source, target)
		first := s.Next(t, 5*time.Second)
		exec(`DELETE FROM resource_relations WHERE from_id=$1 AND to_id=$2`, source, target)
		second := s.Next(t, 5*time.Second)
		for _, f := range []eventstest.Frame{first, second} {
			var e events.Event
			if json.Unmarshal([]byte(f.Data), &e) != nil || e.ResourceID == nil || *e.ResourceID != source || e.Version == nil || *e.Version != 1 || f.Type != "resource.updated" {
				t.Fatalf("relation event lost: %+v", f)
			}
		}
		if first.ID == second.ID {
			t.Fatal("relation events shared an ID")
		}
	})
	t.Run("reset_large_gap_then_continue", func(t *testing.T) {
		start := event(ws, accounts[0], "0 seconds")
		exec(`INSERT INTO resource_events(workspace_id,account_id,type,service,region,resource_id,version) SELECT $1,$2,'resource.updated','compute','us-east-1',123,7 FROM generate_series(1,1001)`, ws, accounts[0])
		s := open(strconv.FormatInt(start, 10))
		defer s.Close()
		reset := s.Next(t, 5*time.Second)
		if reset.Type != "reset" {
			t.Fatalf("missing reset: %+v", reset)
		}
		id := event(ws, accounts[0], "0 seconds")
		checkEvent(s, id)
	})
	t.Run("reset_old_deleted_and_empty_history", func(t *testing.T) {
		old := event(ws, accounts[0], "48 hours")
		event(ws, accounts[0], "0 seconds")
		s := open(strconv.FormatInt(old, 10))
		if f := s.Next(t, 5*time.Second); f.Type != "reset" {
			t.Fatalf("expired cursor: %+v", f)
		}
		s.Close()
		exec(`DELETE FROM resource_events WHERE workspace_id=$1 AND account_id=ANY($2)`, ws, accounts[:2])
		s = open(strconv.FormatInt(anchor, 10))
		defer s.Close()
		if f := s.Next(t, 5*time.Second); f.Type != "reset" || f.ID != "0" {
			t.Fatalf("empty-history reset: %+v", f)
		}
		id := event(ws, accounts[0], "0 seconds")
		checkEvent(s, id)
	})
	t.Run("revoked_account", func(t *testing.T) {
		s := open("")
		defer s.Close()
		exec(`DELETE FROM account_access_assignments WHERE workspace_id=$1 AND user_id=$2 AND cloud_account_id=$3`, ws, user.ID, accounts[0])
		event(ws, accounts[0], "0 seconds")
		reset := s.Next(t, 5*time.Second)
		if reset.Type != "reset" || !strings.Contains(reset.Data, "access_changed") {
			t.Fatalf("revocation did not reset: %+v", reset)
		}
		id := event(ws, accounts[1], "0 seconds")
		f := s.Next(t, 5*time.Second)
		if f.ID != strconv.FormatInt(id, 10) {
			t.Fatalf("revoked account leaked: %+v", f)
		}
		grant(accounts[0])
	})
	t.Run("administrator_demotion", func(t *testing.T) {
		exec(`UPDATE users SET role='admin' WHERE workspace_id=$1 AND id=$2`, ws, user.ID)
		s := open("")
		defer s.Close()
		exec(`UPDATE users SET role='user' WHERE workspace_id=$1 AND id=$2`, ws, user.ID)
		event(ws, accounts[2], "0 seconds")
		if f := s.Next(t, 5*time.Second); f.Type != "reset" || !strings.Contains(f.Data, "access_changed") {
			t.Fatalf("stale administrator access: %+v", f)
		}
		id := event(ws, accounts[0], "0 seconds")
		checkEvent(s, id)
	})
	t.Run("one_listener_and_five_streams", func(t *testing.T) {
		deadline := time.Now().Add(5 * time.Second)
		for a.Redis.ZCard(ctx, fmt.Sprintf("events:streams:%s:%d:%d", a.InstallationID, ws, user.ID)).Val() != 0 {
			if time.Now().After(deadline) {
				t.Fatal("previous streams did not release quota")
			}
			time.Sleep(10 * time.Millisecond)
		}

		list := []*eventstest.Stream{}
		defer func() {
			for _, s := range list {
				s.Close()
			}
		}()
		for range 5 {
			list = append(list, open(""))
		}
		extra := eventstest.Open(t, server.Client(), server.URL+"/api/v1/events", token, "")
		defer extra.Close()
		if extra.Response.StatusCode != 429 {
			t.Fatalf("quota: %d", extra.Response.StatusCode)
		}
		pid := a.EventHub.BackendPID()
		if pid == 0 {
			t.Fatal("no listener")
		}
		var count int
		if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1`, "nexus-events-listener:"+a.DB.Config().ConnConfig.RuntimeParams["search_path"]).Scan(&count); err != nil || count != 1 {
			t.Fatalf("listener count=%d err=%v", count, err)
		}
		list[0].Close()
		deadline = time.Now().Add(5 * time.Second)
		for a.Redis.ZCard(ctx, fmt.Sprintf("events:streams:%s:%d:%d", a.InstallationID, ws, user.ID)).Val() != 4 {
			if time.Now().After(deadline) {
				t.Fatal("disconnect retained quota")
			}
			time.Sleep(10 * time.Millisecond)
		}
		reopened := open("")
		defer reopened.Close()
	})
	t.Run("killed_listener_recovers_durable_event", func(t *testing.T) {
		s := open("")
		defer s.Close()
		pid := a.EventHub.BackendPID()
		if pid == 0 {
			t.Fatal("no listener")
		}
		exec(`SELECT pg_terminate_backend($1)`, pid)
		id := event(ws, accounts[0], "0 seconds")
		checkEvent(s, id)
		deadline := time.Now().Add(5 * time.Second)
		for a.EventHub.BackendPID() == 0 || a.EventHub.BackendPID() == pid {
			if time.Now().After(deadline) {
				t.Fatal("listener did not reconnect")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	t.Run("periodic_access_heartbeat_and_write_deadline", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.Handle("/", a.Handler())
		mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
			fmt.Fprint(w, "late")
		})
		short := httptest.NewUnstartedServer(mux)
		short.Config.WriteTimeout = 100 * time.Millisecond
		short.Start()
		defer short.Close()
		s := eventstest.Open(t, short.Client(), short.URL+"/api/v1/events", token, "")
		defer s.Close()
		s.Next(t, 5*time.Second)
		exec(`DELETE FROM account_access_assignments WHERE workspace_id=$1 AND user_id=$2`, ws, user.ID)
		start := time.Now()
		reset := s.Next(t, 35*time.Second)
		if reset.Type != "reset" || !strings.Contains(reset.Data, "access_changed") {
			t.Fatalf("periodic revocation: %+v", reset)
		}
		beat := s.Next(t, 5*time.Second)
		if beat.Comment != "heartbeat" || time.Since(start) < 20*time.Second {
			t.Fatalf("default heartbeat/deadline: %+v elapsed=%s", beat, time.Since(start))
		}
		response, err := short.Client().Get(short.URL + "/slow")
		if err == nil {
			_, err = io.ReadAll(response.Body)
			response.Body.Close()
		}
		if err == nil {
			t.Fatal("nonstream write deadline was cleared")
		}
		grant(accounts[0])
		grant(accounts[1])
	})
	t.Run("session_revocation_closes_stream", func(t *testing.T) {
		s := open("")
		defer s.Close()
		exec(`SELECT pg_notify('nexus_events',$1)`, fmt.Sprintf("%d:1", ws))
		if err := a.Redis.Del(ctx, "session:"+secure.Digest(token)).Err(); err != nil {
			t.Fatal(err)
		}
		event(ws, accounts[0], "0 seconds")
		select {
		case <-s.Done:
		case <-time.After(5 * time.Second):
			t.Fatal("revoked session stayed open")
		}
	})
}
