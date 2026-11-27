package platform

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	PendingChecker = "pending_checker"
	PendingSigner  = "pending_signer"
	Applied        = "applied"
	Rejected       = "rejected"
	Invalidated    = "invalidated"
)

var States = []string{PendingChecker, PendingSigner, Applied, Rejected, Invalidated}

type Proposal struct {
	ID          string `json:"id"`
	CompanyID   string `json:"company_id"`
	AssetID     string `json:"asset_id"`
	MakerID     string `json:"maker_id"`
	Operation   string `json:"operation"`
	BaseVersion int64  `json:"base_version"`
	Before      Fields `json:"before"`
	After       Fields `json:"after"`
}

type Request struct {
	Proposal
	Digest      string    `json:"digest"`
	State       string    `json:"state"`
	Reason      string    `json:"reason,omitempty"`
	SubmittedAt time.Time `json:"submitted_at"`
}

type Decision struct {
	Stage     string    `json:"stage"`
	ActorID   string    `json:"actor_id"`
	ActorName string    `json:"actor_name,omitempty"`
	Choice    string    `json:"decision"`
	Digest    string    `json:"digest"`
	Reason    string    `json:"reason,omitempty"`
	Result    string    `json:"result"`
	When      time.Time `json:"when"`
}

type Review struct {
	Request
	Decisions []Decision `json:"decisions"`
	MakerName string     `json:"maker_name"`
	CanCheck  bool       `json:"can_check"`
	CanSign   bool       `json:"can_sign"`
}

type Submission struct {
	Operation string `json:"operation"`
	AssetID   string `json:"asset_id"`
	Fields    Fields `json:"fields"`
	Version   int64  `json:"version"`
}

type ListedRequest struct {
	Request
	CanCheck bool `json:"can_check"`
	CanSign  bool `json:"can_sign"`
}

func proposalDigest(p Proposal) string {
	data, _ := json.Marshal(p)
	hash := digest(string(data))
	return hex.EncodeToString(hash[:])
}

const requestColumns = "r.id,r.company_id,r.asset_id,r.maker_id,r.operation,r.base_version,r.before_data,r.after_data,r.digest,r.state,r.reason,r.submitted_at"

// Request queries share the same company, actor and workflow-role parameters.
const requestEligibility = `
	LEFT JOIN decisions c ON c.company_id=r.company_id AND c.request_id=r.id AND c.stage='checker'
	CROSS JOIN LATERAL (SELECT
		($3 AND r.state='pending_checker' AND r.maker_id<>$2) AS can_check,
		($4 AND r.state='pending_signer' AND r.maker_id<>$2 AND COALESCE(c.actor_id<>$2 AND c.decision='approve',false)) AS can_sign
	) review_access
`

const requestVisible = `($5 OR r.maker_id=$2 OR review_access.can_check OR review_access.can_sign OR EXISTS (
	SELECT 1 FROM decisions d
	WHERE d.company_id=r.company_id AND d.request_id=r.id AND d.actor_id=$2
	AND ((d.stage='checker' AND $3) OR (d.stage='signer' AND $4))
))`

func scanRequest(row scanRow, extra ...any) (Request, error) {
	var r Request
	var before, after []byte
	dest := []any{&r.ID, &r.CompanyID, &r.AssetID, &r.MakerID, &r.Operation, &r.BaseVersion, &before,
		&after, &r.Digest, &r.State, &r.Reason, &r.SubmittedAt}
	err := row.Scan(append(dest, extra...)...)
	if err != nil {
		return Request{}, missing(err)
	}
	if err := json.Unmarshal(before, &r.Before); err != nil {
		return Request{}, err
	}
	r.SubmittedAt = r.SubmittedAt.UTC()
	return r, json.Unmarshal(after, &r.After)
}

func (s *Store) Requests(ctx context.Context, actor Actor, state string, own bool, offset int) ([]ListedRequest, error) {
	if !own && ((state == PendingChecker && !actor.Roles.Has(Checker)) || (state == PendingSigner && !actor.Roles.Has(Signer))) {
		return nil, ErrForbidden
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+requestColumns+",review_access.can_check,review_access.can_sign FROM requests r "+requestEligibility+`
		WHERE r.company_id=$1 AND ($6='' OR r.state=$6)
		AND CASE
			WHEN $7 THEN r.maker_id=$2
			WHEN $6='pending_checker' THEN review_access.can_check
			WHEN $6='pending_signer' THEN review_access.can_sign
			ELSE `+requestVisible+`
		END
		ORDER BY r.submitted_at DESC,r.id DESC LIMIT 50 OFFSET $8`,
		actor.CompanyID, actor.ID, actor.Roles.Has(Checker), actor.Roles.Has(Signer), actor.Roles.Has(Admin), state, own, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []ListedRequest{}
	for rows.Next() {
		var r ListedRequest
		proposal, err := scanRequest(rows, &r.CanCheck, &r.CanSign)
		if err != nil {
			return nil, err
		}
		r.Request = proposal
		result = append(result, r)
	}
	return result, rows.Err()
}

const decisionColumns = "d.stage,d.actor_id,d.decision,d.digest,d.reason,d.result_state,d.decided_at"

func scanDecision(row scanRow, name bool) (Decision, error) {
	var d Decision
	dest := []any{&d.Stage, &d.ActorID, &d.Choice, &d.Digest, &d.Reason, &d.Result, &d.When}
	if name {
		dest = append(dest, &d.ActorName)
	}
	err := row.Scan(dest...)
	d.When = d.When.UTC()
	return d, err
}

func getDecision(ctx context.Context, db rowSource, company, id, stage string) (Decision, error) {
	return scanDecision(db.QueryRowContext(ctx, "SELECT "+decisionColumns+" FROM decisions d WHERE d.company_id=$1 AND d.request_id=$2 AND d.stage=$3", company, id, stage), false)
}

func (s *Store) Review(ctx context.Context, actor Actor, id string) (Review, error) {
	review := Review{Decisions: []Decision{}}
	r, err := scanRequest(s.db.QueryRowContext(ctx, "SELECT "+requestColumns+`,u.name,review_access.can_check,review_access.can_sign
		FROM requests r JOIN users u ON u.company_id=r.company_id AND u.id=r.maker_id `+requestEligibility+`
		WHERE r.company_id=$1 AND r.id=$6 AND `+requestVisible,
		actor.CompanyID, actor.ID, actor.Roles.Has(Checker), actor.Roles.Has(Signer), actor.Roles.Has(Admin), id),
		&review.MakerName, &review.CanCheck, &review.CanSign)
	if err != nil {
		return Review{}, err
	}
	review.Request = r
	rows, err := s.db.QueryContext(ctx, "SELECT "+decisionColumns+`,u.name FROM decisions d JOIN users u ON u.company_id=d.company_id AND u.id=d.actor_id
		WHERE d.company_id=$1 AND d.request_id=$2 ORDER BY d.stage`, actor.CompanyID, id)
	if err != nil {
		return Review{}, err
	}
	defer rows.Close()
	for rows.Next() {
		d, err := scanDecision(rows, true)
		if err != nil {
			return Review{}, err
		}
		review.Decisions = append(review.Decisions, d)
	}
	return review, rows.Err()
}

func (s *Store) Submit(ctx context.Context, actor Actor, in Submission) (Request, error) {
	if !actor.Roles.Has(Maker) {
		return Request{}, ErrForbidden
	}
	if in.Operation != "create" && in.Operation != "update" && in.Operation != "delete" {
		return Request{}, problem(400, "Choose create, update or delete.")
	}
	r := Request{Proposal: Proposal{ID: randomID(), CompanyID: actor.CompanyID, MakerID: actor.ID, Operation: in.Operation, AssetID: in.AssetID}, State: PendingChecker}
	if in.Operation != "delete" {
		fields, err := normalizeFields(in.Fields)
		if err != nil {
			return Request{}, err
		}
		r.After = fields
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, Maker, false)
		if err != nil {
			return err
		}
		if in.Operation == "create" {
			r.AssetID = randomID()
		} else {
			a, err := getAsset(ctx, tx, actor.CompanyID, in.AssetID)
			if err != nil {
				return err
			}
			if in.Version != a.Version {
				return problem(409, "The asset changed. Open the current asset and submit again.")
			}
			r.Before, r.BaseVersion = a.Fields, a.Version
		}
		if r.Before == r.After {
			return problem(400, "Change at least one asset field before submitting.")
		}
		r.Digest = proposalDigest(r.Proposal)
		r.SubmittedAt = s.now()
		_, err = tx.ExecContext(ctx, `INSERT INTO requests(id,company_id,asset_id,maker_id,operation,base_version,before_data,after_data,digest,state,submitted_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, r.ID, r.CompanyID, r.AssetID, r.MakerID, r.Operation, r.BaseVersion,
			r.Before, r.After, r.Digest, r.State, r.SubmittedAt)
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, requestEvent(actor, r, "request.submitted"))
	})
	return r, err
}

func requestEvent(a Actor, r Request, action string) Event {
	e := event(a, "request", r.ID, action)
	e.RequestID, e.AssetID = r.ID, r.AssetID
	e.Detail = map[string]any{"digest": r.Digest, "operation": r.Operation, "state": r.State}
	return e
}

func eligible(ctx context.Context, db rowSource, company, id string, role Role) (bool, error) {
	var ok bool
	err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE company_id=$1 AND id=$2 AND deleted_at IS NULL AND roles & $3<>0)",
		company, id, role).Scan(&ok)
	return ok, err
}

func staleReason(ctx context.Context, tx *sql.Tx, r Request) (string, error) {
	if r.Digest != proposalDigest(r.Proposal) {
		return "The stored proposal changed after submission.", nil
	}
	if r.Operation != "create" {
		a, err := getAsset(ctx, tx, r.CompanyID, r.AssetID)
		if errors.Is(err, ErrMissing) || (err == nil && a.Version != r.BaseVersion) {
			return "The asset changed after submission.", nil
		}
		if err != nil {
			return "", err
		}
	}
	if r.Operation != "delete" {
		var exists bool
		err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE company_id=$1 AND tag=$2 AND id<>$3 AND removed_at IS NULL)",
			r.CompanyID, r.After.Tag, r.AssetID).Scan(&exists)
		if err != nil {
			return "", err
		}
		if exists {
			return "That asset tag is already in use.", nil
		}
	}
	return "", nil
}

func (s *Store) closeStale(ctx context.Context, tx *sql.Tx, actor Actor, r Request, reason string) error {
	r.State = Invalidated
	if _, err := tx.ExecContext(ctx, "UPDATE requests SET state=$3,reason=$4 WHERE company_id=$1 AND id=$2",
		r.CompanyID, r.ID, r.State, reason); err != nil {
		return err
	}
	e := requestEvent(actor, r, "request.invalidated")
	e.Detail["reason"] = reason
	return s.audit(ctx, tx, e)
}

func (s *Store) invalidateAuthority(ctx context.Context, tx *sql.Tx, actor Actor, id string, lost Role) error {
	if lost&(Maker|Checker) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+requestColumns+` FROM requests r WHERE company_id=$1
		AND state IN ('pending_checker','pending_signer') AND (
			($3 AND maker_id=$2) OR ($4 AND EXISTS(SELECT 1 FROM decisions d WHERE d.request_id=r.id AND d.stage='checker' AND d.actor_id=$2)))`,
		actor.CompanyID, id, lost.Has(Maker), lost.Has(Checker))
	if err != nil {
		return err
	}
	var requests []Request
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			rows.Close()
			return err
		}
		requests = append(requests, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, r := range requests {
		if err := s.closeStale(ctx, tx, actor, r, "A participant no longer has the required authority."); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Decide(ctx context.Context, actor Actor, id, stage, choice, reason string) (Decision, error) {
	needed, pending, next := Checker, PendingChecker, PendingSigner
	switch stage {
	case "checker":
	case "signer":
		needed, pending, next = Signer, PendingSigner, Applied
	default:
		return Decision{}, ErrMissing
	}
	if choice != "approve" && choice != "reject" {
		return Decision{}, problem(400, "Choose approve or reject.")
	}
	reason = strings.TrimSpace(reason)
	if choice == "reject" && (reason == "" || len(reason) > 1000) {
		return Decision{}, problem(400, "Enter a rejection reason of 1–1000 bytes.")
	}
	if choice == "approve" {
		reason = ""
	}
	var result Decision
	var transitionErr error
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		actor, err := s.authorize(ctx, tx, actor, needed, false)
		if err != nil {
			return err
		}
		r, err := scanRequest(tx.QueryRowContext(ctx, "SELECT "+requestColumns+" FROM requests r WHERE r.company_id=$1 AND r.id=$2 FOR UPDATE", actor.CompanyID, id))
		if err != nil {
			return err
		}
		if r.MakerID == actor.ID {
			return ErrForbidden
		}
		previous, err := getDecision(ctx, tx, r.CompanyID, r.ID, stage)
		if err == nil && previous.ActorID == actor.ID && previous.Choice == choice && previous.Reason == reason {
			result = previous
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if r.State != pending {
			return problem(409, "The request is no longer at this approval stage.")
		}
		makerOK, err := eligible(ctx, tx, r.CompanyID, r.MakerID, Maker)
		if err != nil {
			return err
		}
		authorityOK := makerOK
		if stage == "signer" {
			check, err := getDecision(ctx, tx, r.CompanyID, r.ID, "checker")
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if check.ActorID == actor.ID {
				return ErrForbidden
			}
			checkerOK, err := eligible(ctx, tx, r.CompanyID, check.ActorID, Checker)
			if err != nil {
				return err
			}
			authorityOK = authorityOK && checkerOK && check.ActorID != r.MakerID && check.Choice == "approve" && check.Digest == r.Digest
		}
		if choice == "reject" {
			next = Rejected
		}
		stale := ""
		if !authorityOK {
			stale = "The required approval authority is no longer valid."
		} else if choice == "approve" {
			stale, err = staleReason(ctx, tx, r)
			if err != nil {
				return err
			}
		}
		if stale != "" {
			transitionErr = problem(409, stale)
			return s.closeStale(ctx, tx, actor, r, stale)
		}
		now := s.now()
		result = Decision{Stage: stage, ActorID: actor.ID, Choice: choice, Digest: r.Digest, Reason: reason, Result: next, When: now}
		if _, err := tx.ExecContext(ctx, `INSERT INTO decisions(company_id,request_id,stage,actor_id,decision,digest,reason,result_state,decided_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, r.CompanyID, r.ID, stage, actor.ID, choice, r.Digest, reason, next, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE requests SET state=$3,reason=$4 WHERE company_id=$1 AND id=$2", r.CompanyID, r.ID, next, reason); err != nil {
			return err
		}
		r.State = next
		action := "approval.checked"
		switch next {
		case Applied:
			action = "approval.signed"
		case Rejected:
			action = "approval.rejected"
		}
		e := requestEvent(actor, r, action)
		e.Detail["stage"] = stage
		if reason != "" {
			e.Detail["reason"] = reason
		}
		if err := s.audit(ctx, tx, e); err != nil || next != Applied {
			return err
		}
		return s.apply(ctx, tx, actor, r)
	})
	if err != nil {
		return Decision{}, err
	}
	return result, transitionErr
}

func (s *Store) apply(ctx context.Context, tx *sql.Tx, actor Actor, r Request) error {
	f := r.After
	var query string
	args := []any{r.CompanyID, r.AssetID}
	switch r.Operation {
	case "create":
		query = "INSERT INTO assets(company_id,id,tag,name,category,status,location,version) VALUES($1,$2,$3,$4,$5,$6,$7,1)"
		args = append(args, f.Tag, f.Name, f.Category, f.Status, f.Location)
	case "update":
		query = "UPDATE assets SET tag=$3,name=$4,category=$5,status=$6,location=$7,version=version+1 WHERE company_id=$1 AND id=$2 AND version=$8 AND removed_at IS NULL"
		args = append(args, f.Tag, f.Name, f.Category, f.Status, f.Location, r.BaseVersion)
	case "delete":
		query = "UPDATE assets SET removed_at=$3,version=version+1 WHERE company_id=$1 AND id=$2 AND version=$4 AND removed_at IS NULL"
		args = append(args, s.now(), r.BaseVersion)
	}
	if err := one(tx.ExecContext(ctx, query, args...)); err != nil {
		return err
	}
	e := event(actor, "asset", r.AssetID, "asset."+map[string]string{"create": "created", "update": "updated", "delete": "deleted"}[r.Operation])
	e.RequestID, e.AssetID = r.ID, r.AssetID
	e.Detail = map[string]any{"digest": r.Digest, "executor": "workflow", "version": r.BaseVersion + 1}
	return s.audit(ctx, tx, e)
}
