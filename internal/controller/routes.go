package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"assetregister/internal/model"
	"assetregister/internal/view"
)

func (a *App) routes() {
	a.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.store.Ping(r.Context()); err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	a.route("GET /login", false, false, "", "", a.loginPage)
	a.route("POST /login", false, false, "", "", a.login)
	a.route("POST /api/v1/sessions", false, false, "", "", a.login)
	a.route("GET /api/v1/sessions/current", true, true, "", "", a.current)
	a.route("POST /logout", true, true, "", "", a.logout)
	a.route("DELETE /api/v1/sessions/current", true, true, "", "", a.logout)
	a.route("GET /password", true, true, "", "", a.passwordPage)
	a.route("POST /password", true, true, "", "", a.password)
	a.route("PUT /api/v1/password", true, true, "", "", a.password)

	a.route("GET /{$}", true, false, "", "", a.dashboard)
	a.route("GET /api/v1/dashboard", true, false, "", "", a.dashboard)
	a.readPair("/assets", a.assets)
	a.readPair("/assets/{id}", a.asset)
	a.readPair("/requests", a.requests)
	a.readPair("/requests/{id}", a.review)
	a.route("GET /requests/new", true, false, "", "", a.proposalForm)
	a.writePair("POST", "/requests", "request", "request.submit_denied", a.submit)
	a.writePair("POST", "/requests/{id}/checker-decision", "request", "approval.check_denied", a.decide("checker"))
	a.writePair("POST", "/requests/{id}/signer-decision", "request", "approval.sign_denied", a.decide("signer"))

	a.readPair("/users", a.users)
	a.readPair("/users/{id}", a.user)
	a.route("GET /users/new", true, false, "", "", a.userForm)
	a.writePair("POST", "/users", "user", "user.create_denied", a.createUser)
	a.route("POST /users/{id}/details", true, false, "user", "user.update_denied", a.updateUser)
	a.route("PUT /api/v1/users/{id}", true, false, "user", "user.update_denied", a.updateUser)
	a.writePair("PUT", "/users/{id}/roles", "user", "user.roles_denied", a.roles)
	a.writePair("PUT", "/users/{id}/division", "user", "user.division_denied", a.moveUser)
	a.writePair("POST", "/users/{id}/recovery", "user", "auth.recovery_denied", a.recovery)
	a.route("POST /users/{id}/delete", true, false, "user", "user.delete_denied", a.deleteUser)
	a.route("DELETE /api/v1/users/{id}", true, false, "user", "user.delete_denied", a.deleteUser)
	a.readPair("/policy", a.policy)
	a.readPair("/divisions", a.divisions)
	a.writePair("POST", "/divisions", "division", "division.create_denied", a.saveDivision)
	a.writePair("PUT", "/divisions/{id}", "division", "division.update_denied", a.saveDivision)
	a.writePair("PUT", "/policy", "company", "policy.update_denied", a.setPolicy)
	a.readPair("/audit-events", a.audit)
}

func (a *App) readPair(path string, fn endpoint) {
	a.route("GET "+path, true, false, "", "", fn)
	a.route("GET /api/v1"+path, true, false, "", "", fn)
}

func (a *App) writePair(method, path, kind, action string, fn endpoint) {
	a.route("POST "+path, true, false, kind, action, fn)
	a.route(method+" /api/v1"+path, true, false, kind, action, fn)
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request, _ model.Actor, _ string) error {
	if cookie, err := r.Cookie(a.cookieName()); err == nil {
		if session, err := a.store.Session(r.Context(), cookie.Value); err == nil {
			destination := "/"
			if session.ResetOnly {
				destination = "/password"
			}
			http.Redirect(w, r, destination, http.StatusSeeOther)
			return nil
		}
	}
	v := view.Page{Page: "login", Title: "Sign in"}
	if r.URL.Query().Get("changed") == "1" {
		v.Notice = "Password updated. Sign in with your new password."
	} else if r.URL.Query().Get("moved") == "1" {
		v.Notice = "Division assignment saved. Sign in to your new division."
	}
	a.screen.Render(w, v, 200)
	return nil
}

func (a *App) login(w http.ResponseWriter, r *http.Request, _ model.Actor, _ string) error {
	if !a.limits.allow(a.source(r), time.Now()) {
		w.Header().Set("Retry-After", "60")
		return &model.Problem{Status: 429, Message: "Too many sign-in attempts. Try again in a minute."}
	}
	in := struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{}
	if api(r) {
		if err := readJSON(r, &in); err != nil {
			return err
		}
	} else {
		in.Username, in.Password = r.PostForm.Get("username"), r.PostForm.Get("password")
	}
	select {
	case a.loginSlots <- struct{}{}:
		defer func() { <-a.loginSlots }()
	default:
		w.Header().Set("Retry-After", "2")
		return &model.Problem{Status: 429, Message: "Sign-in is busy. Try again shortly."}
	}
	login, err := a.store.Login(r.Context(), in.Username, in.Password)
	if err != nil {
		if errors.Is(err, model.ErrLogin) {
			a.log.Warn("sign-in rejected", "authentication", "password", "source", a.source(r))
		}
		return err
	}
	a.setCookie(w, login.Token, login.ResetOnly)
	destination := "/"
	if login.ResetOnly {
		destination = "/password"
	}
	a.changed(w, r, 201, map[string]any{"csrf_token": csrfFor(login.Token), "reset_only": login.ResetOnly}, destination)
	return nil
}

func (a *App) current(w http.ResponseWriter, _ *http.Request, actor model.Actor, csrf string) error {
	writeJSON(w, 200, map[string]any{"user": actor, "roles": actor.Roles.Names(), "csrf_token": csrf})
	return nil
}

func (a *App) logout(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	if err := a.store.Logout(r.Context(), actor); err != nil {
		return err
	}
	a.log.Info("session ended", "actor_id", actor.ID)
	a.setCookie(w, "", false)
	a.changed(w, r, 204, nil, "/login")
	return nil
}

func (a *App) passwordPage(w http.ResponseWriter, _ *http.Request, actor model.Actor, csrf string) error {
	a.screen.Render(w, view.Page{Page: "password", Title: "Change password", Actor: actor, CSRF: csrf}, 200)
	return nil
}

func (a *App) password(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	in := struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}{}
	if api(r) {
		if err := readJSON(r, &in); err != nil {
			return err
		}
	} else {
		in.Current, in.New = r.PostForm.Get("current_password"), r.PostForm.Get("new_password")
		if in.New != r.PostForm.Get("confirm") {
			return &model.Problem{Status: 400, Message: "The new passwords do not match."}
		}
	}
	if err := a.store.ChangePassword(r.Context(), actor, in.Current, in.New); err != nil {
		return err
	}
	a.setCookie(w, "", false)
	a.changed(w, r, 204, nil, "/login?changed=1")
	return nil
}

func (a *App) dashboard(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	q := r.URL.Query()
	categorySize := previewSize
	if api(r) {
		categorySize = listSize
	}
	categoryNumber := pageNumber(q, "category_page")
	d, err := a.store.Dashboard(r.Context(), actor, (categoryNumber-1)*categorySize, categorySize+1)
	if err != nil {
		return err
	}
	categories, categoryPager := paginate(r, "category_page", "Asset category pages", categorySize, d.Categories)
	d.Categories = categories
	writePageLinks(w, r, categoryPager)
	if api(r) {
		writeJSON(w, 200, d)
		return nil
	}
	requestNumber := pageNumber(q, "request_page")
	requests, err := a.store.Requests(r.Context(), actor, "", false, (requestNumber-1)*previewSize, previewSize+1)
	if err != nil {
		return err
	}
	recent, requestPager := paginate(r, "request_page", "Recent request pages", previewSize, requests)
	pageData := struct {
		Summary                     model.Dashboard
		Recent                      []model.ListedRequest
		CategoryPager, RequestPager view.Pagination
	}{d, recent, categoryPager, requestPager}
	a.success(w, r, view.Page{Page: "dashboard", Title: "Dashboard", Subtitle: "A snapshot of your division’s asset inventory and approvals.", Active: "dashboard", Actor: actor, CSRF: csrf, Data: pageData}, d)
	return nil
}

func (a *App) assets(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	q := r.URL.Query()
	f := model.AssetFilter{Query: q.Get("q"), Category: q.Get("category"), Status: q.Get("status"),
		Offset: (pageNumber(q, "page") - 1) * listSize, Limit: listSize + 1}
	records, err := a.store.Assets(r.Context(), actor, f)
	if err != nil {
		return err
	}
	records, pager := paginate(r, "page", "Asset register pages", listSize, records)
	writePageLinks(w, r, pager)
	pageData := struct {
		Items    []model.Asset
		Filter   model.AssetFilter
		Statuses []string
		Pager    view.Pagination
	}{records, f, model.Statuses, pager}
	a.success(w, r, view.Page{Page: "assets", Title: "Asset register", Subtitle: "Browse approved asset records in your division.", Active: "assets", Actor: actor, CSRF: csrf, Data: pageData}, records)
	return nil
}

func (a *App) asset(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	record, err := a.store.Asset(r.Context(), actor, r.PathValue("id"))
	if err != nil {
		return err
	}
	a.success(w, r, view.Page{Page: "asset", Title: record.Name, Subtitle: record.Tag, Active: "assets", Actor: actor, CSRF: csrf, Data: record}, record)
	return nil
}

func (a *App) requests(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	q := r.URL.Query()
	state, own := q.Get("state"), q.Get("mine") == "1"
	items, err := a.store.Requests(r.Context(), actor, state, own, (pageNumber(q, "page")-1)*listSize, listSize+1)
	if err != nil {
		return err
	}
	items, pager := paginate(r, "page", "Proposal pages", listSize, items)
	writePageLinks(w, r, pager)
	pageData := struct {
		Items []model.ListedRequest
		Own   bool
		Pager view.Pagination
	}{items, own, pager}
	title, subtitle, active := "Request activity", "Follow proposed asset changes you can access.", "requests"
	switch {
	case own || actor.Roles == model.Maker:
		title, subtitle, active = "My proposals", "Track the status of the requests you submitted.", "my-proposals"
	case state == model.PendingChecker:
		title, subtitle, active = "Checker queue", "Review proposals awaiting your Checker decision.", "checker-queue"
	case state == model.PendingSigner:
		title, subtitle, active = "Signer queue", "Review checked proposals awaiting your Signer decision.", "signer-queue"
	}
	a.success(w, r, view.Page{Page: "requests", Title: title, Subtitle: subtitle, Active: active, Actor: actor, CSRF: csrf, Data: pageData}, items)
	return nil
}

func (a *App) review(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	review, err := a.store.Review(r.Context(), actor, r.PathValue("id"))
	if err != nil {
		return err
	}
	active := "requests"
	switch {
	case review.CanCheck:
		active = "checker-queue"
	case review.CanSign:
		active = "signer-queue"
	case review.MakerID == actor.ID:
		active = "my-proposals"
	}
	a.success(w, r, view.Page{Page: "review", Title: "View proposal", Subtitle: "Compare the recorded values with the proposal.", Active: active, Actor: actor, CSRF: csrf, Data: review}, review)
	return nil
}

func (a *App) proposalForm(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	if !actor.Roles.Has(model.Maker) {
		return model.ErrForbidden
	}
	op := r.URL.Query().Get("operation")
	fields := model.Asset{Fields: model.Fields{Status: "In use"}}
	switch op {
	case "", "create":
		op = "create"
	case "update", "delete":
		record, err := a.store.Asset(r.Context(), actor, r.URL.Query().Get("asset"))
		if err != nil {
			return err
		}
		fields = record
	default:
		return model.ErrMissing
	}
	pageData := struct {
		Operation string
		Asset     model.Asset
		Statuses  []string
	}{op, fields, model.Statuses}
	a.success(w, r, view.Page{Page: "proposal", Title: strings.ToUpper(op[:1]) + op[1:] + " proposal", Subtitle: "A Checker and Signer must approve this change before it is applied.", Active: "requests", Actor: actor, CSRF: csrf, Data: pageData}, nil)
	return nil
}

func (a *App) submit(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	var in model.Submission
	if api(r) {
		if err := readJSON(r, &in); err != nil {
			return err
		}
	} else {
		f := r.PostForm
		in = model.Submission{Operation: f.Get("operation"), AssetID: f.Get("asset_id"), Version: intValue(f.Get("version")), Fields: model.Fields{
			Tag: f.Get("tag"), Name: f.Get("name"), Category: f.Get("category"), Status: f.Get("status"), Location: f.Get("location")}}
	}
	req, err := a.store.Submit(r.Context(), actor, in)
	if err != nil {
		return err
	}
	if api(r) {
		w.Header().Set("Location", "/api/v1/requests/"+req.ID)
	}
	a.changed(w, r, 201, req, "/requests/"+req.ID+"?saved=1")
	return nil
}

func (a *App) decide(stage string) endpoint {
	return func(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
		in := struct {
			Choice string `json:"decision"`
			Reason string `json:"reason"`
		}{}
		if api(r) {
			if err := readJSON(r, &in); err != nil {
				return err
			}
		} else {
			in.Choice, in.Reason = r.PostForm.Get("decision"), r.PostForm.Get("reason")
		}
		result, err := a.store.Decide(r.Context(), actor, r.PathValue("id"), stage, in.Choice, in.Reason)
		if err != nil {
			return err
		}
		a.changed(w, r, 200, result, "/requests/"+r.PathValue("id")+"?saved=1")
		return nil
	}
}

func (a *App) users(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	items, err := a.store.Users(r.Context(), actor, (pageNumber(r.URL.Query(), "page")-1)*listSize, listSize+1)
	if err != nil {
		return err
	}
	items, pager := paginate(r, "page", "User pages", listSize, items)
	writePageLinks(w, r, pager)
	pageData := struct {
		Items []model.User
		Pager view.Pagination
	}{items, pager}
	a.success(w, r, view.Page{Page: "users", Title: "User management", Subtitle: "Provision accounts and manage who can take each approval stage.", Active: "users", Actor: actor, CSRF: csrf, Data: pageData}, items)
	return nil
}

func (a *App) user(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	u, err := a.store.User(r.Context(), actor, r.PathValue("id"))
	if err != nil {
		return err
	}
	if api(r) {
		writeJSON(w, 200, u)
		return nil
	}
	divisions, err := a.store.DivisionOptions(r.Context(), actor)
	if err != nil {
		return err
	}
	pageData := struct {
		User      model.User
		Roles     []string
		Divisions []model.Division
	}{u, model.RoleNames, divisions}
	a.success(w, r, view.Page{Page: "user", Title: u.Name, Subtitle: "@" + u.Username + " · User settings", Active: "users", Actor: actor, CSRF: csrf, Data: pageData}, u)
	return nil
}

func (a *App) userForm(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	divisions, err := a.store.DivisionOptions(r.Context(), actor)
	if err != nil {
		return err
	}
	pageData := struct {
		Roles     []string
		Divisions []model.Division
	}{model.RoleNames, divisions}
	a.success(w, r, view.Page{Page: "new-user", Title: "Create user", Subtitle: "Verify the staff identity before provisioning the account.", Active: "users", Actor: actor, CSRF: csrf, Data: pageData}, nil)
	return nil
}

func parseUser(r *http.Request) (model.UserInput, error) {
	var in model.UserInput
	if api(r) {
		err := readJSON(r, &in)
		return in, err
	}
	f := r.PostForm
	return model.UserInput{Username: f.Get("username"), Name: f.Get("name"), StaffRef: f.Get("staff_ref"), Roles: f["roles"], Password: f.Get("password"), DivisionID: f.Get("division_id")}, nil
}

func (a *App) createUser(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	in, err := parseUser(r)
	if err != nil {
		return err
	}
	u, err := a.store.CreateUser(r.Context(), actor, in)
	if err != nil {
		return err
	}
	a.changed(w, r, 201, u, "/users/"+u.ID+"?saved=1")
	return nil
}

func (a *App) updateUser(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	in, err := parseUser(r)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if err := a.store.UpdateUser(r.Context(), actor, id, in); err != nil {
		return err
	}
	a.changed(w, r, 204, nil, "/users/"+id+"?saved=1")
	return nil
}

func (a *App) roles(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	in, err := parseUser(r)
	if err != nil {
		return err
	}
	if api(r) && in.Roles == nil {
		return &model.Problem{Status: 400, Message: "Specify the new role list. Use an empty array to remove all roles."}
	}
	roles, err := model.ParseRoles(in.Roles)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if err := a.store.ChangeRoles(r.Context(), actor, id, roles); err != nil {
		return err
	}
	a.changed(w, r, 204, nil, "/users/"+id+"?saved=1")
	return nil
}

func (a *App) recovery(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	in, err := parseUser(r)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if err := a.store.ResetUser(r.Context(), actor, id, in.Password); err != nil {
		return err
	}
	a.changed(w, r, 204, nil, "/users/"+id+"?saved=1")
	return nil
}

func (a *App) deleteUser(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	if !api(r) && r.PostForm.Get("confirm") != "yes" {
		return &model.Problem{Status: 400, Message: "Confirm the account removal before continuing."}
	}
	if err := a.store.DeleteUser(r.Context(), actor, r.PathValue("id")); err != nil {
		return err
	}
	a.changed(w, r, 204, nil, "/users?saved=1")
	return nil
}

func (a *App) policy(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	p, err := a.store.Policy(r.Context(), actor)
	if err != nil {
		return err
	}
	a.success(w, r, view.Page{Page: "policy", Title: "Security policies", Subtitle: "Configure sign-in, passwords and audit retention for your company.", Active: "policy", Actor: actor, CSRF: csrf, Data: p}, p)
	return nil
}

func (a *App) setPolicy(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	var p model.Policy
	if api(r) {
		if err := readJSON(r, &p); err != nil {
			return err
		}
	} else {
		f := r.PostForm
		p = model.Policy{LoginLimit: int(intValue(f.Get("login_limit"))), LockMinutes: int(intValue(f.Get("lock_minutes"))), PasswordMin: int(intValue(f.Get("password_min"))),
			PasswordMonths: int(intValue(f.Get("password_months"))), RetentionDays: int(intValue(f.Get("retention_days"))), Blocked: f.Get("blocked"), Version: intValue(f.Get("version"))}
	}
	if err := a.store.SetPolicy(r.Context(), actor, p); err != nil {
		return err
	}
	a.changed(w, r, 204, nil, "/policy?saved=1")
	return nil
}

func auditDate(value string, end bool) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	if at, err := time.Parse(time.RFC3339, value); err == nil {
		return &at, nil
	}
	at, err := time.Parse("2006-01-02", value)
	if err != nil {
		return nil, &model.Problem{Status: 400, Message: "Enter a valid date or RFC 3339 timestamp."}
	}
	if end {
		at = at.AddDate(0, 0, 1)
	}
	return &at, nil
}

func (a *App) audit(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	q := r.URL.Query()
	from, err := auditDate(q.Get("from"), false)
	if err != nil {
		return err
	}
	to, err := auditDate(q.Get("to"), true)
	if err != nil {
		return err
	}
	f := model.AuditFilter{
		Actor: q.Get("actor"), Action: q.Get("action"), Resource: q.Get("resource"), Request: q.Get("request"),
		Division: q.Get("division"), From: from, To: to,
		Before: max(intValue(q.Get("before")), 0), After: max(intValue(q.Get("after")), 0),
	}
	if f.Before > 0 && f.After > 0 {
		return &model.Problem{Status: 400, Message: "Choose either an older or a newer audit cursor."}
	}
	page, err := a.store.Events(r.Context(), actor, f, listSize)
	if err != nil {
		return err
	}
	pager := view.Pagination{Label: "Audit event pages"}
	cursorURL := func(key string, id int64) string {
		q := r.URL.Query()
		q.Del("before")
		q.Del("after")
		if key != "" {
			q.Set(key, strconv.FormatInt(id, 10))
		}
		if len(q) == 0 {
			return r.URL.Path
		}
		return r.URL.Path + "?" + q.Encode()
	}
	if page.Newer {
		pager.Previous = cursorURL("after", page.Items[0].ID)
	}
	if page.Older {
		pager.Next = cursorURL("before", page.Items[len(page.Items)-1].ID)
	}
	if page.Newer || (len(page.Items) == 0 && (f.Before > 0 || f.After > 0)) {
		pager.First = cursorURL("", 0)
	}
	writePageLinks(w, r, pager)
	if api(r) {
		writeJSON(w, 200, page.Items)
		return nil
	}
	divisions, err := a.store.DivisionOptions(r.Context(), actor)
	if err != nil {
		return err
	}
	pageData := struct {
		Items     []model.Event
		Filter    model.AuditFilter
		From, To  string
		Divisions []model.Division
		Pager     view.Pagination
	}{page.Items, f, q.Get("from"), q.Get("to"), divisions, pager}
	a.success(w, r, view.Page{Page: "audit", Title: "Audit trail", Subtitle: "Review the actions recorded for your company.", Active: "audit", Actor: actor, CSRF: csrf, Data: pageData}, page.Items)
	return nil
}
