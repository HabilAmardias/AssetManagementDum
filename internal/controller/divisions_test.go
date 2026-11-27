package controller

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"assetregister/internal/model"
	"golang.org/x/crypto/argon2"
)

func TestDivisionIsolationAndReassignment(t *testing.T) {
	store, _ := testDatabase(t)
	if err := store.Bootstrap(context.Background(), "Example Company", "division-admin", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	if err := store.Bootstrap(context.Background(), "Other Company", "outside-admin", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	h, err := New(store, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &testClient{handler: h}
	admin.activate(t, "division-admin")
	outside := &testClient{handler: h}
	outside.activate(t, "outside-admin")
	defaults := decode[[]model.Division](t, admin.send("GET", "/api/v1/divisions", nil, true))
	if len(defaults) != 1 || !defaults[0].IsDefault || defaults[0].Name != "General" {
		t.Fatalf("unexpected bootstrap divisions: %+v", defaults)
	}
	createDivision := func(c *testClient, name string) model.Division {
		t.Helper()
		response := c.send("POST", "/api/v1/divisions", map[string]string{"name": name}, true)
		expect(t, response, 201)
		return decode[model.Division](t, response)
	}
	hc, it := createDivision(admin, "HC"), createDivision(admin, "IT")
	external := createDivision(outside, "External")
	expect(t, admin.send("POST", "/api/v1/divisions", map[string]string{"name": " hc "}, true), 409)
	expect(t, admin.send("PUT", "/api/v1/divisions/"+external.ID, map[string]string{"name": "Wrong company"}, true), 404)
	expect(t, admin.send("PUT", "/api/v1/divisions/"+it.ID, map[string]string{"name": "IT Operations"}, true), 200)
	page := admin.send("GET", "/divisions", nil, true)
	expect(t, page, 200)
	if !strings.Contains(page.Body.String(), "IT Operations") || !strings.Contains(page.Body.String(), "Create division") {
		t.Fatal("division management page did not render the saved name and form")
	}
	provision := func(name, role, division string) (*testClient, model.User) {
		t.Helper()
		input := model.UserInput{Username: name, Name: name, StaffRef: "division-" + name, Roles: []string{role}, DivisionID: division, Password: fixtureTemporary}
		response := admin.send("POST", "/api/v1/users", input, true)
		expect(t, response, 201)
		user := decode[model.User](t, response)
		c := &testClient{handler: h}
		c.activate(t, name)
		if user.DivisionID != division {
			t.Fatalf("created user in %q, want %q", user.DivisionID, division)
		}
		return c, user
	}
	hMaker, hm := provision("hc-maker", "Maker", hc.ID)
	hCheck, hcUser := provision("hc-checker", "Checker", hc.ID)
	hSign, _ := provision("hc-signer", "Signer", hc.ID)
	iMaker, _ := provision("it-maker", "Maker", it.ID)
	iCheck, _ := provision("it-checker", "Checker", it.ID)
	iSign, _ := provision("it-signer", "Signer", it.ID)
	expect(t, hMaker.send("GET", "/api/v1/divisions", nil, true), 403)
	expect(t, admin.send("PUT", "/api/v1/users/"+hm.ID+"/division", map[string]string{"division_id": external.ID}, true), 404)
	if page := hMaker.send("GET", "/", nil, true); page.Code != 200 || !strings.Contains(page.Body.String(), "your division") || !strings.Contains(page.Body.String(), "HC") {
		t.Fatalf("division dashboard did not render: %d", page.Code)
	}

	fields := model.Fields{Tag: "DEV-01", Name: "Laptop", Category: "Equipment", Status: "In use", Location: "HQ"}
	submit := func(c *testClient, in model.Submission) model.Request {
		t.Helper()
		response := c.send("POST", "/api/v1/requests", in, true)
		expect(t, response, 201)
		return decode[model.Request](t, response)
	}
	propose := func(c *testClient) model.Request {
		return submit(c, model.Submission{Operation: "create", Fields: fields})
	}
	first, second := propose(hMaker), propose(iMaker)
	if first.DivisionID != hc.ID || second.DivisionID != it.ID {
		t.Fatalf("requests were not bound to the session divisions")
	}
	decodeQueue := func(c *testClient, state string) []model.ListedRequest {
		t.Helper()
		response := c.send("GET", "/api/v1/requests?state="+state, nil, true)
		expect(t, response, 200)
		return decode[[]model.ListedRequest](t, response)
	}
	if q := decodeQueue(hCheck, model.PendingChecker); len(q) != 1 || q[0].ID != first.ID {
		t.Fatalf("HC Checker queue leaked another division: %+v", q)
	}
	approve := map[string]string{"decision": "approve"}
	firstPath, secondPath := "/api/v1/requests/"+first.ID, "/api/v1/requests/"+second.ID
	expect(t, iCheck.send("GET", firstPath, nil, true), 404)
	expect(t, iCheck.send("POST", firstPath+"/checker-decision", approve, true), 404)
	expect(t, hCheck.send("POST", firstPath+"/checker-decision", approve, true), 200)
	expect(t, iCheck.send("POST", secondPath+"/checker-decision", approve, true), 200)
	expect(t, iSign.send("GET", firstPath, nil, true), 404)
	expect(t, iSign.send("POST", firstPath+"/signer-decision", approve, true), 404)
	if q := decodeQueue(hSign, model.PendingSigner); len(q) != 1 || q[0].ID != first.ID {
		t.Fatalf("HC Signer queue leaked another division: %+v", q)
	}
	dash := decode[model.Dashboard](t, hSign.send("GET", "/api/v1/dashboard", nil, true))
	if dash.Signer != 1 || dash.DivisionID != hc.ID {
		t.Fatalf("incorrect division dashboard: %+v", dash)
	}
	expect(t, hSign.send("POST", firstPath+"/signer-decision", approve, true), 200)
	expect(t, iSign.send("POST", secondPath+"/signer-decision", approve, true), 200)
	expect(t, iMaker.send("GET", "/api/v1/assets/"+first.AssetID, nil, true), 404)
	expect(t, admin.send("GET", "/api/v1/assets/"+first.AssetID, nil, true), 404)
	expect(t, iMaker.send("GET", "/assets/"+first.AssetID, nil, true), 404)
	for _, op := range []string{"update", "delete"} {
		in := model.Submission{Operation: op, AssetID: first.AssetID, Fields: fields, Version: 1}
		expect(t, iMaker.send("POST", "/api/v1/requests", in, true), 404)
	}
	hAssets := decode[[]model.Asset](t, hMaker.send("GET", "/api/v1/assets", nil, true))
	if len(hAssets) != 1 || hAssets[0].ID != first.AssetID || hAssets[0].DivisionID != hc.ID {
		t.Fatalf("HC inventory has wrong records: %+v", hAssets)
	}

	fields.Location = "HC Office"
	pending := submit(hMaker, model.Submission{Operation: "update", AssetID: first.AssetID, Fields: fields, Version: 1})
	expect(t, hCheck.send("POST", "/api/v1/requests/"+pending.ID+"/checker-decision", approve, true), 200)
	expect(t, admin.send("PUT", "/api/v1/users/"+hcUser.ID+"/division", map[string]string{"division_id": it.ID}, true), 204)
	expect(t, hCheck.send("GET", "/api/v1/dashboard", nil, true), 401)
	invalidated := hMaker.send("GET", "/api/v1/requests/"+pending.ID, nil, true)
	expect(t, invalidated, 200)
	if review := decode[model.Review](t, invalidated); review.State != model.Invalidated || !strings.Contains(review.Reason, "another division") {
		t.Fatalf("reassignment left pending request: %+v", review)
	}
	events := decode[[]model.Event](t, admin.send("GET", "/api/v1/audit-events?division="+hc.ID+"&request="+first.ID, nil, true))
	if len(events) < 4 {
		t.Fatalf("missing division audit events: %+v", events)
	}
	for _, event := range events {
		if event.DivisionID != hc.ID || event.DivisionName != "HC" {
			t.Fatalf("audit filter leaked another division: %+v", event)
		}
	}
}

func TestDivisionMigrationPreservesCheckedProposal(t *testing.T) {
	before := model.Fields{Tag: "IT-50", Name: "Legacy laptop", Category: "IT", Status: "In use", Location: "Old desk"}
	after := before
	after.Location = "New desk"
	legacy := model.Proposal{ID: "old-request", CompanyID: "old-company", AssetID: "old-asset", MakerID: "old-maker", Operation: "update", BaseVersion: 3, Before: before, After: after}
	data, _ := json.Marshal(legacy)
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	store, db := testDatabaseWithSetup(t, func(db *sql.DB) {
		initial, err := os.ReadFile("../model/migrations/001_initial.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(initial)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE schema_migrations (name text PRIMARY KEY);
			INSERT INTO schema_migrations VALUES ('migrations/001_initial.sql');
			INSERT INTO companies(id,name) VALUES ('old-company','Legacy Company');`); err != nil {
			t.Fatal(err)
		}
		salt := []byte("a fixtures salt!")
		verifier := append(salt, argon2.IDKey([]byte(fixturePassword), salt, 2, 19*1024, 1, 32)...)
		for id, role := range map[string]model.Role{"old-maker": model.Maker, "old-checker": model.Checker, "old-signer": model.Signer} {
			if _, err := db.Exec(`INSERT INTO users(id,company_id,username,name,staff_ref,roles,verifier,password_changed,force_change)
				VALUES($1,'old-company',$1,$1,$1,$2,$3,now(),false)`, id, role, verifier); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`INSERT INTO assets(id,company_id,tag,name,category,status,location,version)
			VALUES('old-asset','old-company',$1,$2,$3,$4,$5,3)`, before.Tag, before.Name, before.Category, before.Status, before.Location); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO requests(id,company_id,asset_id,maker_id,operation,base_version,before_data,after_data,digest,state,submitted_at)
			VALUES('old-request','old-company','old-asset','old-maker','update',3,$1,$2,$3,'pending_signer',now())`, before, after, hash); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO decisions(company_id,request_id,stage,actor_id,decision,digest,reason,result_state,decided_at)
			VALUES('old-company','old-request','checker','old-checker','approve',$1,'','pending_signer',now())`, hash); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO audit_events(company_id,actor_id,resource_type,resource_id,action,outcome,at,request_id,asset_id)
			VALUES('old-company','old-checker','request','old-request','approval.checked','success',now(),'old-request','old-asset')`); err != nil {
			t.Fatal(err)
		}
	})
	h, err := New(store, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	signer := &testClient{handler: h}
	signer.login(t, "old-signer", fixturePassword, false)
	response := signer.send("GET", "/api/v1/requests/old-request", nil, true)
	expect(t, response, 200)
	pending := decode[model.Review](t, response)
	if pending.DivisionID == "" || !pending.CanSign || pending.Digest != hash || len(pending.Decisions) != 1 {
		t.Fatalf("migration changed the checked proposal: %+v", pending)
	}
	expect(t, signer.send("POST", "/api/v1/requests/old-request/signer-decision", map[string]string{"decision": "approve"}, true), 200)
	asset := decode[model.Asset](t, signer.send("GET", "/api/v1/assets/old-asset", nil, true))
	if asset.Version != 4 || asset.Location != "New desk" || asset.DivisionID != pending.DivisionID {
		t.Fatalf("legacy proposal did not apply correctly: %+v", asset)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM audit_events WHERE request_id='old-request' AND division_id=$1", pending.DivisionID).Scan(&count); err != nil || count != 3 {
		t.Fatalf("legacy audit was not preserved: count=%d err=%v", count, err)
	}
}
