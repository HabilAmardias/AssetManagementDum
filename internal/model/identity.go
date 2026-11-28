package model

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	sessionDuration        = 12 * time.Hour
	sessionIdleTimeout     = 30 * time.Minute
	resetSessionDuration   = 15 * time.Minute
	temporaryPasswordAge   = 24 * time.Hour
	sessionActivityRefresh = time.Minute
)

func SessionLifetime(resetOnly bool) time.Duration {
	if resetOnly {
		return resetSessionDuration
	}
	return sessionDuration
}

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)

// Sorted SHA-256 digests of common passwords that meet the 15-character minimum.
//
//go:embed common-passwords.sha256
var commonPasswordDigests string

func isCommonPassword(candidate string) bool {
	hash := sha256.Sum256([]byte(candidate))
	digest := string(hash[:])
	index := sort.Search(len(commonPasswordDigests)/sha256.Size, func(i int) bool {
		start := i * sha256.Size
		return commonPasswordDigests[start:start+sha256.Size] >= digest
	}) * sha256.Size
	return index < len(commonPasswordDigests) && commonPasswordDigests[index:index+sha256.Size] == digest
}

type Actor struct {
	ID           string   `json:"id"`
	CompanyID    string   `json:"company_id"`
	CompanyName  string   `json:"company_name"`
	DivisionID   string   `json:"division_id"`
	DivisionName string   `json:"division_name"`
	Username     string   `json:"username"`
	Name         string   `json:"name"`
	Roles        Role     `json:"-"`
	ResetOnly    bool     `json:"reset_only"`
	TokenHash    [32]byte `json:"-"`
	lastSeen     time.Time
}

type Policy struct {
	LoginLimit     int    `json:"login_limit"`
	LockMinutes    int    `json:"lock_minutes"`
	PasswordMin    int    `json:"password_min"`
	PasswordMonths int    `json:"password_months"`
	RetentionDays  int    `json:"retention_days"`
	Blocked        string `json:"blocked"`
	Version        int64  `json:"version"`
}

var defaults = Policy{LoginLimit: 5, LockMinutes: 15, PasswordMin: 15, PasswordMonths: 3, RetentionDays: 365, Version: 1}

const policyColumns = "login_limit,lock_minutes,password_min,password_months,retention_days,blocked,policy_version"

func policy(ctx context.Context, db rowSource, company string) (Policy, error) {
	var p Policy
	err := db.QueryRowContext(ctx, "SELECT "+policyColumns+" FROM companies WHERE id=$1", company).
		Scan(&p.LoginLimit, &p.LockMinutes, &p.PasswordMin, &p.PasswordMonths, &p.RetentionDays, &p.Blocked, &p.Version)
	return p, missing(err)
}

func (s *Store) Policy(ctx context.Context, actor Actor) (Policy, error) {
	if !actor.Roles.Has(Admin) {
		return Policy{}, ErrForbidden
	}
	return policy(ctx, s.db, actor.CompanyID)
}

func expiration(from time.Time, months int) time.Time {
	from = from.UTC()
	first := time.Date(from.Year(), from.Month(), 1, from.Hour(), from.Minute(), from.Second(), from.Nanosecond(), time.UTC).AddDate(0, months, 0)
	lastDay := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(from.Day(), lastDay)-1)
}

func normalize(username string) string { return strings.ToLower(strings.TrimSpace(username)) }

func passwordAllowed(password, username string, p Policy) error {
	if !utf8.ValidString(password) || utf8.RuneCountInString(password) < p.PasswordMin || utf8.RuneCountInString(password) > 128 {
		return problem(400, "The password does not meet the configured length policy.")
	}
	candidate := strings.ToLower(strings.TrimSpace(password))
	switch candidate {
	case "", "passwordpassword", "password12345678", "123456789012345", "1234567890123456", "qwertyuiopasdfgh", "letmeinletmeinletmein", "correct horse battery staple":
		return problem(400, "Choose a different password.")
	}
	if candidate == username || isCommonPassword(candidate) {
		return problem(400, "Choose a different password.")
	}
	for line := range strings.SplitSeq(p.Blocked, "\n") {
		if blocked := strings.ToLower(strings.TrimSpace(line)); blocked != "" && candidate == blocked {
			return problem(400, "Choose a different password.")
		}
	}
	return nil
}

func (s *Store) derive(ctx context.Context, password string, salt []byte) ([]byte, error) {
	select {
	case s.hashSlots <- struct{}{}:
		defer func() { <-s.hashSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32), nil
}

func (s *Store) hash(ctx context.Context, password string) ([]byte, error) {
	salt := make([]byte, 16, 48)
	rand.Read(salt)
	hash, err := s.derive(ctx, password, salt)
	return append(salt, hash...), err
}

func (s *Store) verify(ctx context.Context, password string, verifier []byte) (bool, error) {
	if len(verifier) != 48 {
		return false, errors.New("unexpected password verifier length")
	}
	hash, err := s.derive(ctx, password, verifier[:16])
	return subtle.ConstantTimeCompare(hash, verifier[16:]) == 1, err
}

type Login struct {
	Token     string
	ResetOnly bool
}

func (s *Store) Login(ctx context.Context, username, password string) (Login, error) {
	if len(password) > 512 || len(username) > 128 {
		return Login{}, ErrLogin
	}
	var actor Actor
	var verifier []byte
	actor.Username = normalize(username)
	err := s.db.QueryRowContext(ctx, "SELECT id,company_id,verifier FROM users WHERE username=$1", actor.Username).
		Scan(&actor.ID, &actor.CompanyID, &verifier)
	if errors.Is(err, sql.ErrNoRows) {
		_, err := s.verify(ctx, password, s.dummy)
		if err != nil {
			return Login{}, err
		}
		return Login{}, ErrLogin
	}
	if err != nil {
		return Login{}, err
	}
	valid, err := s.verify(ctx, password, verifier)
	if err != nil {
		return Login{}, err
	}
	var login Login
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		var active, force, consumed bool
		var failures int
		var locked sql.NullTime
		var changed time.Time
		var current []byte
		var currentUsername string
		err := tx.QueryRowContext(ctx, `SELECT deleted_at IS NULL,force_change,temporary_used,failures,lock_until,password_changed,verifier,division_id,username
			FROM users WHERE id=$1 FOR UPDATE`, actor.ID).Scan(&active, &force, &consumed, &failures, &locked, &changed, &current, &actor.DivisionID, &currentUsername)
		if err != nil {
			return err
		}
		now := s.now()
		p, err := policy(ctx, tx, actor.CompanyID)
		if err != nil {
			return err
		}
		e := event(actor, "user", actor.ID, "auth.login")
		if !active || (force && (consumed || !now.Before(changed.Add(temporaryPasswordAge)))) ||
			(locked.Valid && now.Before(locked.Time)) || currentUsername != actor.Username || !bytes.Equal(current, verifier) {
			e.Outcome = "denied"
			return s.audit(ctx, tx, e)
		}
		if !valid {
			if locked.Valid {
				failures = 0
			}
			failures++
			var until *time.Time
			if failures >= p.LoginLimit {
				ends := now.Add(time.Duration(p.LockMinutes) * time.Minute)
				until = &ends
			}
			if _, err := tx.ExecContext(ctx, "UPDATE users SET failures=$2,lock_until=$3 WHERE id=$1", actor.ID, failures, until); err != nil {
				return err
			}
			if until != nil {
				lock := event(actor, "user", actor.ID, "auth.locked")
				lock.Detail = map[string]any{"until": until}
				if err := s.audit(ctx, tx, lock); err != nil {
					return err
				}
			}
			e.Outcome = "denied"
			return s.audit(ctx, tx, e)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE users SET failures=0,lock_until=NULL,temporary_used=force_change WHERE id=$1", actor.ID); err != nil {
			return err
		}
		token := secret()
		tokenHash := digest(token)
		resetOnly := force || !now.Before(expiration(changed, p.PasswordMonths))
		if _, err := tx.ExecContext(ctx, "INSERT INTO sessions(token_hash,user_id,expires_at,last_seen_at) VALUES($1,$2,$3,$4)",
			tokenHash[:], actor.ID, now.Add(SessionLifetime(resetOnly)), now); err != nil {
			return err
		}
		login = Login{Token: token, ResetOnly: resetOnly}
		return s.audit(ctx, tx, e)
	})
	if err != nil {
		return Login{}, err
	}
	if login.Token == "" {
		return Login{}, ErrLogin
	}
	return login, nil
}

func (s *Store) Session(ctx context.Context, token string) (Actor, error) {
	if len(token) != 64 {
		return Actor{}, ErrSignedOut
	}
	hash := digest(token)
	a, err := s.session(ctx, s.db, hash)
	if err != nil {
		return Actor{}, err
	}
	now := s.now()
	if now.Sub(a.lastSeen) >= sessionActivityRefresh {
		// Skip writes for nearby requests and never refresh an expired or revoked session.
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at=$2
			WHERE token_hash=$1 AND expires_at>$2 AND last_seen_at>$3 AND last_seen_at<=$4`,
			hash[:], now, now.Add(-sessionIdleTimeout), now.Add(-sessionActivityRefresh)); err != nil {
			return Actor{}, err
		}
	}
	return a, nil
}

func (s *Store) session(ctx context.Context, db rowSource, hash [32]byte) (Actor, error) {
	a := Actor{TokenHash: hash}
	var change bool
	var changed time.Time
	var months int
	now := s.now()
	err := db.QueryRowContext(ctx, `SELECT u.id,u.company_id,c.name,u.username,u.name,u.roles,u.force_change,u.password_changed,c.password_months,u.division_id,d.name,s.last_seen_at
		FROM sessions s JOIN users u ON u.id=s.user_id JOIN companies c ON c.id=u.company_id
		JOIN divisions d ON d.company_id=u.company_id AND d.id=u.division_id
		WHERE s.token_hash=$1 AND s.expires_at>$2 AND s.last_seen_at>$3 AND u.deleted_at IS NULL
		AND (NOT u.force_change OR u.password_changed>$4)`, hash[:], now, now.Add(-sessionIdleTimeout), now.Add(-temporaryPasswordAge)).
		Scan(&a.ID, &a.CompanyID, &a.CompanyName, &a.Username, &a.Name, &a.Roles, &change, &changed, &months, &a.DivisionID, &a.DivisionName, &a.lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return Actor{}, ErrSignedOut
	}
	a.ResetOnly = change || !now.Before(expiration(changed, months))
	return a, err
}

func (s *Store) authorize(ctx context.Context, tx *sql.Tx, actor Actor, needed Role, allowReset bool) (Actor, error) {
	if err := lockCompany(ctx, tx, actor.CompanyID); err != nil {
		return Actor{}, err
	}
	current, err := s.session(ctx, tx, actor.TokenHash)
	if err != nil {
		return Actor{}, err
	}
	if actor.CompanyID != current.CompanyID || actor.ID != current.ID || actor.DivisionID != current.DivisionID || !current.Roles.Has(needed) {
		return Actor{}, ErrForbidden
	}
	if current.ResetOnly && !allowReset {
		return Actor{}, ErrReset
	}
	return current, nil
}

func lockCompany(ctx context.Context, tx *sql.Tx, id string) error {
	// Serialize company mutations while allowing login audit inserts to check their foreign key.
	return missing(tx.QueryRowContext(ctx, "SELECT id FROM companies WHERE id=$1 FOR NO KEY UPDATE", id).Scan(&id))
}

func (s *Store) Logout(ctx context.Context, a Actor) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE token_hash=$1", a.TokenHash[:])
	return err
}

func (s *Store) ChangePassword(ctx context.Context, actor Actor, current, next string) error {
	if len(current) > 512 {
		return problem(400, "The current password is incorrect.")
	}
	var old []byte
	if err := s.db.QueryRowContext(ctx, "SELECT verifier FROM users WHERE id=$1", actor.ID).Scan(&old); err != nil {
		return missing(err)
	}
	match, err := s.verify(ctx, current, old)
	if err != nil {
		return err
	}
	if !match {
		return problem(400, "The current password is incorrect.")
	}
	p, err := policy(ctx, s.db, actor.CompanyID)
	if err != nil {
		return err
	}
	if err := passwordAllowed(next, actor.Username, p); err != nil {
		return err
	}
	if current == next {
		return problem(400, "Choose a different password.")
	}
	verifier, err := s.hash(ctx, next)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, 0, true)
		if err != nil {
			return err
		}
		p, err := policy(ctx, tx, actor.CompanyID)
		if err != nil {
			return err
		}
		if err := passwordAllowed(next, actor.Username, p); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE users SET verifier=$2,password_changed=$3,force_change=false,temporary_used=false,failures=0,lock_until=NULL
			WHERE id=$1 AND verifier=$4`, actor.ID, verifier, s.now(), old)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSignedOut
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id=$1", actor.ID); err != nil {
			return err
		}
		return s.audit(ctx, tx, event(actor, "user", actor.ID, "auth.password_changed"))
	})
}
