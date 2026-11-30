// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netriun/nexus/internal/cloud"
	"github.com/netriun/nexus/internal/jobs"
	"github.com/netriun/nexus/internal/providers"
	syncer "github.com/netriun/nexus/internal/sync"
	"github.com/netriun/nexus/internal/worker"
)

type fakeMailer struct {
	lastURL string
}

func (m *fakeMailer) SendVerification(_, _, verifyURL string) error {
	m.lastURL = verifyURL
	return nil
}

// Only enable against an isolated test database. This test truncates application tables.
func TestIntegration(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	redisURL := os.Getenv("TEST_REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Skip("set TEST_DATABASE_URL and TEST_REDIS_URL for integration tests")
	}
	if !strings.Contains(dsn, "ccmp_test") {
		t.Fatal("test database must be named ccmp_test")
	}
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("REDIS_URL", redisURL)
	t.Setenv("ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("ADMIN_USERNAME", "testadmin")
	t.Setenv("ADMIN_EMAIL", "testadmin@example.com")
	t.Setenv("ADMIN_PASSWORD", "Test-admin-password1!")
	t.Setenv("SMTP_HOST", "smtp.example.com")
	t.Setenv("SMTP_PORT", "587")
	t.Setenv("SMTP_USERNAME", "sender@example.com")
	t.Setenv("SMTP_PASSWORD", "smtp-password")
	t.Setenv("SMTP_FROM_ADDRESS", "sender@example.com")
	t.Setenv("SMTP_FROM_NAME", "Netriun Nexus")
	t.Setenv("COOKIE_SECURE", "false")
	t.Setenv("DEPLOYMENT_MODE", "self_hosted")
	t.Setenv("APP_ORIGIN", "http://localhost:8080")
	ctx := context.Background()
	a, err := New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mailer := &fakeMailer{}
	a.Mailer = mailer
	t.Cleanup(a.Close)
	if !strings.HasPrefix(a.InstallationID, "ins_") {
		t.Fatalf("stable installation ID was not created: %q", a.InstallationID)
	}
	firstInstallationID := a.InstallationID
	if repeated, repeatErr := a.ensureInstallationID(ctx); repeatErr != nil || repeated != firstInstallationID {
		t.Fatalf("installation ID changed across initialization: first=%q repeated=%q err=%v", firstInstallationID, repeated, repeatErr)
	}
	var snapshotTable, legacyInterval bool
	if err = a.DB.QueryRow(ctx, "SELECT to_regclass('service_snapshots') IS NOT NULL").Scan(&snapshotTable); err != nil || !snapshotTable {
		t.Fatal("live inventory snapshot migration was not applied")
	}
	if err = a.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='settings' AND table_schema=current_schema() AND column_name='collector_interval_minutes')").Scan(&legacyInterval); err != nil || legacyInterval {
		t.Fatal("legacy collection interval was not removed")
	}
	if _, err = a.DB.Exec(ctx, "TRUNCATE workspaces RESTART IDENTITY CASCADE"); err != nil {
		t.Fatal(err)
	}
	if err = a.Redis.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	if err = a.bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	var workspaceID int64
	if err = a.DB.QueryRow(ctx, "SELECT workspace_id FROM users WHERE username='testadmin'").Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	rejectLegacyInventoryWrites(t, a)
	h := a.Handler()
	request := func(method, path, token string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		var b bytes.Buffer
		if body != nil {
			json.NewEncoder(&b).Encode(body)
		}
		r := httptest.NewRequest(method, path, &b)
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Header().Get("X-Request-ID") == "" {
			t.Fatal("missing response request ID")
		}
		if w.Code != status {
			t.Fatalf("%s %s: expected %d got %d: %s", method, path, status, w.Code, w.Body.String())
		}
		return w
	}
	login := func(email, password string) string {
		t.Helper()
		w := request("POST", "/api/v1/auth/login", "", map[string]string{"email": email, "password": password}, 200)
		var out struct {
			Token string `json:"token"`
		}
		json.Unmarshal(w.Body.Bytes(), &out)
		if out.Token == "" {
			t.Fatal("missing token")
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
			t.Fatal("unsafe session cookie")
		}
		return out.Token
	}
	verifyLatest := func() {
		t.Helper()
		parsed, parseErr := url.Parse(mailer.lastURL)
		if parseErr != nil || parsed.Query().Get("token") == "" {
			t.Fatalf("missing verification URL: %q err=%v", mailer.lastURL, parseErr)
		}
		request("GET", "/verify-email?token="+url.QueryEscape(parsed.Query().Get("token")), "", nil, http.StatusSeeOther)
	}
	idFrom := func(w *httptest.ResponseRecorder) int64 {
		t.Helper()
		var v struct {
			ID int64 `json:"id"`
		}
		if err = json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	request("GET", "/api/v1/instances", "", nil, 401)
	request("GET", "/api/v1/entitlements", "", nil, 401)
	request("GET", "/api/v1/installation", "", nil, 401)
	request("POST", "/api/v1/accounts/test", "", map[string]string{"provider": "aws"}, 401)
	request("POST", "/api/v1/auth/login", "", map[string]string{"email": "testadmin@example.com", "password": "wrong"}, 401)
	adminToken := login("testadmin@example.com", "Test-admin-password1!")
	installation := request("GET", "/api/v1/installation", adminToken, nil, 200)
	var installationFields map[string]string
	if err := json.Unmarshal(installation.Body.Bytes(), &installationFields); err != nil {
		t.Fatal(err)
	}
	if len(installationFields) != 4 || installationFields["installation_id"] != firstInstallationID || installationFields["deployment_mode"] != "self_hosted" || installationFields["edition"] != "community" || installationFields["license_status"] != "community" {
		t.Fatalf("unexpected installation status: %s", installation.Body.String())
	}
	proveConnection := func(email, provider string, credentials Credentials) {
		t.Helper()
		var u User
		if err = a.DB.QueryRow(ctx, "SELECT id,workspace_id FROM users WHERE email=$1", email).Scan(&u.ID, &u.WorkspaceID); err != nil {
			t.Fatal(err)
		}
		if message := validateCredentials(provider, &credentials); message != "" {
			t.Fatal(message)
		}
		if err = a.Redis.Set(ctx, connectionProofKey(u, provider, 0, credentials), "1", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	}
	request("POST", "/api/v1/accounts/test", adminToken, map[string]any{"provider": "azure", "credentials": map[string]string{"tenant_id": "invalid"}}, 400)
	request("POST", "/api/v1/accounts", adminToken, map[string]any{"name": "Untested", "provider": "aws", "credentials": map[string]string{"access_key_id": "untested-key", "secret_access_key": "untested-secret"}}, http.StatusConflict)
	group1 := idFrom(request("POST", "/api/v1/groups", adminToken, map[string]any{"name": "Team A", "view_dashboard": true, "manage_cloud_accounts": true, "manage_group_members": true}, 200))
	group2 := idFrom(request("POST", "/api/v1/groups", adminToken, map[string]any{"name": "Team B", "view_dashboard": true}, 200))
	uid := idFrom(request("POST", "/api/v1/users", adminToken, map[string]string{"username": "viewer", "email": "viewer@example.com", "password": "Viewer-password1!", "role": "user"}, 200))
	verifyLatest()
	request("PUT", fmt.Sprintf("/api/v1/groups/%d/members/%d", group1, uid), adminToken, map[string]string{"role": "viewer"}, 200)
	acct := func(name string, gid int64) int64 {
		proveConnection("testadmin@example.com", "aws", Credentials{AccessKey: "test-key", SecretKey: "secret-must-not-leak"})
		return idFrom(request("POST", "/api/v1/accounts", adminToken, map[string]any{"name": name, "owner": "Platform", "group_id": gid, "regions": []string{"us-east-1"}, "credentials": map[string]string{"access_key_id": "test-key", "secret_access_key": "secret-must-not-leak"}}, 200))
	}
	account1, account2 := acct("Account A", group1), acct("Account B", group2)
	proveConnection("testadmin@example.com", "alibaba", Credentials{AccessKey: "LTAI-test", SecretKey: "alibaba-secret"})
	alibabaAccount := idFrom(request("POST", "/api/v1/accounts", adminToken, map[string]any{"name": "Alibaba Production", "provider": "alibaba", "owner": "Platform", "group_id": group2, "regions": []string{"cn-hangzhou", "ap-southeast-1"}, "credentials": map[string]string{"access_key_id": "LTAI-test", "secret_access_key": "alibaba-secret"}}, 200))
	var syncRows int
	if err = a.DB.QueryRow(ctx, "SELECT count(*) FROM sync_state WHERE account_id=$1", alibabaAccount).Scan(&syncRows); err != nil || syncRows != 11 {
		t.Fatalf("account save did not reconcile sync scopes: rows=%d err=%v", syncRows, err)
	}
	var networkRows int
	if err = a.DB.QueryRow(ctx, "SELECT count(*) FROM sync_state WHERE account_id=$1 AND service='network'", alibabaAccount).Scan(&networkRows); err != nil || networkRows != 2 {
		t.Fatalf("network scope rows=%d err=%v", networkRows, err)
	}
	var alibabaProvider, alibabaCipher string
	if err = a.DB.QueryRow(ctx, "SELECT provider,credentials FROM cloud_accounts WHERE id=$1", alibabaAccount).Scan(&alibabaProvider, &alibabaCipher); err != nil || alibabaProvider != "alibaba" || strings.Contains(alibabaCipher, "alibaba-secret") {
		t.Fatalf("Alibaba connection was not stored safely: provider=%q err=%v", alibabaProvider, err)
	}
	request("POST", "/api/v1/accounts", adminToken, map[string]any{"name": "Invalid Alibaba", "provider": "alibaba", "regions": []string{"not a region"}, "credentials": map[string]string{"access_key_id": "key", "secret_access_key": "secret"}}, 400)
	cloudUUID := "11111111-1111-4111-8111-111111111111"
	proveConnection("testadmin@example.com", "azure", Credentials{TenantID: cloudUUID, ClientID: cloudUUID, ClientSecret: "azure-secret", SubscriptionID: cloudUUID})
	azureAccount := idFrom(request("POST", "/api/v1/accounts", adminToken, map[string]any{"name": "Azure Production", "provider": "azure", "owner": "Platform", "group_id": group2, "regions": []string{"eastus"}, "credentials": map[string]string{"tenant_id": cloudUUID, "client_id": cloudUUID, "client_secret": "azure-secret", "subscription_id": cloudUUID}}, 200))
	gcpKey := validGCPServiceAccountJSON(t)
	proveConnection("testadmin@example.com", "gcp", Credentials{ProjectID: "example-project", ServiceAccountJSON: gcpKey})
	gcpAccount := idFrom(request("POST", "/api/v1/accounts", adminToken, map[string]any{"name": "GCP Production", "provider": "gcp", "owner": "Platform", "group_id": group2, "regions": []string{"europe-west1"}, "credentials": map[string]string{"project_id": "example-project", "service_account_json": gcpKey}}, 200))
	proveConnection("testadmin@example.com", "aws", Credentials{AccessKey: "limit-key", SecretKey: "limit-secret"})
	request("POST", "/api/v1/accounts", adminToken, map[string]any{"name": "Over Community Limit", "provider": "aws", "regions": []string{"us-east-1"}, "credentials": map[string]string{"access_key_id": "limit-key", "secret_access_key": "limit-secret"}}, http.StatusPaymentRequired)
	for _, providerAccount := range []struct {
		id       int64
		provider string
		secret   string
	}{{azureAccount, "azure", "azure-secret"}, {gcpAccount, "gcp", "PRIVATE KEY"}} {
		var provider, encrypted string
		if err = a.DB.QueryRow(ctx, "SELECT provider,credentials FROM cloud_accounts WHERE id=$1", providerAccount.id).Scan(&provider, &encrypted); err != nil || provider != providerAccount.provider || strings.Contains(encrypted, providerAccount.secret) {
			t.Fatalf("%s connection was not stored safely: provider=%q err=%v", providerAccount.provider, provider, err)
		}
		request("DELETE", fmt.Sprintf("/api/v1/accounts/%d", providerAccount.id), adminToken, nil, 200)
	}
	invalidSignup := request("POST", "/api/v1/auth/signup", "", map[string]string{"workspace": "X", "username": "second-owner", "email": "second-owner@example.com", "password": "Second-owner-password1!"}, http.StatusBadRequest)
	if !strings.Contains(invalidSignup.Body.String(), `"field":"workspace"`) {
		t.Fatalf("sign-up validation is not field-specific: %s", invalidSignup.Body.String())
	}
	request("POST", "/api/v1/auth/signup", "", map[string]string{"workspace": "Independent Lab", "username": "second-owner", "email": "second-owner@example.com", "password": "Second-owner-password1!"}, http.StatusAccepted)
	request("POST", "/api/v1/auth/login", "", map[string]string{"email": "second-owner@example.com", "password": "Second-owner-password1!"}, 403)
	verifyLatest()
	secondOwner := login("second-owner@example.com", "Second-owner-password1!")
	// PostgreSQL and the browser constrain names by characters, not UTF-8 bytes.
	request("POST", "/api/v1/auth/signup", "", map[string]string{"workspace": strings.Repeat("ابر", 20), "username": "unicode-owner", "email": "unicode-owner@example.com", "password": "Unicode-owner-password1!"}, http.StatusAccepted)
	secondGroup := idFrom(request("POST", "/api/v1/groups", secondOwner, map[string]any{"name": "Team A", "view_dashboard": true}, 200))
	proveConnection("second-owner@example.com", "aws", Credentials{AccessKey: "tenant-two", SecretKey: "isolated-secret"})
	secondAccount := idFrom(request("POST", "/api/v1/accounts", secondOwner, map[string]any{"name": "Account A", "provider": "aws", "group_id": secondGroup, "regions": []string{"us-east-1"}, "credentials": map[string]string{"access_key_id": "tenant-two", "secret_access_key": "isolated-secret"}}, 200))
	var i1, i2 int64
	for _, p := range []struct {
		account int64
		id      *int64
	}{{account1, &i1}, {account2, &i2}} {
		if err = a.DB.QueryRow(ctx, "INSERT INTO resources(workspace_id,account_id,provider,service,kind,provider_id,region,state,summary) SELECT workspace_id,id,provider,'compute','instance',$2,'us-east-1','running',jsonb_build_object('instance_type','t3.micro') FROM cloud_accounts WHERE id=$1 RETURNING id", p.account, fmt.Sprint("i-", p.account)).Scan(p.id); err != nil {
			t.Fatal(err)
		}
	}
	batchItems := []providers.Resource{
		{WorkspaceID: workspaceID, AccountID: account1, Provider: "aws", Service: "compute", Kind: "instance", ProviderID: fmt.Sprint("i-", account1), Name: "Batch updated", Region: "us-east-1", State: "running", Summary: map[string]any{"instance_type": "t3.micro"}, Details: map[string]any{"batch": true}},
		{WorkspaceID: workspaceID, AccountID: account1, Provider: "aws", Service: "compute", Kind: "instance", ProviderID: "i-batch-second", Name: "Batch second", Region: "us-east-1", State: "stopped", Summary: map[string]any{"instance_type": "t3.nano"}, Details: map[string]any{"batch": true}},
	}
	if _, err = a.Sync.RefreshCompute(ctx, workspaceID, []int64{account1}, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	batchJob, err := a.Sync.Queue.Claim(ctx, "batch-test", time.Minute, syncer.JobKind)
	if err != nil || batchJob == nil {
		t.Fatalf("batch claim: %v", err)
	}
	if err = a.Sync.Handler(func(run context.Context, p syncer.Payload, _ syncer.Account) (bool, error) {
		return false, a.Sync.ReconcileInventory(run, account1, batchItems, nil, false, "us-east-1")
	})(ctx, *batchJob); err != nil {
		t.Fatalf("batch inventory reconciliation failed: %v", err)
	}
	if err := a.Sync.Queue.Complete(ctx, *batchJob); err != nil {
		t.Fatal(err)
	}
	var batchCount int
	if err = a.DB.QueryRow(ctx, "SELECT count(*) FROM resources WHERE account_id=$1 AND service='compute' AND kind='instance' AND details->>'batch'='true'", account1).Scan(&batchCount); err != nil || batchCount != 2 {
		t.Fatalf("batch inventory rows were not persisted: count=%d err=%v", batchCount, err)
	}
	if _, err = a.DB.Exec(ctx, "DELETE FROM resources WHERE account_id=$1 AND provider_id='i-batch-second' AND service='compute' AND kind='instance'", account1); err != nil {
		t.Fatal(err)
	}
	var secondInstance int64
	if err = a.DB.QueryRow(ctx, "INSERT INTO resources(workspace_id,account_id,provider,service,kind,provider_id,region,state,summary) SELECT workspace_id,id,provider,'compute','instance','i-tenant-two','us-east-1','running',jsonb_build_object('instance_type','t3.nano') FROM cloud_accounts WHERE id=$1 RETURNING id", secondAccount).Scan(&secondInstance); err != nil {
		t.Fatal(err)
	}
	request("GET", fmt.Sprintf("/api/v1/instances/%d", secondInstance), adminToken, nil, 404)
	tenantCheck := request("GET", "/api/v1/accounts", adminToken, nil, 200)
	if strings.Contains(tenantCheck.Body.String(), "tenant-two") || strings.Count(tenantCheck.Body.String(), `"name":"Account A"`) != 1 {
		t.Fatal("cross-workspace account data leaked")
	}
	tenantCheck = request("GET", "/api/v1/activity", secondOwner, nil, 200)
	if strings.Contains(tenantCheck.Body.String(), "testadmin") {
		t.Fatal("cross-workspace audit data leaked")
	}
	viewer := login("viewer@example.com", "Viewer-password1!")
	request("GET", "/api/v1/installation", viewer, nil, 403)
	adminEntitlements := request("GET", "/api/v1/entitlements", adminToken, nil, 200)
	viewerEntitlements := request("GET", "/api/v1/entitlements", viewer, nil, 200)
	for _, response := range []*httptest.ResponseRecorder{adminEntitlements, viewerEntitlements} {
		if !strings.Contains(response.Body.String(), `"deployment_mode":"self_hosted"`) || !strings.Contains(response.Body.String(), `"edition":"community"`) || !strings.Contains(response.Body.String(), `"sso":true`) || !strings.Contains(response.Body.String(), `"advanced_sso":false`) || !strings.Contains(response.Body.String(), `"cloud_accounts":{"allowed":5`) {
			t.Fatalf("unexpected Community entitlement status: %s", response.Body.String())
		}
	}
	w := request("GET", "/api/v1/accounts", viewer, nil, 200)
	if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "credentials") || strings.Contains(w.Body.String(), "Account B") || strings.Contains(w.Body.String(), "Alibaba Production") {
		t.Fatal("account data leakage")
	}
	w = request("GET", "/api/v1/instances", viewer, nil, 200)
	var list struct {
		Data []any `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Data) != 1 {
		t.Fatalf("expected 1 scoped instance, got %d", len(list.Data))
	}
	w = request("GET", fmt.Sprintf("/api/v1/instances?account_id=%d", account1), viewer, nil, 200)
	json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Data) != 1 {
		t.Fatalf("expected one instance in selected account, got %d", len(list.Data))
	}
	request("GET", fmt.Sprintf("/api/v1/instances?account_id=%d", account2), viewer, nil, 403)
	request("GET", fmt.Sprintf("/api/v1/summary?account_id=%d", account1), viewer, nil, 200)
	w = request("GET", fmt.Sprintf("/api/v1/reports/overview?account_ids=%d", account1), viewer, nil, 200)
	if !strings.Contains(w.Body.String(), `"instances":1`) || !strings.Contains(w.Body.String(), `"exact_spend_available":false`) {
		t.Fatalf("unexpected reports response: %s", w.Body.String())
	}
	request("GET", fmt.Sprintf("/api/v1/reports/overview?account_ids=%d", account2), viewer, nil, 403)
	w = request("GET", fmt.Sprintf("/api/v1/instances?account_ids=%d,%d", account1, account2), adminToken, nil, 200)
	json.Unmarshal(w.Body.Bytes(), &list)
	if len(list.Data) != 2 {
		t.Fatalf("expected two instances across selected AWS accounts, got %d", len(list.Data))
	}
	t.Run("sync state workspace and account isolation", func(t *testing.T) {
		path := fmt.Sprintf("/api/v1/sync-state?account_id=%d&service=compute", account1)
		read := func(path, token string) []syncer.State {
			t.Helper()
			response := request("GET", path, token, nil, 200)
			if response.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("sync state must not be cached")
			}
			var result struct {
				Data []syncer.State `json:"data"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Data == nil {
				t.Fatal("sync data must be an array")
			}
			return result.Data
		}
		request("GET", path, "", nil, 401)
		request("GET", "/api/v1/sync-state?service=unsupported", viewer, nil, 400)
		request("GET", "/api/v1/sync-state?account_id=invalid", viewer, nil, 400)
		for _, id := range []int64{account2, secondAccount} {
			request("GET", fmt.Sprintf("/api/v1/sync-state?account_id=%d", id), viewer, nil, 403)
		}
		request("GET", fmt.Sprintf("/api/v1/sync-state?account_ids=%d,%d", account1, account2), viewer, nil, 403)
		request("GET", path, secondOwner, nil, 403)
		for _, row := range read("/api/v1/sync-state", viewer) {
			if row.AccountID != account1 {
				t.Fatalf("viewer saw inaccessible scope: %+v", row)
			}
		}
		other := read("/api/v1/sync-state", secondOwner)
		if len(other) != 2 || other[0].AccountID != secondAccount || other[1].AccountID != secondAccount {
			t.Fatalf("workspace isolation: %+v", other)
		}
		for _, service := range []string{syncer.Network, syncer.Desktops, syncer.Users, syncer.Buckets, syncer.SecurityGroups} {
			rows := read(fmt.Sprintf("/api/v1/sync-state?account_id=%d&service=%s", alibabaAccount, service), adminToken)
			if len(rows) == 0 {
				t.Fatalf("missing service %s", service)
			}
			for _, row := range rows {
				if row.Service != service || row.AccountID != alibabaAccount {
					t.Fatalf("service filter: %+v", row)
				}
			}
		}
		before := read(path, viewer)
		if len(before) != 1 {
			t.Fatalf("compute scopes: %+v", before)
		}
		original := before[0]
		t.Cleanup(func() {
			_, err := a.DB.Exec(ctx, `UPDATE sync_state SET last_success_at=$2,last_started_at=$3,last_error=$4,last_error_code=$5 WHERE account_id=$1 AND service='compute'`, account1, original.LastSuccessAt, original.LastStartedAt, original.LastError, original.LastErrorCode)
			if err != nil {
				t.Error(err)
			}
		})
		if _, err := a.DB.Exec(ctx, `UPDATE sync_state SET last_success_at=now()-interval '5 minutes',last_started_at=now()-interval '1 minute',last_error='Check account permissions.',last_error_code='NX-SYNC-AUTH' WHERE account_id=$1`, account1); err != nil {
			t.Fatal(err)
		}
		idle := read(path, viewer)[0]
		if idle.JobStatus != "idle" || idle.LastSuccessAt == nil || idle.LastStartedAt == nil || idle.NextDueAt.IsZero() || idle.LastError != "Check account permissions." || idle.LastErrorCode != "NX-SYNC-AUTH" {
			t.Fatalf("missing metadata: %+v", idle)
		}
		receipt, err := a.Sync.RefreshCompute(ctx, workspaceID, []int64{account1}, "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		var jobIDs []int64
		if err := a.DB.QueryRow(ctx, `SELECT job_ids FROM inventory_refreshes WHERE id=$1`, receipt.ID).Scan(&jobIDs); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := a.DB.Exec(ctx, `DELETE FROM inventory_refreshes WHERE id=$1`, receipt.ID); err != nil {
				t.Error(err)
			}
			if _, err := a.DB.Exec(ctx, `DELETE FROM jobs WHERE id=ANY($1)`, jobIDs); err != nil {
				t.Error(err)
			}
		})
		if got := read(path, viewer)[0].JobStatus; got != "queued" {
			t.Fatalf("queued status: %s", got)
		}
		if _, err := a.DB.Exec(ctx, `UPDATE jobs SET status='running',attempts=1,locked_by='sync-state-test',locked_until=now()+interval '1 minute' WHERE id=ANY($1)`, jobIDs); err != nil {
			t.Fatal(err)
		}
		if got := read(path, viewer)[0].JobStatus; got != "running" {
			t.Fatalf("running status: %s", got)
		}
		if _, err := a.DB.Exec(ctx, `UPDATE jobs SET status='succeeded',locked_by=NULL,locked_until=NULL WHERE id=ANY($1)`, jobIDs); err != nil {
			t.Fatal(err)
		}
		if got := read(path, viewer)[0].JobStatus; got != "idle" {
			t.Fatalf("finished status: %s", got)
		}
		var countBefore, countAfter int
		if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM jobs`).Scan(&countBefore); err != nil {
			t.Fatal(err)
		}
		read(path, viewer)
		if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM jobs`).Scan(&countAfter); err != nil {
			t.Fatal(err)
		}
		if countBefore != countAfter {
			t.Fatal("reading sync state enqueued work")
		}
	})
	t.Run("targeted security group refresh", func(t *testing.T) {
		response := request("POST", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/refresh?region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{}, 202)
		var receipt struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &receipt); err != nil {
			t.Fatal(err)
		}
		var jobIDs []int64
		if err := a.DB.QueryRow(ctx, `SELECT job_ids FROM inventory_refreshes WHERE id=$1`, receipt.ID).Scan(&jobIDs); err != nil {
			t.Fatal(err)
		}
		if len(jobIDs) != 1 {
			t.Fatalf("refresh targeted %d scopes, want one", len(jobIDs))
		}
		var service, region string
		if err := a.DB.QueryRow(ctx, `SELECT payload->>'service',payload->>'region' FROM jobs WHERE id=$1`, jobIDs[0]).Scan(&service, &region); err != nil {
			t.Fatal(err)
		}
		if service != syncer.SecurityGroups || region != "cn-hangzhou" {
			t.Fatalf("wrong target %s/%s", service, region)
		}
		if _, err := a.DB.Exec(ctx, `DELETE FROM inventory_refreshes WHERE id=$1`, receipt.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.DB.Exec(ctx, `DELETE FROM jobs WHERE id=ANY($1)`, jobIDs); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("instance snapshot freshness", func(t *testing.T) {
		oldest := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
		newest := oldest.Add(8 * time.Minute)
		if _, err := a.DB.Exec(ctx, "UPDATE cloud_accounts SET last_sync_at=CASE WHEN id=$1 THEN $3::timestamptz ELSE $4::timestamptz END WHERE id=ANY($2)", account1, []int64{account1, account2}, oldest, newest); err != nil {
			t.Fatal(err)
		}
		check := func(path, token string, want *time.Time, rows int) {
			t.Helper()
			response := request("GET", path, token, nil, 200)
			var result struct {
				Data      []any      `json:"data"`
				FetchedAt *time.Time `json:"fetched_at"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(response.Body.String(), `"fetched_at"`) || len(result.Data) != rows || (want == nil) != (result.FetchedAt == nil) || (want != nil && !want.Equal(*result.FetchedAt)) {
				t.Fatalf("unexpected snapshot: %s", response.Body.String())
			}
		}
		scope := fmt.Sprintf("/api/v1/instances?account_ids=%d,%d", account1, account2)
		check(scope, adminToken, &oldest, 2)
		// Filtered/empty lists and pagination must retain scope-level freshness.
		check(scope+"&q=nonexistent-instance", adminToken, &oldest, 0)
		check(scope+"&offset=200", adminToken, &oldest, 0)
		check(fmt.Sprintf("/api/v1/instances?account_ids=%d", account2), adminToken, &newest, 1)
		if _, err := a.DB.Exec(ctx, "UPDATE cloud_accounts SET last_sync_at=NULL WHERE id=$1", account2); err != nil {
			t.Fatal(err)
		}
		check(scope, adminToken, nil, 2)
		// An inaccessible, never-collected account cannot change viewer freshness.
		check("/api/v1/instances", viewer, &oldest, 1)
		if _, err := a.DB.Exec(ctx, "UPDATE cloud_accounts SET last_sync_at=NULL WHERE id=$1", account1); err != nil {
			t.Fatal(err)
		}
	})
	request("GET", fmt.Sprintf("/api/v1/summary?account_ids=%d,%d", account1, account2), adminToken, nil, 200)
	request("GET", fmt.Sprintf("/api/v1/instances?account_ids=%d,%d", account1, account2), viewer, nil, 403)
	request("GET", fmt.Sprintf("/api/v1/instances?account_ids=%d,%d", account1, alibabaAccount), adminToken, nil, 400)
	request("POST", fmt.Sprintf("/api/v1/inventory/refresh?account_ids=%d,%d", account1, alibabaAccount), adminToken, map[string]any{}, 400)
	refreshStarted, releaseRefresh := make(chan struct{}, 2), make(chan struct{})
	queue, err := jobs.New(a.DB, map[string]int{"account:*": 1, "provider:*": 2})
	if err != nil {
		t.Fatal(err)
	}
	handler := a.Sync.Handler(func(runCtx context.Context, p syncer.Payload, _ syncer.Account) (bool, error) {
		if p.WorkspaceID != workspaceID || (p.AccountID != account1 && p.AccountID != account2) || p.Service != syncer.Compute || p.Region != "us-east-1" {
			t.Errorf("unexpected refresh scope: %+v", p)
		}
		refreshStarted <- struct{}{}
		select {
		case <-releaseRefresh:
			return false, nil
		case <-runCtx.Done():
			return false, runCtx.Err()
		}
	})
	runtime, err := worker.New(queue, worker.Registry{syncer.JobKind: handler}, worker.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	queued := request("POST", fmt.Sprintf("/api/v1/inventory/refresh?account_ids=%d,%d", account1, account2), adminToken, map[string]any{}, http.StatusAccepted)
	var refreshJob inventoryRefreshJob
	if err = json.Unmarshal(queued.Body.Bytes(), &refreshJob); err != nil || refreshJob.ID == "" || refreshJob.Status != "queued" {
		t.Fatalf("refresh was not queued: %s", queued.Body.String())
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() { workerDone <- runtime.Run(workerCtx) }()
	defer func() { stopWorker(); <-workerDone }()
	for range 2 {
		select {
		case <-refreshStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("durable refresh did not start")
		}
	}
	coalesced := request("POST", fmt.Sprintf("/api/v1/inventory/refresh?account_ids=%d,%d", account1, account2), adminToken, map[string]any{}, http.StatusAccepted)
	var coalescedJob inventoryRefreshJob
	if json.Unmarshal(coalesced.Body.Bytes(), &coalescedJob) != nil || coalescedJob.ID != refreshJob.ID {
		t.Fatalf("duplicate refresh was not coalesced: %s", coalesced.Body.String())
	}
	request("GET", "/api/v1/inventory/refresh/"+refreshJob.ID, viewer, nil, 403)
	request("GET", "/api/v1/inventory/refresh/"+refreshJob.ID, secondOwner, nil, 404)
	close(releaseRefresh)
	deadline := time.Now().Add(2 * time.Second)
	for {
		statusResponse := request("GET", "/api/v1/inventory/refresh/"+refreshJob.ID, adminToken, nil, 200)
		if err = json.Unmarshal(statusResponse.Body.Bytes(), &refreshJob); err != nil {
			t.Fatal(err)
		}
		if refreshJob.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("refresh job did not complete: %s", statusResponse.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	var fresh bool
	if err := a.DB.QueryRow(ctx, "SELECT last_sync_at IS NOT NULL AND sync_error='' FROM cloud_accounts WHERE id=$1", account1).Scan(&fresh); err != nil || !fresh {
		t.Fatalf("compute freshness not updated: %v", err)
	}
	stopWorker()
	request("GET", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops?region=us-east-1", account1), adminToken, nil, 400)
	emptyEDS := request("GET", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops?region=cn-hangzhou", alibabaAccount), adminToken, nil, 200)
	if !strings.Contains(emptyEDS.Body.String(), `"snapshot":false`) {
		t.Fatalf("missing EDS snapshot did not return immediately: %s", emptyEDS.Body.String())
	}
	if err = seedServiceSnapshot(ctx, a, workspaceID, alibabaAccount, "eds.regions", "", map[string]any{"data": []map[string]any{{"id": "cn-hangzhou", "name": "Hangzhou", "desktops": 1, "available": true}}, "total_desktops": 1}); err != nil {
		t.Fatal(err)
	}
	if err = seedServiceSnapshot(ctx, a, workspaceID, alibabaAccount, "eds.desktops", "all", map[string]any{"data": []map[string]any{{"DesktopId": "ecd-test", "RegionId": "cn-hangzhou"}}, "failed_regions": []string{}}); err != nil {
		t.Fatal(err)
	}
	if err = seedServiceSnapshot(ctx, a, workspaceID, alibabaAccount, "eds.users", "cn-hangzhou", map[string]any{"data": []map[string]any{{"EndUserId": "test_user"}}}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		fmt.Sprintf("/api/v1/accounts/%d/eds/regions", alibabaAccount),
		fmt.Sprintf("/api/v1/accounts/%d/eds/desktops?region=all", alibabaAccount),
		fmt.Sprintf("/api/v1/accounts/%d/eds/users?region=cn-hangzhou", alibabaAccount),
	} {
		snapshot := request("GET", path, adminToken, nil, 200)
		if !strings.Contains(snapshot.Body.String(), `"snapshot":true`) || !strings.Contains(snapshot.Body.String(), `"fetched_at"`) {
			t.Fatalf("EDS snapshot metadata missing for %s: %s", path, snapshot.Body.String())
		}
	}
	edsStarted, releaseEDS := make(chan struct{}), make(chan struct{})
	edsHandler := func(runCtx context.Context, p syncer.Payload, _ syncer.Account) (bool, error) {
		gotWorkspace, gotAccount, service, targetRegion := p.WorkspaceID, p.AccountID, strings.TrimPrefix(p.Service, "eds."), p.Region
		if gotWorkspace != workspaceID || gotAccount != alibabaAccount || service != "users" || targetRegion != "cn-shanghai" {
			t.Errorf("unexpected EDS refresh scope: workspace=%d account=%d service=%s region=%s", gotWorkspace, gotAccount, service, targetRegion)
		}
		close(edsStarted)
		select {
		case <-releaseEDS:
			return false, nil
		case <-runCtx.Done():
			return false, runCtx.Err()
		}
	}
	queuedEDS := request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/refresh?service=users&region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{}, http.StatusAccepted)
	var edsJob edsRefreshJob
	if json.Unmarshal(queuedEDS.Body.Bytes(), &edsJob) != nil || edsJob.ID == "" || edsJob.Status != "queued" {
		t.Fatalf("EDS refresh was not queued: %s", queuedEDS.Body.String())
	}
	stopEDS := startServiceTestWorker(t, a, edsHandler)
	select {
	case <-edsStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("asynchronous EDS refresh did not start")
	}
	coalescedEDS := request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/refresh?service=users&region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{}, http.StatusAccepted)
	var sameEDSJob edsRefreshJob
	if json.Unmarshal(coalescedEDS.Body.Bytes(), &sameEDSJob) != nil || sameEDSJob.ID != edsJob.ID {
		t.Fatalf("duplicate EDS refresh was not coalesced: %s", coalescedEDS.Body.String())
	}
	request("GET", fmt.Sprintf("/api/v1/accounts/%d/eds/refresh/%s", alibabaAccount, edsJob.ID), secondOwner, nil, 404)
	close(releaseEDS)
	deadline = time.Now().Add(2 * time.Second)
	for {
		statusResponse := request("GET", fmt.Sprintf("/api/v1/accounts/%d/eds/refresh/%s", alibabaAccount, edsJob.ID), adminToken, nil, 200)
		if json.Unmarshal(statusResponse.Body.Bytes(), &edsJob) != nil {
			t.Fatal("invalid EDS job response")
		}
		if edsJob.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("EDS refresh did not complete: %s", statusResponse.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopEDS()
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/refresh?service=users&region=all", alibabaAccount), adminToken, map[string]any{}, 400)
	request("GET", fmt.Sprintf("/api/v1/accounts/%d/oss/buckets", account1), adminToken, nil, 400)
	emptyOSS := request("GET", fmt.Sprintf("/api/v1/accounts/%d/oss/buckets", alibabaAccount), adminToken, nil, 200)
	if !strings.Contains(emptyOSS.Body.String(), `"snapshot":false`) {
		t.Fatalf("missing OSS snapshot did not return immediately: %s", emptyOSS.Body.String())
	}
	if err = seedServiceSnapshot(ctx, a, workspaceID, alibabaAccount, "oss.buckets", "", map[string]any{"data": []map[string]any{{"name": "nexus-test-bucket", "region": "cn-hangzhou", "status": "available", "storage_bytes": 1024, "object_count": 2}}, "failed_buckets": []string{}}); err != nil {
		t.Fatal(err)
	}
	ossSnapshot := request("GET", fmt.Sprintf("/api/v1/accounts/%d/oss/buckets", alibabaAccount), adminToken, nil, 200)
	if !strings.Contains(ossSnapshot.Body.String(), `"snapshot":true`) || !strings.Contains(ossSnapshot.Body.String(), `"name":"nexus-test-bucket"`) {
		t.Fatalf("OSS snapshot was not returned: %s", ossSnapshot.Body.String())
	}
	ossStarted, releaseOSS := make(chan struct{}), make(chan struct{})
	ossHandler := func(runCtx context.Context, p syncer.Payload, _ syncer.Account) (bool, error) {
		gotWorkspace, gotAccount := p.WorkspaceID, p.AccountID
		if gotWorkspace != workspaceID || gotAccount != alibabaAccount {
			t.Errorf("unexpected OSS refresh scope: workspace=%d account=%d", gotWorkspace, gotAccount)
		}
		close(ossStarted)
		select {
		case <-releaseOSS:
			return false, nil
		case <-runCtx.Done():
			return false, runCtx.Err()
		}
	}
	queuedOSS := request("POST", fmt.Sprintf("/api/v1/accounts/%d/oss/refresh", alibabaAccount), adminToken, map[string]any{}, http.StatusAccepted)
	var ossJob ossRefreshJob
	if json.Unmarshal(queuedOSS.Body.Bytes(), &ossJob) != nil || ossJob.ID == "" || ossJob.Status != "queued" {
		t.Fatalf("OSS refresh was not queued: %s", queuedOSS.Body.String())
	}
	stopOSS := startServiceTestWorker(t, a, ossHandler)
	select {
	case <-ossStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("asynchronous OSS refresh did not start")
	}
	coalescedOSS := request("POST", fmt.Sprintf("/api/v1/accounts/%d/oss/refresh", alibabaAccount), adminToken, map[string]any{}, http.StatusAccepted)
	var sameOSSJob ossRefreshJob
	if json.Unmarshal(coalescedOSS.Body.Bytes(), &sameOSSJob) != nil || sameOSSJob.ID != ossJob.ID {
		t.Fatalf("duplicate OSS refresh was not coalesced: %s", coalescedOSS.Body.String())
	}
	request("GET", fmt.Sprintf("/api/v1/accounts/%d/oss/refresh/%s", alibabaAccount, ossJob.ID), secondOwner, nil, 404)
	close(releaseOSS)
	deadline = time.Now().Add(2 * time.Second)
	for {
		statusResponse := request("GET", fmt.Sprintf("/api/v1/accounts/%d/oss/refresh/%s", alibabaAccount, ossJob.ID), adminToken, nil, 200)
		if json.Unmarshal(statusResponse.Body.Bytes(), &ossJob) != nil {
			t.Fatal("invalid OSS job response")
		}
		if ossJob.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("OSS refresh did not complete: %s", statusResponse.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopOSS()
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/oss/buckets", alibabaAccount), adminToken, map[string]any{"name": "valid-private-bucket", "region": "cn-hangzhou", "storage_class": "Standard", "redundancy_type": "LRS", "confirm_cost": false}, 400)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/oss/buckets", alibabaAccount), viewer, map[string]any{}, 403)
	request("GET", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups", account1), adminToken, nil, 400)
	emptySecurityGroups := request("GET", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups", alibabaAccount), adminToken, nil, 200)
	if !strings.Contains(emptySecurityGroups.Body.String(), `"snapshot":false`) {
		t.Fatalf("missing security group snapshot did not return immediately: %s", emptySecurityGroups.Body.String())
	}
	if err = seedServiceSnapshot(ctx, a, workspaceID, alibabaAccount, "ecs.security_groups", "", map[string]any{"data": []map[string]any{{"id": "sg-one", "name": "web-tier", "region": "cn-hangzhou", "vpc_id": "vpc-one", "type": "normal", "instance_count": 1, "rule_count": 1, "rules_available": true, "rules": []map[string]any{{"id": "sgr-one", "direction": "ingress", "protocol": "tcp", "port_range": "443/443", "source": "203.0.113.0/24", "policy": "accept", "priority": "1"}}}}, "failed_regions": []string{}}); err != nil {
		t.Fatal(err)
	}
	securityGroupSnapshot := request("GET", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups", alibabaAccount), adminToken, nil, 200)
	if !strings.Contains(securityGroupSnapshot.Body.String(), `"snapshot":true`) || !strings.Contains(securityGroupSnapshot.Body.String(), `"id":"sg-one"`) {
		t.Fatalf("security group snapshot was not returned: %s", securityGroupSnapshot.Body.String())
	}
	var securityGroupOnce sync.Once
	securityGroupStarted, releaseSecurityGroups := make(chan struct{}), make(chan struct{})
	securityGroupHandler := func(runCtx context.Context, p syncer.Payload, _ syncer.Account) (bool, error) {
		gotWorkspace, gotAccount := p.WorkspaceID, p.AccountID
		if gotWorkspace != workspaceID || gotAccount != alibabaAccount {
			t.Errorf("unexpected security group refresh scope: workspace=%d account=%d", gotWorkspace, gotAccount)
		}
		securityGroupOnce.Do(func() { close(securityGroupStarted) })
		select {
		case <-releaseSecurityGroups:
			return false, nil
		case <-runCtx.Done():
			return false, runCtx.Err()
		}
	}
	queuedSecurityGroups := request("POST", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/refresh", alibabaAccount), adminToken, map[string]any{}, http.StatusAccepted)
	var securityGroupJob securityGroupRefreshJob
	if json.Unmarshal(queuedSecurityGroups.Body.Bytes(), &securityGroupJob) != nil || securityGroupJob.ID == "" || securityGroupJob.Status != "queued" {
		t.Fatalf("security group refresh was not queued: %s", queuedSecurityGroups.Body.String())
	}
	stopSecurityGroups := startServiceTestWorker(t, a, securityGroupHandler)
	select {
	case <-securityGroupStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("asynchronous security group refresh did not start")
	}
	coalescedSecurityGroups := request("POST", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/refresh", alibabaAccount), adminToken, map[string]any{}, http.StatusAccepted)
	var sameSecurityGroupJob securityGroupRefreshJob
	if json.Unmarshal(coalescedSecurityGroups.Body.Bytes(), &sameSecurityGroupJob) != nil || sameSecurityGroupJob.ID != securityGroupJob.ID {
		t.Fatalf("duplicate security group refresh was not coalesced: %s", coalescedSecurityGroups.Body.String())
	}
	request("GET", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/refresh/%s", alibabaAccount, securityGroupJob.ID), secondOwner, nil, 404)
	close(releaseSecurityGroups)
	deadline = time.Now().Add(2 * time.Second)
	for {
		statusResponse := request("GET", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/refresh/%s", alibabaAccount, securityGroupJob.ID), adminToken, nil, 200)
		if json.Unmarshal(statusResponse.Body.Bytes(), &securityGroupJob) != nil {
			t.Fatal("invalid security group job response")
		}
		if securityGroupJob.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("security group refresh did not complete: %s", statusResponse.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopSecurityGroups()
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/invalid/rules", alibabaAccount), adminToken, map[string]any{}, 400)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/sg-one/rules", alibabaAccount), adminToken, map[string]any{"region": "cn-hangzhou", "direction": "ingress", "protocol": "tcp", "port_from": 100, "port_to": 22, "cidr": "0.0.0.0/0", "policy": "accept", "priority": 1}, 400)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/sg-one/rules", alibabaAccount), viewer, map[string]any{}, 403)
	request("DELETE", fmt.Sprintf("/api/v1/accounts/%d/ecs/security-groups/sg-one/rules/invalid?region=cn-hangzhou&direction=ingress", alibabaAccount), adminToken, nil, 400)
	var alibabaInstance int64
	if err = a.DB.QueryRow(ctx, `INSERT INTO resources(workspace_id,account_id,provider,service,kind,provider_id,region,name,state,summary,details) SELECT workspace_id,id,provider,'compute','instance','i-alibaba-security','cn-hangzhou','secure-web','running','{"instance_type":"ecs.g7.large"}','{"security_group_ids":["sg-one"],"vpc_id":"vpc-one"}' FROM cloud_accounts WHERE id=$1 RETURNING id`, alibabaAccount).Scan(&alibabaInstance); err != nil {
		t.Fatal(err)
	}
	instanceSecurityGroups := request("GET", fmt.Sprintf("/api/v1/instances/%d", alibabaInstance), adminToken, nil, 200)
	if !strings.Contains(instanceSecurityGroups.Body.String(), `"security_groups":[{"id":"sg-one","name":"web-tier"`) {
		t.Fatalf("instance security group bindings were not returned: %s", instanceSecurityGroups.Body.String())
	}
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops?region=cn-hangzhou", alibabaAccount), viewer, map[string]any{}, 403)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops?region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{"name": "desktop", "confirm_cost": false}, 400)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops/ecd-one/policy?region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{"policy_group_id": ""}, 400)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops/ecd-one/maintenance?region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{"mode": "INVALID"}, 400)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops/ecd-one/commands?region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{"command": "Get-Date", "command_type": "RunPowerShellScript", "timeout": 300, "confirm": false}, 400)
	request("POST", fmt.Sprintf("/api/v1/accounts/%d/eds/desktops/ecd-one/billing?region=cn-hangzhou", alibabaAccount), adminToken, map[string]any{"charge_type": "PrePaid", "period": 4, "period_unit": "Month", "confirm_cost": true}, 400)
	billingCycle := time.Now().UTC().AddDate(0, -1, 0).Format("2006-01")
	if _, err = a.DB.Exec(ctx, `INSERT INTO alibaba_billing_items(workspace_id,account_id,billing_cycle,service_key,product_code,product_name,instance_id,instance_name,region,subscription_type,currency,pretax_amount) VALUES ($1,$2,$3,'ecs','ecs','Elastic Compute Service','i-billing','finance-api','cn-hangzhou','PayAsYouGo','USD',12.5),($1,$2,$3,'eds','ecd','WUYING Workspace','ecd-billing','finance-desktop','cn-hangzhou','Subscription','USD',7.25)`, workspaceID, alibabaAccount, billingCycle); err != nil {
		t.Fatal(err)
	}
	billingQuery := fmt.Sprintf("?account_ids=%d&billing_cycle=%s&services=ecs,eds&resource_query=finance", alibabaAccount, billingCycle)
	billingReport := request("GET", "/api/v1/reports/alibaba/billing"+billingQuery, adminToken, nil, 200)
	if !strings.Contains(billingReport.Body.String(), `"service":"ecs","currency":"USD","amount":12.5`) || !strings.Contains(billingReport.Body.String(), `"row_count":2`) {
		t.Fatalf("exact Alibaba billing report is invalid: %s", billingReport.Body.String())
	}
	xlsxExport := request("GET", "/api/v1/reports/alibaba/billing/export"+billingQuery+"&format=xlsx", adminToken, nil, 200)
	if xlsxExport.Header().Get("Content-Type") != "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" || !bytes.HasPrefix(xlsxExport.Body.Bytes(), []byte("PK")) {
		t.Fatal("Alibaba billing Excel export is invalid")
	}
	pdfExport := request("GET", "/api/v1/reports/alibaba/billing/export"+billingQuery+"&format=pdf", adminToken, nil, 200)
	if pdfExport.Header().Get("Content-Type") != "application/pdf" || !bytes.HasPrefix(pdfExport.Body.Bytes(), []byte("%PDF")) {
		t.Fatal("Alibaba billing PDF export is invalid")
	}
	request("GET", fmt.Sprintf("/api/v1/reports/alibaba/billing?account_ids=%d&billing_cycle=%s", account1, billingCycle), adminToken, nil, 400)
	request("GET", fmt.Sprintf("/api/v1/instances/%d", i1), viewer, nil, 200)
	request("GET", fmt.Sprintf("/api/v1/instances/%d", i2), viewer, nil, 403)
	request("POST", fmt.Sprintf("/api/v1/instances/%d/actions", i1), viewer, map[string]string{"action": "stop"}, 403)
	request("POST", fmt.Sprintf("/api/v1/instances/%d/actions", i1), adminToken, map[string]string{"action": "terminate"}, 400)
	request("GET", "/api/v1/users", viewer, nil, 403)
	request("GET", "/api/v1/activity", viewer, nil, 403)
	request("POST", fmt.Sprintf("/api/v1/inventory/refresh?account_id=%d", account2), viewer, map[string]any{}, 403)
	request("PUT", fmt.Sprintf("/api/v1/groups/%d/members/%d", group1, uid), viewer, map[string]string{"role": "manager"}, 403)
	w = request("GET", "/api/v1/summary", viewer, nil, 200)
	if !strings.Contains(w.Body.String(), `"instances":1`) {
		t.Fatal(w.Body.String())
	}
	request("GET", "/api/v1/account-access", viewer, nil, 403)
	w = request("GET", "/api/v1/account-access", adminToken, nil, 200)
	if !strings.Contains(w.Body.String(), `"key":"viewer"`) || !strings.Contains(w.Body.String(), `"role_key":"none"`) {
		t.Fatalf("unexpected access policy response: %s", w.Body.String())
	}
	request("POST", "/api/v1/access-roles", viewer, map[string]any{"key": "support", "name": "Support", "permissions": []string{"account.view"}}, 403)
	createdRole := request("POST", "/api/v1/access-roles", adminToken, map[string]any{"key": "support", "name": "Support", "description": "Read-only support", "permissions": []string{"account.view", "compute.view"}}, 200)
	var createdRoleBody struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(createdRole.Body.Bytes(), &createdRoleBody) != nil || createdRoleBody.ID < 1 {
		t.Fatalf("custom access policy was not created: %s", createdRole.Body.String())
	}
	request("DELETE", fmt.Sprintf("/api/v1/access-roles/%d", createdRoleBody.ID), adminToken, nil, 200)
	request("PUT", "/api/v1/account-access", adminToken, map[string]any{"principal_type": "user", "principal_id": uid, "cloud_account_id": secondAccount, "role_key": "viewer", "service_key": "*"}, 404)
	request("PUT", "/api/v1/account-access", adminToken, map[string]any{"principal_type": "user", "principal_id": uid, "cloud_account_id": account2, "role_key": "viewer", "service_key": "*"}, 200)
	testUser := User{ID: uid, WorkspaceID: workspaceID, Role: "user"}
	if !a.Policy.CanAccount(ctx, testUser, account2, CapabilityAccountView) || a.Policy.CanAccount(ctx, testUser, account2, CapabilityComputeAction) {
		t.Fatal("viewer assignment did not enforce account-scoped access")
	}
	w = request("GET", "/api/v1/accounts", viewer, nil, 200)
	if !strings.Contains(w.Body.String(), "Account B") {
		t.Fatal("direct account assignment was not reflected in account listing")
	}
	request("PUT", "/api/v1/account-access", adminToken, map[string]any{"principal_type": "user", "principal_id": uid, "cloud_account_id": account2, "role_key": "operator", "service_key": "*"}, 200)
	if !a.Policy.CanAccount(ctx, testUser, account2, CapabilityComputeAction) || a.Policy.CanAccount(ctx, testUser, account2, CapabilityAccountManage) {
		t.Fatal("operator assignment granted the wrong account permissions")
	}
	request("PUT", "/api/v1/account-access", adminToken, map[string]any{"principal_type": "user", "principal_id": uid, "cloud_account_id": account2, "role_key": "account_manager", "service_key": "*"}, 200)
	if !a.Policy.CanAccount(ctx, testUser, account2, CapabilityAccountManage) {
		t.Fatal("account manager assignment did not grant connection management")
	}
	request("PUT", fmt.Sprintf("/api/v1/accounts/%d", account2), viewer, map[string]any{"name": "Account B Managed", "group_id": group2, "regions": []string{"us-east-1"}}, 200)
	request("PUT", fmt.Sprintf("/api/v1/accounts/%d", account2), viewer, map[string]any{"name": "Forbidden Move", "group_id": group1, "regions": []string{"us-east-1"}}, 403)
	request("PUT", "/api/v1/account-access", adminToken, map[string]any{"principal_type": "user", "principal_id": uid, "cloud_account_id": account2, "role_key": "none", "service_key": "*"}, 200)
	if a.Policy.CanAccount(ctx, testUser, account2, CapabilityAccountView) {
		t.Fatal("removed account assignment still grants access")
	}
	request("PUT", fmt.Sprintf("/api/v1/groups/%d/members/%d", group1, uid), adminToken, map[string]string{"role": "manager"}, 200)
	// A group manager may not move credentials to a group they do not manage.
	request("PUT", fmt.Sprintf("/api/v1/accounts/%d", account1), viewer, map[string]any{"name": "Moved", "group_id": group2, "regions": []string{}}, 403)
	request("PUT", fmt.Sprintf("/api/v1/accounts/%d", account1), viewer, map[string]any{"name": "Renamed A", "group_id": group1, "regions": []string{}}, 200)
	request("GET", "/api/v1/identity-providers", viewer, nil, 403)
	idpID := idFrom(request("POST", "/api/v1/identity-providers", adminToken, map[string]any{"name": "Test OIDC", "protocol": "oidc", "enabled": false, "jit_provisioning": false, "config": map[string]any{"issuer_url": "https://identity.example.com", "client_id": "nexus-test", "client_secret": "identity-secret", "scopes": []string{"openid", "profile", "email", "groups"}}}, 200))
	idpList := request("GET", "/api/v1/identity-providers", adminToken, nil, 200)
	if strings.Contains(idpList.Body.String(), "identity-secret") || !strings.Contains(idpList.Body.String(), `"client_secret_configured":true`) {
		t.Fatal("identity-provider secret was exposed or not retained")
	}
	var publicID, encryptedIDPConfig string
	if err = a.DB.QueryRow(ctx, "SELECT public_id,config_encrypted FROM identity_providers WHERE id=$1", idpID).Scan(&publicID, &encryptedIDPConfig); err != nil || strings.Contains(encryptedIDPConfig, "identity-secret") {
		t.Fatal("identity-provider configuration was not encrypted")
	}
	if _, err = a.DB.Exec(ctx, "UPDATE identity_providers SET enabled=true WHERE id=$1", idpID); err != nil {
		t.Fatal(err)
	}
	request("GET", "/api/v1/auth/sso/providers?workspace=default", "", nil, 200)
	mappingID := idFrom(request("PUT", fmt.Sprintf("/api/v1/identity-providers/%d/group-mappings", idpID), adminToken, map[string]any{"external_group": "cloud-operators", "group_id": group2, "membership_role": "operator"}, 200))
	p, _, err := a.loadIdentityProvider(ctx, publicID, true)
	if err != nil {
		t.Fatal(err)
	}
	ssoResponse := httptest.NewRecorder()
	a.finishSSO(ssoResponse, httptest.NewRequest("GET", "/sso/callback", nil), p, ssoIdentity{Subject: "stable-subject-1", Email: "viewer@example.com", EmailVerified: true, Username: "viewer", Groups: []string{"cloud-operators"}, Attributes: map[string]any{"sub": "stable-subject-1"}})
	if ssoResponse.Code != http.StatusSeeOther {
		t.Fatalf("SSO identity linking failed: %d %s", ssoResponse.Code, ssoResponse.Body.String())
	}
	var ssoGrantCount, manualGrantCount int
	if err = a.DB.QueryRow(ctx, "SELECT count(*) FROM sso_membership_grants WHERE provider_id=$1 AND user_id=$2 AND group_id=$3", idpID, uid, group2).Scan(&ssoGrantCount); err != nil || ssoGrantCount != 1 {
		t.Fatal("SSO group claim was not mapped to the Nexus team")
	}
	request("DELETE", fmt.Sprintf("/api/v1/identity-providers/%d/group-mappings/%d", idpID, mappingID), adminToken, nil, 200)
	if err = a.DB.QueryRow(ctx, "SELECT count(*) FROM sso_membership_grants WHERE provider_id=$1 AND user_id=$2", idpID, uid).Scan(&ssoGrantCount); err != nil || ssoGrantCount != 0 {
		t.Fatal("removing an IdP group mapping left stale SSO membership grants")
	}
	if err = a.DB.QueryRow(ctx, "SELECT count(*) FROM user_groups WHERE user_id=$1 AND group_id=$2", uid, group1).Scan(&manualGrantCount); err != nil || manualGrantCount != 1 {
		t.Fatal("SSO reconciliation removed a manual team membership")
	}
	if _, err = a.DB.Exec(ctx, "UPDATE identity_providers SET jit_provisioning=true WHERE id=$1", idpID); err != nil {
		t.Fatal(err)
	}
	p.JITProvisioning = true
	jitResponse := httptest.NewRecorder()
	a.finishSSO(jitResponse, httptest.NewRequest("GET", "/sso/callback", nil), p, ssoIdentity{Subject: "stable-subject-jit", Email: "jit-user@example.com", EmailVerified: true, Username: "JIT Person", Attributes: map[string]any{"sub": "stable-subject-jit"}})
	if jitResponse.Code != http.StatusSeeOther {
		t.Fatalf("SSO JIT provisioning failed: %d %s", jitResponse.Code, jitResponse.Body.String())
	}
	var jitUserID int64
	var jitVerified bool
	if err = a.DB.QueryRow(ctx, "SELECT id,email_verified_at IS NOT NULL FROM users WHERE workspace_id=$1 AND email='jit-user@example.com'", workspaceID).Scan(&jitUserID, &jitVerified); err != nil || !jitVerified {
		t.Fatal("JIT user was not created as a verified workspace user")
	}
	if _, err = a.DB.Exec(ctx, "DELETE FROM users WHERE id=$1", jitUserID); err != nil {
		t.Fatal(err)
	}
	request("PUT", "/api/v1/sso-settings", adminToken, map[string]bool{"sso_required": true}, 200)
	request("POST", "/api/v1/auth/login", "", map[string]string{"email": "viewer@example.com", "password": "Viewer-password1!"}, 403)
	login("testadmin@example.com", "Test-admin-password1!") // owner break-glass remains available
	request("DELETE", fmt.Sprintf("/api/v1/identity-providers/%d", idpID), adminToken, nil, 409)
	request("PUT", "/api/v1/sso-settings", adminToken, map[string]bool{"sso_required": false}, 200)
	request("DELETE", fmt.Sprintf("/api/v1/identity-providers/%d", idpID), adminToken, nil, 200)
	var cipher string
	if err = a.DB.QueryRow(ctx, "SELECT credentials FROM cloud_accounts WHERE id=$1", account1).Scan(&cipher); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cipher, "secret-must-not-leak") {
		t.Fatal("plaintext credential stored")
	}
	plain, err := a.Vault.Decrypt(cipher)
	if err != nil || !strings.Contains(plain, "secret-must-not-leak") {
		t.Fatal("credential preservation failed")
	}
	r := httptest.NewRequest("POST", "/api/v1/inventory/refresh", strings.NewReader("{}"))
	r.Header.Set("Origin", "https://attacker.invalid")
	r.Header.Set("Authorization", "Bearer "+adminToken)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("cross-origin mutation allowed")
	}
	r = httptest.NewRequest("POST", "/sso/unknown/acs", strings.NewReader("RelayState=invalid&SAMLResponse=invalid"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://identity.example.com")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("cross-origin SAML ACS was blocked before signed response validation: %d", w.Code)
	}
	request("PUT", fmt.Sprintf("/api/v1/users/%d", uid), adminToken, map[string]string{"username": "viewer", "email": "viewer@example.com", "password": "Changed-password1!", "role": "user"}, 200)
	request("GET", "/api/v1/auth/me", viewer, nil, 401)
	request("PUT", "/api/v1/settings", adminToken, map[string]int{"audit_retention_days": 6}, 400)
	request("PUT", "/api/v1/settings", adminToken, map[string]int{"audit_retention_days": 31}, http.StatusPaymentRequired)
	request("PUT", "/api/v1/settings", adminToken, map[string]int{"audit_retention_days": 30}, 200)
	// AWS mutations fail closed when their mandatory intent audit cannot be stored.
	if _, err = a.DB.Exec(ctx, "ALTER TABLE audit_log RENAME TO audit_log_unavailable"); err != nil {
		t.Fatal(err)
	}
	r = httptest.NewRequest("POST", fmt.Sprintf("/api/v1/instances/%d/actions", i1), strings.NewReader(`{"action":"stop"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+adminToken)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	restoreErr := func() error {
		_, restoreErr := a.DB.Exec(ctx, "ALTER TABLE audit_log_unavailable RENAME TO audit_log")
		return restoreErr
	}()
	if restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if w.Code != 503 {
		t.Fatalf("AWS action did not fail closed when audit storage was unavailable: %d %s", w.Code, w.Body.String())
	}
	for i := 0; i < 4; i++ {
		request("POST", "/api/v1/users", adminToken, map[string]string{"username": fmt.Sprintf("member-%d", i), "email": fmt.Sprintf("member-%d@example.com", i), "password": "Member-password1!", "role": "user"}, 200)
	}
	request("POST", "/api/v1/users", adminToken, map[string]string{"username": "member-over-limit", "email": "member-over-limit@example.com", "password": "Member-password1!", "role": "user"}, http.StatusPaymentRequired)
	request("DELETE", fmt.Sprintf("/api/v1/accounts/%d", account1), adminToken, nil, 200)
	request("DELETE", fmt.Sprintf("/api/v1/accounts/%d", account2), adminToken, nil, 200)
	request("POST", "/api/v1/auth/logout", adminToken, map[string]any{}, 200)
	request("GET", "/api/v1/auth/me", adminToken, nil, 401)
	request("GET", "/readyz", "", nil, 200)
	request("GET", "/", "", nil, 200)
	webAsset := request("GET", "/app.js", "", nil, 200)
	if webAsset.Header().Get("Cache-Control") != "no-cache" || !strings.Contains(webAsset.Body.String(), "All available regions") || !strings.Contains(webAsset.Body.String(), "Visual mode") || !strings.Contains(webAsset.Body.String(), "OSS buckets") || !strings.Contains(webAsset.Body.String(), "/oss/refresh") || !strings.Contains(webAsset.Body.String(), "Security groups") || !strings.Contains(webAsset.Body.String(), "Computer service") || !strings.Contains(webAsset.Body.String(), "Desktop service") || !strings.Contains(webAsset.Body.String(), "service-tree-children") || !strings.Contains(webAsset.Body.String(), "data-tree-toggle") || !strings.Contains(webAsset.Body.String(), "aria-expanded") || !strings.Contains(webAsset.Body.String(), "Interactive wizard") || !strings.Contains(webAsset.Body.String(), "eds-wizard-review") || !strings.Contains(webAsset.Body.String(), "/reports/overview") || !strings.Contains(webAsset.Body.String(), "Custom billing report") || !strings.Contains(webAsset.Body.String(), "/reports/alibaba/billing/export") || !strings.Contains(webAsset.Body.String(), "copy-cloud-policy") || !strings.Contains(webAsset.Body.String(), "/ecs/security-groups") || !strings.Contains(webAsset.Body.String(), "OIDC & SAML providers") || !strings.Contains(webAsset.Body.String(), "account_ids") || !strings.Contains(webAsset.Body.String(), "serviceCatalog") || !strings.Contains(webAsset.Body.String(), "Last synced") || !strings.Contains(webAsset.Body.String(), "/sync-state?") || !strings.Contains(webAsset.Body.String(), "Syncing…") {
		t.Fatalf("updated service controls are not exposed safely: cache=%q", webAsset.Header().Get("Cache-Control"))
	}
	docsAsset := request("GET", "/docs.js", "", nil, 200)
	if !strings.Contains(docsAsset.Body.String(), "NEXUS_POLICY_GUIDES") || !strings.Contains(docsAsset.Body.String(), "AWS IAM policy") || !strings.Contains(docsAsset.Body.String(), "Alibaba Cloud RAM policy") || !strings.Contains(docsAsset.Body.String(), "Resource and billing reports") {
		t.Fatal("cloud policy and reporting documentation is missing")
	}
	indexAsset := request("GET", "/", "", nil, 200)
	for _, marker := range []string{"Active cloud account", "Cloud services", "Reports", "Resource &amp; billing", "Workspace settings", "Documentation", "API reference", "/sidebar.css?v=0.1.29", "Source (AGPL-3.0-only)"} {
		if !strings.Contains(indexAsset.Body.String(), marker) {
			t.Fatalf("sidebar marker %q is missing", marker)
		}
	}
	t.Run("EventsStream", func(t *testing.T) { testEventsStream(t, a) })
	t.Run("AccountProviderChange", func(t *testing.T) { testAccountProviderChange(t, a) })
	t.Run("CompatibilityLists100000", func(t *testing.T) { testCompatibilityLists100000(t, a) })
	t.Run("ResourcesAPI", func(t *testing.T) { testResourcesAPI(t, a) })
	// Rate limiting is atomic and independent of email.
	for i := 0; i < 21; i++ {
		r := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(`{"email":"none@example.com","password":"bad"}`))
		r.RemoteAddr = "198.51.100.42:1234"
		r.Header.Set("Content-Type", "application/json")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if i == 20 && w.Code != 429 {
			t.Fatal("login rate limit not enforced")
		}
	}
}

// Test fixtures may seed historical data without a worker lease. Production
// snapshots can only be written through Store.SaveServiceSnapshot.
func seedServiceSnapshot(ctx context.Context, a *App, workspace, account int64, service, region string, payload any) error {
	if service == "eds.regions" {
		return nil
	} // derived from desktop resources
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var envelope struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	kind := map[string]string{"eds.desktops": "desktop", "eds.users": "directory_user", "oss.buckets": "bucket", "ecs.security_groups": "security_group"}[service]
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, item := range envelope.Data {
		itemRegion := region
		for _, key := range []string{"RegionId", "region"} {
			if v, ok := item[key].(string); ok && v != "" {
				itemRegion = v
			}
		}
		if service == "eds.users" {
			itemRegion = cloud.EDSUserRegion(region)
		}
		idKey := map[string]string{"desktop": "DesktopId", "directory_user": "EndUserId", "bucket": "name", "security_group": "id"}[kind]
		id, _ := item[idKey].(string)
		details, _ := json.Marshal(item)
		if _, err := tx.Exec(ctx, `INSERT INTO resources(workspace_id,account_id,provider,service,kind,region,provider_id,name,details) VALUES($1,$2,'alibaba',$3,$4,$5,$6,$6,$7) ON CONFLICT(account_id,service,region,kind,provider_id) DO UPDATE SET details=excluded.details,seen_at=now()`, workspace, account, service, kind, itemRegion, id, details); err != nil {
			return err
		}
		scopeRegion := itemRegion
		if service == "oss.buckets" {
			scopeRegion = "*"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO sync_state(account_id,service,region,"interval",last_success_at) VALUES($1,$2,$3,interval '5 minutes',now()) ON CONFLICT(account_id,service,region) DO UPDATE SET last_success_at=now()`, account, service, scopeRegion); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func startServiceTestWorker(t *testing.T, a *App, collect syncer.Collector) func() {
	t.Helper()
	q, err := jobs.New(a.DB, map[string]int{"account:*": 1, "provider:*": 2})
	if err != nil {
		t.Fatal(err)
	}
	cfg := worker.DefaultConfig()
	cfg.PollInterval = 10 * time.Millisecond
	runtime, err := worker.New(q, worker.Registry{syncer.JobKind: a.Sync.Handler(collect)}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	var once sync.Once
	finish := func() {
		once.Do(func() {
			stop()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(finish)
	return finish
}
