// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Run through the real authenticated PUT, including proof of credentials,
// catalog events/cascades, and sync generation invalidation.
func testAccountProviderChange(t *testing.T, a *App) {
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := a.DB.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var workspace, foreign, account, other, foreignAccount int64
	if err := a.DB.QueryRow(ctx, `INSERT INTO workspaces(name,slug) VALUES('Provider change','t27-provider') RETURNING id`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	if err := a.DB.QueryRow(ctx, `INSERT INTO workspaces(name,slug) VALUES('Foreign','t27-foreign') RETURNING id`).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	defer a.DB.Exec(context.Background(), `DELETE FROM workspaces WHERE id=ANY($1)`, []int64{workspace, foreign})
	user := User{WorkspaceID: workspace, Role: "admin"}
	if err := a.DB.QueryRow(ctx, `INSERT INTO users(workspace_id,username,email,password_hash,role) VALUES($1,'provider-owner','provider-owner@example.com','unused','admin') RETURNING id,session_version`, workspace).Scan(&user.ID, &user.Version); err != nil {
		t.Fatal(err)
	}
	token, ok := a.establishSession(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), user)
	if !ok {
		t.Fatal("session")
	}
	credentials := Credentials{AccessKey: "fixture-key", SecretKey: "fixture-secret"}
	raw, _ := json.Marshal(credentials)
	for _, scope := range []struct {
		workspace int64
		id        *int64
		name      string
	}{{workspace, &account, "Changing"}, {workspace, &other, "Unchanged"}, {foreign, &foreignAccount, "Foreign"}} {
		if err := a.DB.QueryRow(ctx, `INSERT INTO cloud_accounts(workspace_id,name,provider,credentials,regions) VALUES($1,$2,'aws',$3,ARRAY['us-east-1']) RETURNING id`, scope.workspace, scope.name, a.Vault.Encrypt(string(raw))).Scan(scope.id); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO resources(workspace_id,account_id,provider,service,kind,region,provider_id) SELECT $1,$2,'aws',service,kind,'us-east-1',kind FROM (VALUES ('compute','instance'),('network','network'),('network','subnet')) x(service,kind)`, workspace, account)
	exec(`INSERT INTO resource_relations(from_id,to_id,relation) SELECT source.id,target.id,'in_network' FROM resources source JOIN resources target ON target.workspace_id=$1 AND target.account_id=$2 AND target.kind='network' WHERE source.workspace_id=$1 AND source.account_id=$2 AND source.kind IN ('instance','subnet')`, workspace, account)
	exec(`INSERT INTO resources(workspace_id,account_id,provider,service,kind,region,provider_id) VALUES($1,$2,'alibaba','compute','instance','cn-hangzhou','retained-new-provider'),($1,$3,'aws','compute','instance','us-east-1','other-account'),($4,$5,'aws','compute','instance','us-east-1','foreign-account')`, workspace, account, other, foreign, foreignAccount)
	exec(`INSERT INTO sync_state(account_id,service,region,"interval") VALUES($1,'compute','us-east-1',interval '5 minutes')`, account)
	snapshot := func() string {
		t.Helper()
		var value string
		if err := a.DB.QueryRow(ctx, `SELECT jsonb_build_object('account',(SELECT to_jsonb(a) FROM cloud_accounts a WHERE workspace_id=$1 AND id=$2),'resources',(SELECT jsonb_agg(to_jsonb(r) ORDER BY id) FROM resources r WHERE workspace_id=$1 AND account_id=$2),'relations',(SELECT jsonb_agg(to_jsonb(rr) ORDER BY from_id,to_id) FROM resource_relations rr JOIN resources r ON r.id=rr.from_id WHERE r.workspace_id=$1 AND r.account_id=$2),'events',(SELECT jsonb_agg(to_jsonb(e) ORDER BY id) FROM resource_events e WHERE workspace_id=$1 AND account_id=$2),'sync',(SELECT jsonb_agg(to_jsonb(st) ORDER BY id) FROM sync_state st WHERE account_id=$2))::text`, workspace, account).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	// Fail the account UPDATE after the catalog deletion, proving that both the
	// deletion and its trigger-generated events roll back with the configuration.
	exec(`CREATE FUNCTION t27_reject_provider_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.name='T27 blocked' THEN RAISE EXCEPTION 'test rollback'; END IF; RETURN NEW; END $$;
 CREATE TRIGGER t27_reject_provider_update BEFORE UPDATE ON cloud_accounts FOR EACH ROW EXECUTE FUNCTION t27_reject_provider_update()`)
	defer a.DB.Exec(context.Background(), `DROP TRIGGER t27_reject_provider_update ON cloud_accounts; DROP FUNCTION t27_reject_provider_update()`)
	put := func(name string, want int) {
		t.Helper()
		if err := a.Redis.Set(ctx, connectionProofKey(user, "alibaba", account, credentials), "1", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"name": name, "provider": "alibaba", "regions": []string{"cn-hangzhou"}, "credentials": credentials})
		req := httptest.NewRequest("PUT", fmt.Sprintf("/api/v1/accounts/%d", account), strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		a.Handler().ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("PUT: %d %s", response.Code, response.Body.String())
		}
	}
	before := snapshot()
	put("T27 blocked", 409)
	if after := snapshot(); after != before {
		t.Fatal("failed provider change modified catalog, relations, events, sync state or account")
	}
	put("Changed", 200)
	var valid bool
	if err := a.DB.QueryRow(ctx, `SELECT
 (SELECT provider='alibaba' FROM cloud_accounts WHERE workspace_id=$1 AND id=$2)
 AND NOT EXISTS(SELECT 1 FROM resources WHERE workspace_id=$1 AND account_id=$2 AND provider='aws')
 AND (SELECT count(*)=1 FROM resources WHERE workspace_id=$1 AND account_id=$2 AND provider='alibaba')
 AND (SELECT count(*)=1 FROM resources WHERE workspace_id=$1 AND account_id=$3)
 AND (SELECT count(*)=1 FROM resources WHERE workspace_id=$4 AND account_id=$5)
 AND NOT EXISTS(SELECT 1 FROM resource_relations rr JOIN resources r ON r.id=rr.from_id WHERE r.workspace_id=$1 AND r.account_id=$2)
 AND (SELECT count(*)=3 FROM resource_events WHERE workspace_id=$1 AND account_id=$2 AND type='resource.deleted')
 AND NOT EXISTS(SELECT 1 FROM sync_state WHERE account_id=$2 AND region='us-east-1')
 AND EXISTS(SELECT 1 FROM sync_state WHERE account_id=$2 AND service='network' AND region='cn-hangzhou')`, workspace, account, other, foreign, foreignAccount).Scan(&valid); err != nil || !valid {
		t.Fatalf("provider change did not atomically clean its scope: valid=%v err=%v", valid, err)
	}
}
