package model

import (
	"context"
	"database/sql"
	"strings"
)

type User struct {
	ID           string   `json:"id"`
	Username     string   `json:"username"`
	Name         string   `json:"name"`
	StaffRef     string   `json:"staff_ref"`
	Roles        []string `json:"roles"`
	Deleted      bool     `json:"deleted"`
	DivisionID   string   `json:"division_id"`
	DivisionName string   `json:"division_name"`
}

type UserInput struct {
	Username   string   `json:"username"`
	Name       string   `json:"name"`
	StaffRef   string   `json:"staff_ref"`
	Roles      []string `json:"roles"`
	Password   string   `json:"password"`
	DivisionID string   `json:"division_id"`
}

func userDetails(username, name string) (string, string, error) {
	username = normalize(username)
	name = strings.TrimSpace(name)
	if !usernamePattern.MatchString(username) || name == "" || len(name) > 140 {
		return "", "", problem(400, "Enter a display name and a username of 3–64 letters, digits, dots, dashes or underscores.")
	}
	return username, name, nil
}

func (s *Store) Bootstrap(ctx context.Context, company, username, password string) error {
	company = strings.TrimSpace(company)
	if company == "" || len(company) > 140 {
		return problem(400, "Enter a company name of up to 140 characters.")
	}
	username, name, err := userDetails(username, "Administrator")
	if err != nil {
		return err
	}
	if err := passwordAllowed(password, username, defaults); err != nil {
		return err
	}
	verifier, err := s.hash(ctx, password)
	if err != nil {
		return err
	}
	a := Actor{ID: randomID(), CompanyID: randomID(), DivisionID: randomID()}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO companies(id,name) VALUES($1,$2)", a.CompanyID, company); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO divisions(id,company_id,name,is_default) VALUES($1,$2,'General',true)", a.DivisionID, a.CompanyID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,company_id,username,name,staff_ref,roles,verifier,password_changed,division_id)
			VALUES($1,$2,$3,$4,'bootstrap-admin',$5,$6,$7,$8)`, a.ID, a.CompanyID, username, name, Admin, verifier, s.now(), a.DivisionID); err != nil {
			if unique(err) {
				return problem(409, "That username is already assigned.")
			}
			return err
		}
		e := event(a, "user", a.ID, "user.created")
		e.ActorID = "service:bootstrap"
		return s.audit(ctx, tx, e)
	})
}

func scanUser(row scanRow) (User, error) {
	var u User
	var roles Role
	err := row.Scan(&u.ID, &u.Username, &u.Name, &u.StaffRef, &roles, &u.Deleted, &u.DivisionID, &u.DivisionName)
	u.Roles = roles.Names()
	return u, missing(err)
}

const userSelect = `SELECT u.id,u.username,u.name,u.staff_ref,u.roles,u.deleted_at IS NOT NULL,u.division_id,d.name
	FROM users u JOIN divisions d ON d.company_id=u.company_id AND d.id=u.division_id`

func (s *Store) User(ctx context.Context, actor Actor, id string) (User, error) {
	if !actor.Roles.Has(Admin) {
		return User{}, ErrForbidden
	}
	return scanUser(s.db.QueryRowContext(ctx, userSelect+" WHERE u.company_id=$1 AND u.id=$2 AND u.deleted_at IS NULL", actor.CompanyID, id))
}

func (s *Store) Users(ctx context.Context, actor Actor, offset, limit int) ([]User, error) {
	if !actor.Roles.Has(Admin) {
		return nil, ErrForbidden
	}
	rows, err := s.db.QueryContext(ctx, userSelect+" WHERE u.company_id=$1 AND u.deleted_at IS NULL ORDER BY u.username,u.id LIMIT $3 OFFSET $2", actor.CompanyID, offset, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, u)
	}
	return result, rows.Err()
}

func (s *Store) CreateUser(ctx context.Context, actor Actor, in UserInput) (User, error) {
	if !actor.Roles.Has(Admin) {
		return User{}, ErrForbidden
	}
	username, name, err := userDetails(in.Username, in.Name)
	if err != nil {
		return User{}, err
	}
	staff := strings.TrimSpace(in.StaffRef)
	if staff == "" || len(staff) > 100 {
		return User{}, problem(400, "Enter a verified staff reference of up to 100 characters.")
	}
	roles, err := ParseRoles(in.Roles)
	if err != nil {
		return User{}, err
	}
	p, err := policy(ctx, s.db, actor.CompanyID)
	if err != nil {
		return User{}, err
	}
	if err := passwordAllowed(in.Password, username, p); err != nil {
		return User{}, err
	}
	verifier, err := s.hash(ctx, in.Password)
	if err != nil {
		return User{}, err
	}
	u := User{ID: randomID(), Username: username, Name: name, StaffRef: staff, Roles: roles.Names()}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, Admin, false)
		if err != nil {
			return err
		}
		p, err := policy(ctx, tx, actor.CompanyID)
		if err != nil {
			return err
		}
		if err := passwordAllowed(in.Password, username, p); err != nil {
			return err
		}
		d, err := companyDivision(ctx, tx, actor.CompanyID, in.DivisionID)
		if err != nil {
			return err
		}
		u.DivisionID, u.DivisionName = d.ID, d.Name
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,company_id,username,name,staff_ref,roles,verifier,password_changed,division_id)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, u.ID, actor.CompanyID, username, name, staff, roles, verifier, s.now(), d.ID); err != nil {
			if unique(err) {
				return problem(409, "The username or staff reference is already assigned.")
			}
			return err
		}
		e := event(actor, "user", u.ID, "user.created")
		e.DivisionID = d.ID
		e.Detail = map[string]any{"roles": u.Roles}
		return s.audit(ctx, tx, e)
	})
	return u, err
}

func (s *Store) UpdateUser(ctx context.Context, actor Actor, id string, in UserInput) error {
	username, name, err := userDetails(in.Username, in.Name)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, Admin, false)
		if err != nil {
			return err
		}
		var divisionID string
		err = tx.QueryRowContext(ctx, "UPDATE users SET username=$3,name=$4 WHERE company_id=$1 AND id=$2 AND deleted_at IS NULL RETURNING division_id", actor.CompanyID, id, username, name).Scan(&divisionID)
		if unique(err) {
			return problem(409, "That username is already assigned.")
		}
		if err != nil {
			return missing(err)
		}
		e := event(actor, "user", id, "user.updated")
		e.DivisionID = divisionID
		return s.audit(ctx, tx, e)
	})
}

func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMissing
	}
	return nil
}

func (s *Store) ChangeRoles(ctx context.Context, actor Actor, id string, roles Role) error {
	return s.updateAuthority(ctx, actor, id, roles, false)
}

func (s *Store) DeleteUser(ctx context.Context, actor Actor, id string) error {
	return s.updateAuthority(ctx, actor, id, 0, true)
}

func (s *Store) updateAuthority(ctx context.Context, actor Actor, id string, roles Role, remove bool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, Admin, false)
		if err != nil {
			return err
		}
		var old Role
		var divisionID string
		if err := tx.QueryRowContext(ctx, "SELECT roles,division_id FROM users WHERE company_id=$1 AND id=$2 AND deleted_at IS NULL FOR UPDATE", actor.CompanyID, id).Scan(&old, &divisionID); err != nil {
			return missing(err)
		}
		if actor.ID == id && !remove {
			return ErrForbidden
		}
		if old == roles && !remove {
			return nil
		}
		if old.Has(Admin) && !roles.Has(Admin) {
			var others bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE company_id=$1 AND id<>$2 AND deleted_at IS NULL AND roles & $3<>0)", actor.CompanyID, id, Admin).Scan(&others); err != nil {
				return err
			}
			if !others {
				return problem(409, "At least one active administrator is required.")
			}
		}
		action := "user.roles_changed"
		if remove {
			action = "user.deleted"
			_, err = tx.ExecContext(ctx, "UPDATE users SET roles=0,deleted_at=$2 WHERE id=$1", id, s.now())
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE users SET roles=$2 WHERE id=$1", id, roles)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id=$1", id); err != nil {
			return err
		}
		e := event(actor, "user", id, action)
		e.DivisionID = divisionID
		e.Detail = map[string]any{"previous_roles": old.Names(), "roles": roles.Names()}
		if err := s.audit(ctx, tx, e); err != nil {
			return err
		}
		lost := old &^ roles
		return s.invalidateAuthority(ctx, tx, actor, id, lost, "A participant no longer has the required authority.")
	})
}

func (s *Store) ResetUser(ctx context.Context, actor Actor, id, password string) error {
	if !actor.Roles.Has(Admin) || actor.ID == id {
		return ErrForbidden
	}
	p, err := policy(ctx, s.db, actor.CompanyID)
	if err != nil {
		return err
	}
	u, err := s.User(ctx, actor, id)
	if err != nil {
		return err
	}
	if err := passwordAllowed(password, u.Username, p); err != nil {
		return err
	}
	verifier, err := s.hash(ctx, password)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, Admin, false)
		if err != nil {
			return err
		}
		p, err := policy(ctx, tx, actor.CompanyID)
		if err != nil {
			return err
		}
		var username, divisionID string
		if err := tx.QueryRowContext(ctx, "SELECT username,division_id FROM users WHERE company_id=$1 AND id=$2 AND deleted_at IS NULL", actor.CompanyID, id).Scan(&username, &divisionID); err != nil {
			return missing(err)
		}
		if err := passwordAllowed(password, username, p); err != nil {
			return err
		}
		e := event(actor, "user", id, "auth.recovery_issued")
		e.DivisionID = divisionID
		return s.issueRecovery(ctx, tx, e, verifier)
	})
}

// RecoverAdmin is the local database-owner path for a company that has lost its admin sign-in.
func (s *Store) RecoverAdmin(ctx context.Context, username, password string) error {
	var owner bool
	if err := s.db.QueryRowContext(ctx, `SELECT current_user=pg_get_userbyid(datdba) FROM pg_database
		WHERE datname=current_database()`).Scan(&owner); err != nil {
		return err
	}
	if !owner {
		return ErrForbidden
	}
	username = normalize(username)
	const adminAccount = " FROM users WHERE username=$1 AND deleted_at IS NULL AND roles & $2<>0"
	var companyID string
	if err := s.db.QueryRowContext(ctx, "SELECT company_id"+adminAccount, username, Admin).Scan(&companyID); err != nil {
		return missing(err)
	}
	p, err := policy(ctx, s.db, companyID)
	if err != nil {
		return err
	}
	if err := passwordAllowed(password, username, p); err != nil {
		return err
	}
	verifier, err := s.hash(ctx, password)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := lockCompany(ctx, tx, companyID); err != nil {
			return err
		}
		var id, divisionID string
		if err := tx.QueryRowContext(ctx, "SELECT id,division_id"+adminAccount+" AND company_id=$3 FOR UPDATE",
			username, Admin, companyID).Scan(&id, &divisionID); err != nil {
			return missing(err)
		}
		p, err := policy(ctx, tx, companyID)
		if err != nil {
			return err
		}
		if err := passwordAllowed(password, username, p); err != nil {
			return err
		}
		e := Event{CompanyID: companyID, DivisionID: divisionID, ActorID: "service:admin-recovery",
			ResourceType: "user", ResourceID: id, Action: "auth.recovery_issued", Outcome: "success"}
		return s.issueRecovery(ctx, tx, e, verifier)
	})
}

func (s *Store) issueRecovery(ctx context.Context, tx *sql.Tx, e Event, verifier []byte) error {
	if _, err := tx.ExecContext(ctx, `UPDATE users SET verifier=$2,password_changed=$3,force_change=true,
		temporary_used=false,failures=0,lock_until=NULL WHERE id=$1`, e.ResourceID, verifier, s.now()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id=$1", e.ResourceID); err != nil {
		return err
	}
	return s.audit(ctx, tx, e)
}

func (s *Store) SetPolicy(ctx context.Context, actor Actor, p Policy) error {
	if p.LoginLimit < 1 || p.LoginLimit > 100 || p.LockMinutes < 1 || p.LockMinutes > 10080 ||
		p.PasswordMin < 15 || p.PasswordMin > 128 || p.PasswordMonths < 1 || p.PasswordMonths > 1200 ||
		p.RetentionDays < 1 || p.RetentionDays > 36500 || len(p.Blocked) > 12000 {
		return problem(400, "Check the ranges and limits for the policy settings.")
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, Admin, false)
		if err != nil {
			return err
		}
		old, err := policy(ctx, tx, actor.CompanyID)
		if err != nil {
			return err
		}
		if p.Version != old.Version {
			return problem(409, "The policy changed. Reload and apply your edits again.")
		}
		p.Version++
		if _, err := tx.ExecContext(ctx, `UPDATE companies SET login_limit=$2,lock_minutes=$3,password_min=$4,password_months=$5,
			retention_days=$6,blocked=$7,policy_version=$8 WHERE id=$1`, actor.CompanyID, p.LoginLimit, p.LockMinutes,
			p.PasswordMin, p.PasswordMonths, p.RetentionDays, p.Blocked, p.Version); err != nil {
			return err
		}
		e := event(actor, "company", actor.CompanyID, "policy.updated")
		// Blocklist entries can look like passwords. Record changes without storing the terms.
		old.Blocked, p.Blocked = "", ""
		e.Detail = map[string]any{"previous": old, "current": p}
		return s.audit(ctx, tx, e)
	})
}
