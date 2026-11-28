package model

import (
	"context"
	"encoding/json"
	"strings"
)

type Fields struct {
	Tag      string `json:"tag"`
	Name     string `json:"name"`
	Category string `json:"category"`
	Status   string `json:"status"`
	Location string `json:"location"`
}

type Asset struct {
	ID         string `json:"id"`
	DivisionID string `json:"division_id"`
	Fields
	Version int64 `json:"version"`
}

const assetColumns = "id,tag,name,category,status,location,version,division_id"

func scanAsset(row scanRow) (Asset, error) {
	var a Asset
	err := row.Scan(&a.ID, &a.Tag, &a.Name, &a.Category, &a.Status, &a.Location, &a.Version, &a.DivisionID)
	return a, missing(err)
}

func getAsset(ctx context.Context, db rowSource, company, division, id string) (Asset, error) {
	return scanAsset(db.QueryRowContext(ctx, "SELECT "+assetColumns+" FROM assets WHERE company_id=$1 AND division_id=$2 AND id=$3 AND removed_at IS NULL", company, division, id))
}

func (s *Store) Asset(ctx context.Context, actor Actor, id string) (Asset, error) {
	return getAsset(ctx, s.db, actor.CompanyID, actor.DivisionID, id)
}

type AssetFilter struct {
	Query, Category, Status string
	Offset, Limit           int
}

func (s *Store) Assets(ctx context.Context, actor Actor, f AssetFilter) ([]Asset, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+assetColumns+` FROM assets WHERE company_id=$1 AND division_id=$2 AND removed_at IS NULL
		AND ($3='' OR position(lower($3) IN lower(name || ' ' || tag || ' ' || location))>0)
		AND ($4='' OR category=$4) AND ($5='' OR status=$5) ORDER BY name,id LIMIT $7 OFFSET $6`,
		actor.CompanyID, actor.DivisionID, f.Query, f.Category, f.Status, f.Offset, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Asset{}
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	return result, rows.Err()
}

func normalizeFields(f Fields) (Fields, error) {
	f = Fields{strings.ToUpper(strings.TrimSpace(f.Tag)), strings.TrimSpace(f.Name), strings.TrimSpace(f.Category),
		strings.TrimSpace(f.Status), strings.TrimSpace(f.Location)}
	if f.Tag == "" || len(f.Tag) > 40 || f.Name == "" || len(f.Name) > 140 || f.Category == "" ||
		len(f.Category) > 80 || f.Location == "" || len(f.Location) > 120 {
		return Fields{}, problem(400, "Complete the asset fields and keep them within their length limits.")
	}
	for _, status := range Statuses {
		if status == f.Status {
			return f, nil
		}
	}
	return Fields{}, problem(400, "Choose a valid asset status.")
}

type Count struct {
	Name  string `json:"name"`
	Total int    `json:"total"`
}

type Dashboard struct {
	DivisionID   string  `json:"division_id"`
	DivisionName string  `json:"division_name"`
	Total        int     `json:"total"`
	Checker      int     `json:"awaiting_checker"`
	Signer       int     `json:"awaiting_signer"`
	Categories   []Count `json:"categories"`
	Statuses     []Count `json:"statuses"`
}

func (s *Store) Dashboard(ctx context.Context, actor Actor, categoryOffset, categoryLimit int) (Dashboard, error) {
	d := Dashboard{DivisionID: actor.DivisionID, DivisionName: actor.DivisionName, Categories: []Count{}, Statuses: []Count{}}
	var categories, statuses []byte
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM assets WHERE company_id=$1 AND division_id=$5 AND removed_at IS NULL),
		queues.checker, queues.signer,
		COALESCE((SELECT jsonb_agg(jsonb_build_object('name',category,'total',n) ORDER BY n DESC,category)
			FROM (SELECT category,count(*) n FROM assets WHERE company_id=$1 AND division_id=$5 AND removed_at IS NULL GROUP BY category
				ORDER BY n DESC,category LIMIT $6 OFFSET $7) totals),'[]'::jsonb),
		COALESCE((SELECT jsonb_agg(jsonb_build_object('name',status,'total',n) ORDER BY status)
			FROM (SELECT status,count(*) n FROM assets WHERE company_id=$1 AND division_id=$5 AND removed_at IS NULL GROUP BY status) totals),'[]'::jsonb)
		FROM (
			SELECT count(*) FILTER (WHERE review_access.can_check) AS checker,
			       count(*) FILTER (WHERE review_access.can_sign) AS signer
			FROM requests r `+requestEligibility+`
			WHERE r.company_id=$1 AND r.division_id=$5 AND (($3 AND r.state='pending_checker') OR ($4 AND r.state='pending_signer'))
		) queues`, actor.CompanyID, actor.ID, actor.Roles.Has(Checker), actor.Roles.Has(Signer), actor.DivisionID, categoryLimit, categoryOffset).
		Scan(&d.Total, &d.Checker, &d.Signer, &categories, &statuses)
	if err != nil {
		return Dashboard{}, err
	}
	if err := json.Unmarshal(categories, &d.Categories); err != nil {
		return Dashboard{}, err
	}
	return d, json.Unmarshal(statuses, &d.Statuses)
}
