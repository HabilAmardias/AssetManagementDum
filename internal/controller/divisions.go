package controller

import (
	"net/http"
	"strconv"

	"assetregister/internal/model"
	"assetregister/internal/view"
)

func (a *App) moveUser(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	in := struct {
		DivisionID string `json:"division_id"`
	}{}
	if api(r) {
		if err := readJSON(r, &in); err != nil {
			return err
		}
	} else {
		in.DivisionID = r.PostForm.Get("division_id")
	}
	id := r.PathValue("id")
	if err := a.store.MoveUser(r.Context(), actor, id, in.DivisionID); err != nil {
		return err
	}
	target := "/users/" + id + "?saved=1"
	if actor.ID == id {
		target = "/login?moved=1"
	}
	a.changed(w, r, 204, nil, target)
	return nil
}

func (a *App) divisions(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string) error {
	size := listSize
	limit := size + 1
	divisions, err := a.store.Divisions(r.Context(), actor, (pageNumber(r.URL.Query(), "page")-1)*size, &limit)
	if err != nil {
		return err
	}
	divisions, pager := paginate(r, "page", "Division pages", size, divisions)
	writePageLinks(w, r, pager)
	pageData := struct {
		Items []model.Division
		Pager view.Pagination
	}{divisions, pager}
	a.success(w, r, view.Page{Page: "divisions", Title: "Divisions", Subtitle: "Manage the divisions available for user assignment.", Active: "divisions", Actor: actor, CSRF: csrf, Data: pageData}, divisions)
	return nil
}

func (a *App) saveDivision(w http.ResponseWriter, r *http.Request, actor model.Actor, _ string) error {
	in := struct {
		Name string `json:"name"`
	}{}
	if api(r) {
		if err := readJSON(r, &in); err != nil {
			return err
		}
	} else {
		in.Name = r.PostForm.Get("name")
	}
	id := r.PathValue("id")
	d, err := a.store.SaveDivision(r.Context(), actor, id, in.Name)
	if err != nil {
		return err
	}
	status := 200
	if id == "" {
		status = 201
	}
	target := "/divisions?saved=1"
	if page := pageNumber(r.PostForm, "page"); id != "" && page > 1 {
		target += "&page=" + strconv.Itoa(page)
	}
	a.changed(w, r, status, d, target)
	return nil
}
