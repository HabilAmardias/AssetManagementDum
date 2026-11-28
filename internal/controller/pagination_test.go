package controller

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"assetregister/internal/model"
)

func paginationLink(t *testing.T, response *httptest.ResponseRecorder, rel string) string {
	t.Helper()
	suffix := ">; rel=" + `"` + rel + `"`
	for _, link := range strings.Split(response.Header().Get("Link"), ", ") {
		if strings.HasPrefix(link, "<") && strings.HasSuffix(link, suffix) {
			return strings.TrimSuffix(link[1:], suffix)
		}
	}
	t.Fatalf("missing %s link in %q", rel, response.Header().Get("Link"))
	return ""
}

func TestListPagination(t *testing.T) {
	store, db := testDatabase(t)
	ctx := context.Background()
	for name, username := range map[string]string{"Paging company": "paging-admin", "Other company": "other-paging-admin"} {
		if err := store.Bootstrap(ctx, name, username, fixtureTemporary); err != nil {
			t.Fatal(err)
		}
	}
	statements := []string{
		`UPDATE users SET roles=roles | 2 WHERE username='paging-admin'`,
		`INSERT INTO divisions (id,company_id,name)
			SELECT 'division-'||n, company_id, 'Division '||lpad(n::text,2,'0')
			FROM users CROSS JOIN generate_series(1,50) n WHERE username='paging-admin'`,
		`INSERT INTO users (id,company_id,division_id,username,name,staff_ref,roles,verifier,password_changed)
			SELECT 'paging-user-'||n,company_id,division_id,'paging-user-'||lpad(n::text,2,'0'),
			       'Paging user '||lpad(n::text,2,'0'),'paging-staff-'||n,1,verifier,now()
			FROM users CROSS JOIN generate_series(1,50) n WHERE username='paging-admin'`,
		`INSERT INTO assets (id,company_id,division_id,tag,name,category,status,location,version)
			SELECT username||'-asset-'||n,company_id,division_id,'TAG-'||n,'Page Item '||lpad(n::text,3,'0'),
			       CASE WHEN n<=51 THEN 'Pagination' ELSE 'Category '||lpad(n::text,3,'0') END,
			       'In use',CASE WHEN n<=50 THEN 'Batch A' ELSE 'Batch B' END,1
			FROM users CROSS JOIN generate_series(1,102) n WHERE username IN ('paging-admin','other-paging-admin')`,
		`INSERT INTO assets (id,company_id,division_id,tag,name,category,status,location,version)
			SELECT 'division-only',company_id,'division-1','TAG-OTHER','Page Item Outside','Pagination','In use','Batch A',1
			FROM users WHERE username='paging-admin'`,
		`INSERT INTO requests (id,company_id,division_id,asset_id,maker_id,operation,base_version,before_data,after_data,digest,state,submitted_at)
			SELECT 'proposal-'||lpad(n::text,2,'0'),company_id,division_id,'staged-'||n,id,'create',0,'{}',
			       jsonb_build_object('name','Page proposal '||n),'fixture','pending_checker',now()
			FROM users CROSS JOIN generate_series(1,51) n WHERE username='paging-user-01'`,
		`INSERT INTO audit_events (company_id,division_id,actor_id,resource_type,resource_id,action,outcome,at)
			SELECT company_id,division_id,id,'asset','resource-'||n,'pagination.fixture','success',now()
			FROM users CROSS JOIN generate_series(1,101) n WHERE username IN ('paging-admin','other-paging-admin')`,
	}
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	h, err := New(store, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &testClient{handler: h}
	admin.activate(t, "paging-admin")
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := admin.send("GET", path, nil, false)
		expect(t, rec, 200)
		return rec
	}

	assetPath := "/api/v1/assets?category=Pagination&q=Page+Item&status=In+use"
	assets := get(assetPath)
	assetNext := paginationLink(t, assets, "next")
	if got := len(decode[[]model.Asset](t, assets)); got != 50 {
		t.Fatalf("asset page 1 length = %d", got)
	}
	if assetNext != "/api/v1/assets?category=Pagination&page=2&q=Page+Item&status=In+use" {
		t.Fatalf("asset filters were not preserved in %q", assetNext)
	}
	secondAssets := get(assetNext)
	remainder := decode[[]model.Asset](t, secondAssets)
	if len(remainder) != 1 || remainder[0].Name != "Page Item 051" ||
		strings.Contains(secondAssets.Header().Get("Link"), `rel="next"`) {
		t.Fatalf("unexpected final asset page: %v, %q", remainder, secondAssets.Header().Get("Link"))
	}
	exact := get("/api/v1/assets?q=Batch+A&category=Pagination")
	if len(decode[[]model.Asset](t, exact)) != 50 || exact.Header().Get("Link") != "" {
		t.Fatalf("exactly full last page has a navigation link: %q", exact.Header().Get("Link"))
	}
	outOfRange := get(assetPath + "&page=99999999")
	if len(decode[[]model.Asset](t, outOfRange)) != 0 || !strings.Contains(paginationLink(t, outOfRange, "first"), "page=1") {
		t.Fatal("an empty out-of-range page lacks a route back to the first page")
	}

	for _, item := range []struct{ path, finalRecord string }{
		{"/api/v1/requests?state=pending_checker", "Page proposal 1"},
		{"/api/v1/users", "Paging user 50"},
		{"/api/v1/divisions", "Division 50"},
	} {
		next := paginationLink(t, get(item.path), "next")
		final := get(next)
		if !strings.Contains(final.Body.String(), item.finalRecord+`"`) ||
			strings.Contains(final.Header().Get("Link"), `rel="next"`) {
			t.Fatalf("unexpected last page for %s: %s", item.path, final.Body.String())
		}
		if !strings.Contains(paginationLink(t, final, "prev"), "page=1") {
			t.Fatalf("no previous page for %s", item.path)
		}
	}
	if form := get("/users/new").Body.String(); !strings.Contains(form, ">Division 50</option>") {
		t.Fatal("the last division is missing from the assignment form")
	}

	dash := get("/api/v1/dashboard")
	before := decode[model.Dashboard](t, dash)
	after := decode[model.Dashboard](t, get(paginationLink(t, dash, "next")))
	if len(before.Categories) != 50 || len(after.Categories) != 2 || after.Total != 102 ||
		len(after.Statuses) != 1 || after.Statuses[0].Total != 102 {
		t.Fatalf("invalid dashboard category page or totals: %+v", after)
	}
	web := get("/?category_page=2&request_page=2").Body.String()
	for _, fragment := range []string{
		`aria-label="Asset category pages"`, `href="/?category_page=3&amp;request_page=2"`,
		`aria-label="Recent request pages"`, `href="/?category_page=2&amp;request_page=3"`,
	} {
		if !strings.Contains(web, fragment) {
			t.Errorf("independent dashboard pagers missing %s", fragment)
		}
	}

	audit := get("/api/v1/audit-events?action=pagination.fixture")
	older := get(paginationLink(t, audit, "next"))
	oldest := get(paginationLink(t, older, "next"))
	firstEvents := decode[[]model.Event](t, audit)
	middleEvents := decode[[]model.Event](t, older)
	endEvents := decode[[]model.Event](t, oldest)
	if len(firstEvents) != 50 || len(middleEvents) != 50 || len(endEvents) != 1 ||
		firstEvents[49].ID <= middleEvents[0].ID || middleEvents[49].ID <= endEvents[0].ID ||
		strings.Contains(oldest.Header().Get("Link"), `rel="next"`) {
		t.Fatal("audit pages overlap, contain unexpected records, or exceed their range")
	}
	newer := get(paginationLink(t, oldest, "prev"))
	if !reflect.DeepEqual(decode[[]model.Event](t, newer), middleEvents) ||
		!reflect.DeepEqual(decode[[]model.Event](t, get(paginationLink(t, newer, "prev"))), firstEvents) {
		t.Fatal("newer audit links do not recover the adjacent page")
	}
	expect(t, admin.send("GET", "/api/v1/audit-events?before=10&after=1", nil, false), 400)
}
