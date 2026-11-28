package model

import (
	"context"
	"database/sql"
	"strings"
	"unicode/utf8"
)

type Division struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsDefault bool   `json:"is_default"`
}

func companyDivision(ctx context.Context, db rowSource, company, id string) (Division, error) {
	var d Division
	err := db.QueryRowContext(ctx, `SELECT id,name,is_default FROM divisions WHERE company_id=$1
		AND (id=$2 OR ($2='' AND is_default))`, company, id).Scan(&d.ID, &d.Name, &d.IsDefault)
	return d, missing(err)
}

// DivisionOptions returns the full set of choices for assignment and audit filters.
func (s *Store) DivisionOptions(ctx context.Context, actor Actor) ([]Division, error) {
	return s.Divisions(ctx, actor, 0, nil)
}

func (s *Store) Divisions(ctx context.Context, actor Actor, offset int, limit *int) ([]Division, error) {
	if !actor.Roles.Has(Admin) {
		return nil, ErrForbidden
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,is_default FROM divisions WHERE company_id=$1
		ORDER BY is_default DESC,lower(name),id LIMIT $3 OFFSET $2`, actor.CompanyID, offset, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Division{}
	for rows.Next() {
		var d Division
		if err := rows.Scan(&d.ID, &d.Name, &d.IsDefault); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) SaveDivision(ctx context.Context, actor Actor, id, name string) (Division, error) {
	if !actor.Roles.Has(Admin) {
		return Division{}, ErrForbidden
	}
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 100 {
		return Division{}, problem(400, "Enter a division name of 1–100 characters.")
	}
	d := Division{ID: id, Name: name}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		a, err := s.authorize(ctx, tx, actor, Admin, false)
		if err != nil {
			return err
		}
		action := "division.updated"
		if id == "" {
			action = "division.created"
			d.ID = randomID()
			_, err = tx.ExecContext(ctx, "INSERT INTO divisions(id,company_id,name) VALUES($1,$2,$3)", d.ID, a.CompanyID, d.Name)
		} else {
			err = tx.QueryRowContext(ctx, `UPDATE divisions SET name=$3 WHERE company_id=$1 AND id=$2
				RETURNING is_default`, a.CompanyID, id, d.Name).Scan(&d.IsDefault)
		}
		if unique(err) {
			return problem(409, "A division with that name already exists.")
		}
		if err != nil {
			return missing(err)
		}
		e := event(a, "division", d.ID, action)
		e.DivisionID = d.ID
		e.Detail = map[string]any{"name": d.Name}
		return s.audit(ctx, tx, e)
	})
	return d, err
}

func (s *Store) MoveUser(ctx context.Context, actor Actor, id, divisionID string) error {
	if !actor.Roles.Has(Admin) {
		return ErrForbidden
	}
	if divisionID == "" {
		return problem(400, "Choose a division.")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		a, err := s.authorize(ctx, tx, actor, Admin, false)
		if err != nil {
			return err
		}
		var previous string
		if err := tx.QueryRowContext(ctx, `SELECT division_id FROM users WHERE company_id=$1 AND id=$2 AND deleted_at IS NULL
			FOR UPDATE`, a.CompanyID, id).Scan(&previous); err != nil {
			return missing(err)
		}
		d, err := companyDivision(ctx, tx, a.CompanyID, divisionID)
		if err != nil {
			return err
		}
		if previous == d.ID {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE users SET division_id=$3 WHERE company_id=$1 AND id=$2", a.CompanyID, id, d.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id=$1", id); err != nil {
			return err
		}
		if err := s.invalidateAuthority(ctx, tx, a, id, Maker|Checker, "A participant moved to another division."); err != nil {
			return err
		}
		e := event(a, "user", id, "user.division_changed")
		e.DivisionID = d.ID
		e.Detail = map[string]any{"previous_division_id": previous, "division_id": d.ID}
		return s.audit(ctx, tx, e)
	})
}
