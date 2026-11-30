// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/netriun/nexus/internal/events"
	"github.com/netriun/nexus/internal/eventstest"
)

// Use the same real child-process harness as the role/recovery tests. Both web
// replicas have their own App/hub and share only PostgreSQL and Valkey.
func TestTwoServeProcessesReceiveEvents(t *testing.T) {
	db, _, dsn := database(t)
	first := startProcess(t, dsn, "serve", "1s")
	second := startProcess(t, dsn, "serve", "1s")
	defer second.stop(t, syscall.SIGTERM)
	client := &http.Client{}
	response, err := client.Post("http://"+first.address+"/api/v1/auth/login", "application/json", strings.NewReader(`{"email":"admin@example.com","password":"Testing-password1!"}`))
	if err != nil {
		t.Fatal(err)
	}
	var login struct {
		Token string `json:"token"`
	}
	err = json.NewDecoder(response.Body).Decode(&login)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || login.Token == "" {
		t.Fatalf("login status=%d err=%v", response.StatusCode, err)
	}
	var workspace, account int64
	if err := db.QueryRow(t.Context(), `SELECT workspace_id FROM users WHERE username='testadmin'`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(t.Context(), `INSERT INTO cloud_accounts(workspace_id,name,provider,credentials) VALUES($1,'Stream process account','aws','unused') RETURNING id`, workspace).Scan(&account); err != nil {
		t.Fatal(err)
	}
	open := func(p *process) *eventstest.Stream {
		t.Helper()
		s := eventstest.Open(t, client, "http://"+p.address+"/api/v1/events", login.Token, "")
		if s.Response.StatusCode != 200 {
			body, _ := io.ReadAll(s.Response.Body)
			t.Fatalf("stream: %d %s", s.Response.StatusCode, body)
		}
		if f := s.Next(t, 5*time.Second); f.Comment != "connected" {
			t.Fatalf("initial frame: %+v", f)
		}
		return s
	}
	one, two := open(first), open(second)
	defer one.Close()
	defer two.Close()
	configURL, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	label := "nexus-events-listener:" + configURL.Query().Get("search_path")
	var listenerCount int
	eventually(t, func() bool {
		if err := db.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1`, label).Scan(&listenerCount); err != nil {
			t.Fatal(err)
		}
		return listenerCount == 2
	})
	var resource, id int64
	if err := db.QueryRow(t.Context(), `INSERT INTO resources(workspace_id,account_id,provider,service,kind,region,provider_id) VALUES($1,$2,'aws','compute','instance','us-east-1','one-commit') RETURNING id`, workspace, account).Scan(&resource); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(t.Context(), `SELECT id FROM resource_events WHERE workspace_id=$1 AND account_id=$2 AND resource_id=$3`, workspace, account, resource).Scan(&id); err != nil {
		t.Fatal(err)
	}
	check := func(s *eventstest.Stream, wantID int64, wantType string) {
		t.Helper()
		f := s.Next(t, 5*time.Second)
		var e events.Event
		if f.ID != strconv.FormatInt(wantID, 10) || f.Type != wantType || json.Unmarshal([]byte(f.Data), &e) != nil || e.WorkspaceID != workspace || e.AccountID != account || e.ResourceID == nil || *e.ResourceID != resource {
			t.Fatalf("replica missed/changed event: %+v", f)
		}
	}
	check(one, id, "resource.created")
	check(two, id, "resource.created")
	var count int
	if err := db.QueryRow(t.Context(), `SELECT count(*) FROM resource_events WHERE workspace_id=$1 AND account_id=$2 AND resource_id=$3`, workspace, account, resource).Scan(&count); err != nil || count != 1 {
		t.Fatalf("event committed %d times: %v", count, err)
	}
	// The five-stream quota is shared, not five additional slots on each replica.
	extras := []*eventstest.Stream{open(first), open(first), open(second)}
	defer func() {
		for _, s := range extras {
			s.Close()
		}
	}()
	excess := eventstest.Open(t, client, "http://"+second.address+"/api/v1/events", login.Token, "")
	defer excess.Close()
	if excess.Response.StatusCode != 429 {
		t.Fatalf("cross-replica quota: %d", excess.Response.StatusCode)
	}
	// A worker in the same install neither subscribes nor exposes the stream.
	worker := startProcess(t, dsn, "worker", "1s")
	defer worker.stop(t, syscall.SIGTERM)
	if code := status(worker.address, "/api/v1/events"); code != 404 {
		t.Fatalf("worker served events: %d", code)
	}
	if err := db.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1`, label).Scan(&count); err != nil || count != 2 {
		t.Fatalf("worker/listener count: %d %v", count, err)
	}
	// Kill one replica's dedicated listener. Both existing streams must catch the
	// committed update without waiting for the 25-second heartbeat fallback.
	var oldPID uint32
	if err := db.QueryRow(t.Context(), `SELECT min(pid) FROM pg_stat_activity WHERE application_name=$1`, label).Scan(&oldPID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(t.Context(), `SELECT pg_terminate_backend($1)`, oldPID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(t.Context(), `UPDATE resources SET name='changed',version=version+1 WHERE workspace_id=$1 AND account_id=$2 AND id=$3`, workspace, account, resource); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(t.Context(), `SELECT max(id) FROM resource_events WHERE workspace_id=$1 AND account_id=$2 AND resource_id=$3`, workspace, account, resource).Scan(&id); err != nil {
		t.Fatal(err)
	}
	check(one, id, "resource.updated")
	check(two, id, "resource.updated")
	eventually(t, func() bool {
		if err := db.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE application_name=$1 AND pid<>$2`, label, oldPID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count == 2
	})
	// Shutdown must cancel SSE handlers before HTTP graceful drain, rather than
	// waiting for the normal 15-second server deadline with streams held open.
	first.stop(t, syscall.SIGTERM)
	if _, err := db.Exec(t.Context(), `UPDATE resources SET name='still-live',version=version+1 WHERE workspace_id=$1 AND account_id=$2 AND id=$3`, workspace, account, resource); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(t.Context(), `SELECT max(id) FROM resource_events WHERE workspace_id=$1 AND account_id=$2 AND resource_id=$3`, workspace, account, resource).Scan(&id); err != nil {
		t.Fatal(err)
	}
	check(two, id, "resource.updated")
	t.Log(fmt.Sprintf("one committed event reached both serve processes; listeners recovered and quota/shutdown stayed scoped"))
}
