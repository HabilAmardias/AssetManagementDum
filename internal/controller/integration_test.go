package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"assetregister/internal/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestLoginPage(t *testing.T) {
	h, err := New(nil, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest("GET", "/login", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `autocomplete="current-password"`) {
		t.Fatalf("login page: %d %s", response.Code, response.Body.String())
	}
}

func testDatabase(t *testing.T) (*model.Store, *sql.DB) {
	t.Helper()
	return testDatabaseWithSetup(t, nil)
}

func testDatabaseWithSetup(t *testing.T, beforeMigration func(*sql.DB)) (*model.Store, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("ASSET_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ASSET_TEST_DATABASE_URL for PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	var suffix [8]byte
	rand.Read(suffix[:])
	schema := "asset_test_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.RuntimeParams["search_path"] = schema
	name := stdlib.RegisterConnConfig(config)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(name) })
	store, err := model.Open(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	db, err := sql.Open("pgx", name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if beforeMigration != nil {
		beforeMigration(db)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("rerun migration: %v", err)
	}
	return store, db
}

type testClient struct {
	handler http.Handler
	cookie  *http.Cookie
	csrf    string
}

func (c *testClient) send(method, path string, value any, csrf bool) *httptest.ResponseRecorder {
	var body io.Reader
	if value != nil {
		data, _ := json.Marshal(value)
		body = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, body)
	if value != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if csrf {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	return rec
}

func expect(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("wanted HTTP %d, got %d: %s", status, rec.Code, rec.Body.String())
	}
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return v
}

const fixtureTemporary = "Temporary fixture avocet 561"
const fixturePassword = "Long fixture osprey railway 593"

func (c *testClient) login(t *testing.T, user, password string, reset bool) {
	t.Helper()
	rec := c.send("POST", "/api/v1/sessions", map[string]string{"username": user, "password": password}, false)
	expect(t, rec, 201)
	s := decode[struct {
		CSRF  string `json:"csrf_token"`
		Reset bool   `json:"reset_only"`
	}](t, rec)
	if s.CSRF == "" || s.Reset != reset {
		t.Fatalf("unexpected session response: reset=%t", s.Reset)
	}
	c.cookie, c.csrf = rec.Result().Cookies()[0], s.CSRF
}

func (c *testClient) activate(t *testing.T, user string) {
	t.Helper()
	c.login(t, user, fixtureTemporary, true)
	expect(t, c.send("GET", "/api/v1/dashboard", nil, true), 403)
	expect(t, c.send("PUT", "/api/v1/password", map[string]string{"current_password": fixtureTemporary, "new_password": fixturePassword}, true), 204)
	expect(t, c.send("GET", "/api/v1/dashboard", nil, true), 401)
	c.login(t, user, fixturePassword, false)
}

func TestApprovalLifecycle(t *testing.T) {
	store, db := testDatabase(t)
	ctx := context.Background()
	if err := store.Bootstrap(ctx, "Northwind", "administrator", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	if err := store.Bootstrap(ctx, "Other company", "other-admin", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	handler, err := New(store, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &testClient{handler: handler}
	admin.activate(t, "administrator")
	outsider := &testClient{handler: handler}
	outsider.activate(t, "other-admin")
	provision := func(name string, roles ...string) (*testClient, model.User) {
		t.Helper()
		rec := admin.send("POST", "/api/v1/users", model.UserInput{Username: name, Name: name, StaffRef: "staff-" + name, Roles: roles, Password: fixtureTemporary}, true)
		expect(t, rec, 201)
		user := decode[model.User](t, rec)
		c := &testClient{handler: handler}
		c.activate(t, name)
		return c, user
	}
	maker, _ := provision("alice", "Maker", "Checker", "Signer")
	checker, checkerUser := provision("brad", "Checker", "Signer")
	signer, _ := provision("claire", "Signer")
	otherMaker, _ := provision("mateo", "Maker")
	checkerOnly, _ := provision("dana", "Checker")
	makerSigner, _ := provision("erin", "Maker", "Signer")
	for _, tc := range []struct {
		name                   string
		client                 *testClient
		maker, checker, signer bool
	}{
		{"Maker", otherMaker, true, false, false},
		{"Checker", checkerOnly, false, true, false},
		{"Signer", signer, false, false, true},
		{"Maker and Signer", makerSigner, true, false, true},
		{"Checker and Signer", checker, false, true, true},
	} {
		page := tc.client.send("GET", "/", nil, true)
		expect(t, page, 200)
		html := page.Body.String()
		for label, visible := range map[string]bool{
			`href="/requests/new"`:                   tc.maker,
			`href="/requests?mine=1"`:                tc.maker,
			`href="/requests?state=pending_checker"`: tc.checker,
			`href="/requests?state=pending_signer"`:  tc.signer,
		} {
			if strings.Contains(html, label) != visible {
				t.Errorf("%s: menu %s visibility should be %t", tc.name, label, visible)
			}
		}
		for state, allowed := range map[string]bool{model.PendingChecker: tc.checker, model.PendingSigner: tc.signer} {
			status := 403
			if allowed {
				status = 200
			}
			expect(t, tc.client.send("GET", "/requests?state="+state, nil, true), status)
			expect(t, tc.client.send("GET", "/api/v1/requests?state="+state, nil, true), status)
		}
		if !tc.maker {
			for _, operation := range []string{"create", "update", "delete"} {
				expect(t, tc.client.send("GET", "/requests/new?operation="+operation, nil, true), 403)
				expect(t, tc.client.send("POST", "/api/v1/requests", model.Submission{Operation: operation}, true), 403)
				form := url.Values{"operation": {operation}, "csrf": {tc.client.csrf}}
				req := httptest.NewRequest("POST", "/requests", strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.AddCookie(tc.client.cookie)
				reply := httptest.NewRecorder()
				handler.ServeHTTP(reply, req)
				expect(t, reply, 403)
			}
		}
	}
	submit := func(in model.Submission) model.Request {
		t.Helper()
		rec := maker.send("POST", "/api/v1/requests", in, true)
		expect(t, rec, 201)
		return decode[model.Request](t, rec)
	}
	approval := map[string]string{"decision": "approve"}
	fields := model.Fields{Tag: "IT-110", Name: "Docking station", Category: "IT equipment", Status: "In use", Location: "Jakarta"}
	request := submit(model.Submission{Operation: "create", Fields: fields})
	path := "/api/v1/requests/" + request.ID
	expect(t, outsider.send("GET", path, nil, true), 404)
	expect(t, otherMaker.send("GET", path, nil, true), 404)
	expect(t, signer.send("GET", path, nil, true), 404)
	expect(t, otherMaker.send("POST", path+"/checker-decision", approval, true), 403)
	expect(t, otherMaker.send("POST", path+"/signer-decision", approval, true), 403)
	own := decode[[]model.ListedRequest](t, maker.send("GET", "/api/v1/requests?mine=1&state=pending_checker", nil, true))
	if len(own) != 1 || own[0].ID != request.ID || own[0].CanCheck {
		t.Fatalf("own proposal history has wrong visibility or eligibility: %+v", own)
	}
	ownQueue := decode[[]model.ListedRequest](t, maker.send("GET", "/api/v1/requests?state=pending_checker", nil, true))
	if len(ownQueue) != 0 {
		t.Fatalf("Maker saw their own proposal in the Checker queue: %+v", ownQueue)
	}
	otherDashboard := decode[model.Dashboard](t, otherMaker.send("GET", "/api/v1/dashboard", nil, true))
	if otherDashboard.Checker != 0 {
		t.Fatalf("maker saw a request that cannot be opened: %+v", otherDashboard)
	}
	expect(t, maker.send("POST", path+"/checker-decision", approval, true), 403)
	expect(t, signer.send("POST", path+"/signer-decision", approval, true), 404)
	expect(t, checker.send("POST", path+"/checker-decision", approval, false), 403)
	expect(t, checker.send("POST", path+"/checker-decision", approval, true), 200)
	expect(t, checkerOnly.send("GET", path, nil, true), 404)
	expect(t, checkerOnly.send("POST", path+"/checker-decision", approval, true), 404)
	queue := decode[[]model.ListedRequest](t, signer.send("GET", "/api/v1/requests?state=pending_signer", nil, true))
	if len(queue) != 1 || !queue[0].CanSign {
		t.Fatalf("signer queue did not identify actionable request: %+v", queue)
	}
	checkedBySelf := decode[[]model.ListedRequest](t, checker.send("GET", "/api/v1/requests?state=pending_signer", nil, true))
	if len(checkedBySelf) != 0 {
		t.Fatalf("a reviewer found their own Checker decision in the Signer queue: %+v", checkedBySelf)
	}
	expect(t, checker.send("POST", path+"/signer-decision", approval, true), 403)
	expect(t, maker.send("POST", path+"/signer-decision", approval, true), 403)
	before := decode[model.Dashboard](t, signer.send("GET", "/api/v1/dashboard", nil, true))
	if before.Total != 0 || before.Signer != 1 {
		t.Fatalf("unexpected dashboard before signature: %+v", before)
	}
	expect(t, checker.send("GET", "/requests/"+request.ID, nil, true), 200)
	expect(t, signer.send("GET", "/requests/"+request.ID, nil, true), 200)
	if _, err := db.Exec(`ALTER TABLE audit_events ADD CONSTRAINT test_reject_asset_event CHECK (action <> 'asset.created')`); err != nil {
		t.Fatal(err)
	}
	expect(t, signer.send("POST", path+"/signer-decision", approval, true), 500)
	rolledBack := decode[model.Review](t, signer.send("GET", path, nil, true))
	if rolledBack.State != model.PendingSigner || len(rolledBack.Decisions) != 1 || rolledBack.MakerName != "alice" || rolledBack.Decisions[0].ActorName != "brad" {
		t.Fatalf("signature was not rolled back: %+v", rolledBack)
	}
	expect(t, maker.send("GET", "/api/v1/assets/"+request.AssetID, nil, true), 404)
	if _, err := db.Exec("ALTER TABLE audit_events DROP CONSTRAINT test_reject_asset_event"); err != nil {
		t.Fatal(err)
	}
	var concurrent sync.WaitGroup
	statuses := make(chan int, 2)
	for range 2 {
		concurrent.Go(func() { statuses <- signer.send("POST", path+"/signer-decision", approval, true).Code })
	}
	concurrent.Wait()
	close(statuses)
	for code := range statuses {
		if code != 200 {
			t.Fatalf("concurrent retry returned HTTP %d", code)
		}
	}
	after := decode[model.Dashboard](t, admin.send("GET", "/api/v1/dashboard", nil, true))
	if after.Total != 1 || after.Signer != 0 || len(after.Categories) != 1 || after.Categories[0].Name != "IT equipment" {
		t.Fatalf("unexpected dashboard after signature: %+v", after)
	}
	expect(t, outsider.send("GET", "/api/v1/assets/"+request.AssetID, nil, true), 404)
	for _, c := range []*testClient{checkerOnly, signer, maker} {
		page := c.send("GET", "/assets/"+request.AssetID, nil, true)
		expect(t, page, 200)
		want := c == maker
		for _, label := range []string{"Propose update", "Propose removal"} {
			if strings.Contains(page.Body.String(), label) != want {
				t.Errorf("asset menu %q visibility should be %t", label, want)
			}
		}
	}
	requestEvents := decode[[]model.Event](t, admin.send("GET", "/api/v1/audit-events?request="+request.ID, nil, true))
	var signed, created int
	for _, e := range requestEvents {
		switch e.Action {
		case "approval.signed":
			signed++
		case "asset.created":
			created++
		}
	}
	if signed != 1 || created != 1 {
		t.Fatalf("wanted one signature and one asset event, got %d/%d", signed, created)
	}
	for _, url := range []string{"/", "/assets", "/assets/" + request.AssetID, "/requests", "/policy", "/users", "/users/" + checkerUser.ID, "/users/new", "/audit-events"} {
		expect(t, admin.send("GET", url, nil, true), 200)
	}
	expect(t, maker.send("GET", "/requests/new?operation=update&asset="+request.AssetID, nil, true), 200)
	fields.Location = "Bandung"
	first := submit(model.Submission{Operation: "update", AssetID: request.AssetID, Fields: fields, Version: 1})
	fields.Location = "Surabaya"
	stale := submit(model.Submission{Operation: "update", AssetID: request.AssetID, Fields: fields, Version: 1})
	for _, id := range []string{first.ID, stale.ID} {
		expect(t, checker.send("POST", "/api/v1/requests/"+id+"/checker-decision", approval, true), 200)
	}
	expect(t, signer.send("POST", "/api/v1/requests/"+first.ID+"/signer-decision", approval, true), 200)
	expect(t, signer.send("POST", "/api/v1/requests/"+stale.ID+"/signer-decision", approval, true), 409)
	inventory := decode[model.Asset](t, admin.send("GET", "/api/v1/assets/"+request.AssetID, nil, true))
	if inventory.Version != 2 || inventory.Location != "Bandung" {
		t.Fatalf("unexpected asset: %+v", inventory)
	}
	removal := submit(model.Submission{Operation: "delete", AssetID: request.AssetID, Version: 2})
	expect(t, checker.send("POST", "/api/v1/requests/"+removal.ID+"/checker-decision", approval, true), 200)
	expect(t, signer.send("POST", "/api/v1/requests/"+removal.ID+"/signer-decision", approval, true), 200)
	expect(t, admin.send("GET", "/api/v1/assets/"+request.AssetID, nil, true), 404)

	revoked := submit(model.Submission{Operation: "create", Fields: fields})
	expect(t, checker.send("POST", "/api/v1/requests/"+revoked.ID+"/checker-decision", approval, true), 200)
	expect(t, admin.send("PUT", "/api/v1/users/"+checkerUser.ID+"/roles", map[string][]string{"roles": {"Signer"}}, true), 204)
	expect(t, checker.send("GET", "/api/v1/dashboard", nil, true), 401)
	expect(t, signer.send("GET", "/api/v1/requests/"+revoked.ID, nil, true), 404)
	response := maker.send("GET", "/api/v1/requests/"+revoked.ID, nil, true)
	expect(t, response, 200)
	r := decode[model.Review](t, response)
	if r.State != model.Invalidated {
		t.Fatalf("revocation left request in state %s", r.State)
	}
}

func TestAccountPolicyAndAuditRetention(t *testing.T) {
	store, db := testDatabase(t)
	ctx := context.Background()
	if err := store.Bootstrap(ctx, "First company", "admin-first", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	if err := store.Bootstrap(ctx, "Second company", "admin-second", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	handler, err := New(store, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &testClient{handler: handler}
	admin.activate(t, "admin-first")
	p := decode[model.Policy](t, admin.send("GET", "/api/v1/policy", nil, true))
	if p.PasswordMonths != 3 {
		t.Fatalf("default password age = %d", p.PasswordMonths)
	}
	p.LoginLimit, p.RetentionDays, p.Blocked = 2, 30, "This fixture password is deliberately blocked"
	expect(t, admin.send("PUT", "/api/v1/policy", p, true), 204)
	expect(t, admin.send("PUT", "/api/v1/policy", p, true), 409)
	rec := admin.send("POST", "/api/v1/users", model.UserInput{
		Username: "employee", Name: "Employee", StaffRef: "staff-42", Roles: []string{"Maker"}, Password: fixtureTemporary,
	}, true)
	expect(t, rec, 201)
	employee := decode[model.User](t, rec)
	user := &testClient{handler: handler}
	user.login(t, "employee", fixtureTemporary, true)
	again := &testClient{handler: handler}
	expect(t, again.send("POST", "/api/v1/sessions", map[string]string{"username": "employee", "password": fixtureTemporary}, false), 401)
	expect(t, user.send("PUT", "/api/v1/password", map[string]string{"current_password": fixtureTemporary, "new_password": p.Blocked}, true), 400)
	expect(t, user.send("PUT", "/api/v1/password", map[string]string{"current_password": fixtureTemporary, "new_password": fixturePassword}, true), 204)
	user.login(t, "employee", fixturePassword, false)

	signIn := func(user, password string) *httptest.ResponseRecorder {
		return again.send("POST", "/api/v1/sessions", map[string]string{"username": user, "password": password}, false)
	}
	expect(t, signIn("employee", "wrong"), 401)
	expect(t, signIn("employee", "wrong"), 401)
	locked := signIn("employee", fixturePassword)
	unknown := signIn("absent-user", fixturePassword)
	expect(t, locked, 401)
	expect(t, unknown, 401)
	if locked.Body.String() != unknown.Body.String() {
		t.Fatal("sign-in revealed account state")
	}
	if _, err := db.Exec("UPDATE users SET lock_until=now()-interval '1 second' WHERE id=$1", employee.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, signIn("employee", fixturePassword), 201)
	if _, err := db.Exec("UPDATE users SET password_changed=now()-interval '4 months' WHERE id=$1", employee.ID); err != nil {
		t.Fatal(err)
	}
	expect(t, user.send("GET", "/api/v1/dashboard", nil, true), 403)
	expect(t, admin.send("POST", "/api/v1/users/"+employee.ID+"/recovery", map[string]string{"password": fixtureTemporary}, true), 204)
	expect(t, user.send("GET", "/api/v1/dashboard", nil, true), 401)
	user.activate(t, "employee")
	expect(t, admin.send("DELETE", "/api/v1/users/"+employee.ID, nil, true), 204)
	expect(t, user.send("GET", "/api/v1/dashboard", nil, true), 401)

	for _, tc := range []struct {
		user, action string
		days         int
	}{
		{"admin-first", "test.old", 31}, {"admin-first", "test.recent", 29}, {"admin-second", "test.other", 31},
	} {
		if _, err := db.Exec(`INSERT INTO audit_events(company_id,actor_id,resource_type,resource_id,action,outcome,at)
			SELECT company_id,id,'user',id,$2,'success',now()-make_interval(days=>$3) FROM users WHERE username=$1`, tc.user, tc.action, tc.days); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RetainAudit(ctx); err != nil {
		t.Fatal(err)
	}
	var old, recent, other int
	err = db.QueryRow(`SELECT count(*) FILTER (WHERE action='test.old'),count(*) FILTER (WHERE action='test.recent'),
		count(*) FILTER (WHERE action='test.other') FROM audit_events`).Scan(&old, &recent, &other)
	if err != nil || old != 0 || recent != 1 || other != 1 {
		t.Fatalf("unexpected audit retention counts %d/%d/%d: %v", old, recent, other, err)
	}
	events := decode[[]model.Event](t, admin.send("GET", "/api/v1/audit-events?action=audit.purged", nil, true))
	if len(events) != 1 || events[0].ActorID != "service:retention" || events[0].Detail["count"] != float64(1) {
		t.Fatalf("unexpected purge record: %+v", events)
	}
}
