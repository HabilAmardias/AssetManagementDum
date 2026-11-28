package model

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type Role int

const (
	Maker Role = 1 << iota
	Checker
	Signer
	Admin
)

var RoleNames = []string{"Maker", "Checker", "Signer", "Admin"}
var Statuses = []string{"In use", "In storage", "Under repair"}

func ParseRoles(names []string) (Role, error) {
	var mask Role
	for _, name := range names {
		found := false
		for i, role := range RoleNames {
			if strings.EqualFold(name, role) {
				mask |= 1 << i
				found = true
				break
			}
		}
		if !found {
			return 0, problem(400, "Unknown role.")
		}
	}
	return mask, nil
}

func (r Role) Has(needed Role) bool { return r&needed == needed }

func (r Role) Names() []string {
	names := []string{}
	for i, name := range RoleNames {
		if r.Has(1 << i) {
			names = append(names, name)
		}
	}
	return names
}

type Problem struct {
	Status  int
	Message string
}

func (p *Problem) Error() string { return p.Message }

func problem(status int, message string) error { return &Problem{status, message} }

var (
	ErrSignedOut = &Problem{401, "Sign in to continue."}
	ErrLogin     = &Problem{401, "The username or password is invalid, or the account is unavailable."}
	ErrForbidden = &Problem{403, "Your account cannot perform this action."}
	ErrReset     = &Problem{403, "Change your password to continue."}
	ErrMissing   = &Problem{404, "The requested record was not found."}
)

type Store struct {
	db        *sql.DB
	now       func() time.Time
	hashSlots chan struct{}
	dummy     []byte
}

func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, now: func() time.Time { return time.Now().UTC() }, hashSlots: make(chan struct{}, 2), dummy: make([]byte, 48)}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

//go:embed migrations/*.sql
var migrationFiles embed.FS

func (s *Store) Migrate(ctx context.Context) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(80341201)"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY)"); err != nil {
			return err
		}
		names, err := fs.Glob(migrationFiles, "migrations/*.sql")
		if err != nil {
			return err
		}
		for _, name := range names {
			var applied bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name=$1)", name).Scan(&applied); err != nil {
				return err
			}
			if applied {
				continue
			}
			contents, err := migrationFiles.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(contents)); err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(name) VALUES ($1)", name); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) transaction(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func randomID() string {
	var entropy [16]byte
	rand.Read(entropy[:])
	return hex.EncodeToString(entropy[:])
}

func secret() string {
	var entropy [32]byte
	rand.Read(entropy[:])
	return hex.EncodeToString(entropy[:])
}

func digest(value string) [32]byte { return sha256.Sum256([]byte(value)) }

func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMissing
	}
	return err
}

func unique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type rowSource interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanRow interface {
	Scan(...any) error
}

type Event struct {
	ID           int64          `json:"id"`
	CompanyID    string         `json:"company_id"`
	DivisionID   string         `json:"division_id,omitempty"`
	DivisionName string         `json:"division_name,omitempty"`
	ActorID      string         `json:"actor_id"`
	ResourceType string         `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	Action       string         `json:"action"`
	Outcome      string         `json:"outcome"`
	At           time.Time      `json:"at"`
	RequestID    string         `json:"request_id,omitempty"`
	AssetID      string         `json:"asset_id,omitempty"`
	Detail       map[string]any `json:"detail,omitempty"`
}

func (s *Store) audit(ctx context.Context, db executor, e Event) error {
	if e.Detail == nil {
		e.Detail = map[string]any{}
	}
	data, err := json.Marshal(e.Detail)
	if err != nil {
		return err
	}
	if e.At.IsZero() {
		e.At = s.now()
	}
	_, err = db.ExecContext(ctx, `INSERT INTO audit_events(company_id, actor_id, resource_type, resource_id,
		action, outcome, at, request_id, asset_id, detail, division_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''))`,
		e.CompanyID, e.ActorID, e.ResourceType, e.ResourceID, e.Action, e.Outcome, e.At, e.RequestID, e.AssetID, data, e.DivisionID)
	return err
}

func event(actor Actor, kind, id, action string) Event {
	e := Event{CompanyID: actor.CompanyID, ActorID: actor.ID, ResourceType: kind, ResourceID: id, Action: action, Outcome: "success"}
	if kind == "user" || kind == "asset" || kind == "request" {
		e.DivisionID = actor.DivisionID
	}
	return e
}

func (s *Store) Denial(ctx context.Context, actor Actor, kind, id, action string) error {
	e := event(actor, kind, id, action)
	e.Outcome = "denied"
	if kind == "request" {
		e.RequestID = id
	}
	return s.audit(ctx, s.db, e)
}

type AuditFilter struct {
	Actor, Action, Resource, Request, Division string
	From, To                                   *time.Time
	Before, After                              int64
}

type AuditPage struct {
	Items        []Event
	Newer, Older bool
}

func (s *Store) Events(ctx context.Context, actor Actor, f AuditFilter, limit int) (AuditPage, error) {
	if !actor.Roles.Has(Admin) {
		return AuditPage{}, ErrForbidden
	}
	cursor, window := f.Before, "($8::bigint=0 OR id < $8) ORDER BY id DESC"
	if f.After > 0 {
		cursor, window = f.After, "id > $8 ORDER BY id ASC"
	}
	// Select the closest window in either direction, then return it newest first.
	rows, err := s.db.QueryContext(ctx, `WITH scoped AS NOT MATERIALIZED (
		SELECT * FROM audit_events WHERE company_id=$1 AND ($2='' OR actor_id=$2) AND ($3='' OR action=$3)
		AND ($4='' OR resource_id=$4 OR resource_type=$4) AND ($5='' OR request_id=$5)
		AND ($6::timestamptz IS NULL OR at >= $6) AND ($7::timestamptz IS NULL OR at < $7) AND ($9='' OR division_id=$9)
	), page AS (
		SELECT * FROM scoped WHERE `+window+` LIMIT $10
	)
	SELECT p.id,p.company_id,p.actor_id,p.resource_type,p.resource_id,p.action,p.outcome,p.at,p.request_id,p.asset_id,p.detail,
		COALESCE(p.division_id,''),COALESCE(d.name,''),
		EXISTS (SELECT 1 FROM scoped WHERE id > (SELECT max(id) FROM page)),
		EXISTS (SELECT 1 FROM scoped WHERE id < (SELECT min(id) FROM page))
	FROM page p LEFT JOIN divisions d ON d.company_id=p.company_id AND d.id=p.division_id ORDER BY p.id DESC`,
		actor.CompanyID, f.Actor, f.Action, f.Resource, f.Request, f.From, f.To, cursor, f.Division, limit)
	if err != nil {
		return AuditPage{}, err
	}
	defer rows.Close()
	result := AuditPage{Items: []Event{}}
	for rows.Next() {
		var e Event
		var detail []byte
		if err := rows.Scan(&e.ID, &e.CompanyID, &e.ActorID, &e.ResourceType, &e.ResourceID, &e.Action, &e.Outcome, &e.At, &e.RequestID, &e.AssetID, &detail, &e.DivisionID, &e.DivisionName, &result.Newer, &result.Older); err != nil {
			return AuditPage{}, err
		}
		if err := json.Unmarshal(detail, &e.Detail); err != nil {
			return AuditPage{}, err
		}
		e.At = e.At.UTC()
		result.Items = append(result.Items, e)
	}
	return result, rows.Err()
}

func (s *Store) RetainAudit(ctx context.Context) error {
	start := s.now()
	if _, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at <= $1 OR last_seen_at <= $2", start, start.Add(-sessionIdleTimeout)); err != nil {
		return err
	}
	list, err := s.db.QueryContext(ctx, "SELECT id FROM companies ORDER BY id")
	if err != nil {
		return err
	}
	var ids []string
	for list.Next() {
		var id string
		if err := list.Scan(&id); err != nil {
			list.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = list.Err()
	list.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		for {
			var count int64
			err := s.transaction(ctx, func(tx *sql.Tx) error {
				var days int
				if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 671394))", id); err != nil {
					return err
				}
				if err := tx.QueryRowContext(ctx, "SELECT retention_days FROM companies WHERE id=$1", id).Scan(&days); err != nil {
					return err
				}
				cutoff := start.AddDate(0, 0, -days)
				result, err := tx.ExecContext(ctx, `DELETE FROM audit_events WHERE id IN (
					SELECT id FROM audit_events WHERE company_id=$1 AND at < $2 ORDER BY at,id LIMIT 1000)`, id, cutoff)
				if err != nil {
					return err
				}
				count, err = result.RowsAffected()
				if err != nil {
					return err
				}
				return s.audit(ctx, tx, Event{CompanyID: id, ActorID: "service:retention", ResourceType: "company", ResourceID: id,
					Action: "audit.purged", Outcome: "success", Detail: map[string]any{"cutoff": cutoff, "count": count}})
			})
			if err != nil {
				return err
			}
			if count < 1000 {
				break
			}
		}
	}
	return nil
}
