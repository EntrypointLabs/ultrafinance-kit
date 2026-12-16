// Package staffapproval is the shared two-person rule for staff actions that move money or cannot be undone. One
// staff member opens a request for an exact action and payload; it runs only once enough different staff approved it.
// The requester's opening counts as their approval, so two approvals means a second person; each person decides once,
// and the action itself runs at most once because only an approved request can be marked executed.
package staffapproval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
)

// These are the states a request moves through.
const (
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusRejected = "rejected"
	StatusExecuted = "executed"
)

// These are the decisions a staff member can make on a request.
const (
	DecisionApprove = "approve"
	DecisionReject  = "reject"
)

// targetType is the audit target type of a request.
const targetType = "staff_approval"

// maxApprovals is the most approvals a request may ask for.
const maxApprovals = 5

var ErrKeyReused = httperror.New(http.StatusConflict, "idempotency_key_reused", "this Idempotency-Key was already used for a different request")

var ErrOwnRequest = httperror.New(http.StatusConflict, "own_request", "the person who asked for this cannot approve it")

var ErrNotPending = httperror.New(http.StatusConflict, "not_pending", "this request is no longer waiting for approval")

var ErrNotApproved = httperror.New(http.StatusConflict, "not_approved", "this request has not been approved")

var ErrNotFound = httperror.NotFound("approval request not found")

var ErrInvalid = httperror.Unprocessable("an approval request needs a service, action, target, key, reason, requester and 1 to 5 approvals")

// Request is one row of the staff_approval table: an exact action waiting for, or done after, staff approval.
type Request struct {
	bun.BaseModel `bun:"table:staff_approval,alias:staff_approval"`

	ID                uuid.UUID       `bun:"id,pk,type:uuid"`
	Service           string          `bun:"service,notnull"`
	Action            string          `bun:"action,notnull"`
	TargetType        string          `bun:"target_type,notnull"`
	TargetID          string          `bun:"target_id,notnull"`
	IdempotencyKey    string          `bun:"idempotency_key,notnull"`
	Payload           json.RawMessage `bun:"payload,type:jsonb,notnull"`
	PayloadDigest     []byte          `bun:"payload_digest,notnull"`
	Reason            string          `bun:"reason,notnull"`
	ApprovalsRequired int16           `bun:"approvals_required,notnull"`
	Status            string          `bun:"status,notnull"`
	RequestedBy       uuid.UUID       `bun:"requested_by,type:uuid,notnull"`
	Result            json.RawMessage `bun:"result,type:jsonb"`
	DecidedAt         *time.Time      `bun:"decided_at"`
	ExecutedAt        *time.Time      `bun:"executed_at"`
	CreatedAt         time.Time       `bun:"created_at,notnull"`
	UpdatedAt         time.Time       `bun:"updated_at,notnull"`
}

// Decision is one row of the staff_approval_decision table: one staff member's single decision on a request.
type Decision struct {
	bun.BaseModel `bun:"table:staff_approval_decision,alias:staff_approval_decision"`

	StaffApprovalID uuid.UUID `bun:"staff_approval_id,pk,type:uuid"`
	PlatformUserID  uuid.UUID `bun:"platform_user_id,pk,type:uuid"`
	Decision        string    `bun:"decision,notnull"`
	Note            *string   `bun:"note"`
	CreatedAt       time.Time `bun:"created_at,notnull"`
}

// Proposal is what a staff member asks to be done: the action, what it acts on, its exact payload and how many staff must approve.
type Proposal struct {
	Service           string
	Action            string
	TargetType        string
	TargetID          string
	IdempotencyKey    string
	Payload           any
	Reason            string
	ApprovalsRequired int
	RequestedBy       uuid.UUID
}

// Filter narrows a list of requests; empty fields match everything.
type Filter struct {
	Service    string
	Status     string
	Action     string
	TargetType string
	TargetID   string
}

// Open records a proposal and its requester's approval, or returns the request already made with the same key; created reports whether it is new.
func Open(ctx context.Context, tx bun.IDB, p Proposal) (Request, bool, error) {
	if p.Service == "" || p.Action == "" || p.TargetType == "" || p.TargetID == "" || p.IdempotencyKey == "" || p.Reason == "" ||
		p.RequestedBy == uuid.Nil || p.ApprovalsRequired < 1 || p.ApprovalsRequired > maxApprovals {
		return Request{}, false, ErrInvalid
	}
	payload, digest, err := Digest(p.Payload)
	if err != nil {
		return Request{}, false, err
	}
	if err := lock.AdvisoryXact(ctx, tx, "staff_approval:"+p.Service+":"+p.Action+":"+p.IdempotencyKey); err != nil {
		return Request{}, false, err
	}
	var existing Request
	err = tx.NewSelect().Model(&existing).
		Where("service = ?", p.Service).Where("action = ?", p.Action).Where("idempotency_key = ?", p.IdempotencyKey).
		Scan(ctx)
	if err == nil {
		if !bytes.Equal(existing.PayloadDigest, digest) || existing.TargetID != p.TargetID || existing.RequestedBy != p.RequestedBy {
			return Request{}, false, ErrKeyReused
		}
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Request{}, false, fmt.Errorf("staffapproval: read request: %w", err)
	}
	now := time.Now().UTC()
	req := Request{
		ID: uuid.Must(uuid.NewV7()), Service: p.Service, Action: p.Action, TargetType: p.TargetType, TargetID: p.TargetID,
		IdempotencyKey: p.IdempotencyKey, Payload: payload, PayloadDigest: digest, Reason: p.Reason,
		ApprovalsRequired: int16(p.ApprovalsRequired), Status: StatusPending, RequestedBy: p.RequestedBy, CreatedAt: now, UpdatedAt: now,
	}
	if p.ApprovalsRequired == 1 {
		req.Status, req.DecidedAt = StatusApproved, &now
	}
	if _, err := tx.NewInsert().Model(&req).Exec(ctx); err != nil {
		return Request{}, false, fmt.Errorf("staffapproval: insert request: %w", err)
	}
	if err := decide(ctx, tx, req.ID, p.RequestedBy, DecisionApprove, "", now); err != nil {
		return Request{}, false, err
	}
	event := audit.Platform(staff(p.RequestedBy), p.Action+".requested", targetType, req.ID.String()).With(nil, req).Because(p.Reason)
	return req, true, audit.Record(ctx, tx, event)
}

// Approve records one staff member's approval and approves the request once enough different staff have; a repeat by the same person changes nothing, and ready reports whether this call approved it.
func Approve(ctx context.Context, tx bun.IDB, id, by uuid.UUID, note string) (Request, bool, error) {
	req, err := lockRequest(ctx, tx, id)
	if err != nil {
		return Request{}, false, err
	}
	if by == req.RequestedBy {
		return req, false, ErrOwnRequest
	}
	decided, err := hasDecided(ctx, tx, id, by)
	if err != nil {
		return Request{}, false, err
	}
	if decided {
		return req, false, nil
	}
	if req.Status != StatusPending {
		return req, false, ErrNotPending
	}
	now := time.Now().UTC()
	if err := decide(ctx, tx, id, by, DecisionApprove, note, now); err != nil {
		return Request{}, false, err
	}
	approvals, err := tx.NewSelect().Model((*Decision)(nil)).
		Where("staff_approval_id = ?", id).Where("decision = ?", DecisionApprove).Count(ctx)
	if err != nil {
		return Request{}, false, fmt.Errorf("staffapproval: count approvals: %w", err)
	}
	ready := approvals >= int64(req.ApprovalsRequired)
	before := req
	if ready {
		req.Status, req.DecidedAt = StatusApproved, &now
	}
	req.UpdatedAt = now
	if _, err := tx.NewUpdate().Model(&req).Column("status", "decided_at", "updated_at").WherePK().Where("status = ?", StatusPending).Exec(ctx); err != nil {
		return Request{}, false, fmt.Errorf("staffapproval: update request: %w", err)
	}
	event := audit.Platform(staff(by), req.Action+".approved", targetType, id.String()).With(statusOf(before), statusOf(req)).Because(note)
	return req, ready, audit.Record(ctx, tx, event)
}

// Reject closes a pending request so it never runs; the requester may withdraw their own, and anyone who already decided keeps their first decision.
func Reject(ctx context.Context, tx bun.IDB, id, by uuid.UUID, note string) (Request, error) {
	req, err := lockRequest(ctx, tx, id)
	if err != nil {
		return Request{}, err
	}
	if req.Status == StatusRejected {
		return req, nil
	}
	if req.Status != StatusPending {
		return req, ErrNotPending
	}
	now := time.Now().UTC()
	if by != req.RequestedBy {
		decided, err := hasDecided(ctx, tx, id, by)
		if err != nil || decided {
			return req, err
		}
		if err := decide(ctx, tx, id, by, DecisionReject, note, now); err != nil {
			return Request{}, err
		}
	}
	before := req
	req.Status, req.DecidedAt, req.UpdatedAt = StatusRejected, &now, now
	if _, err := tx.NewUpdate().Model(&req).Column("status", "decided_at", "updated_at").WherePK().Where("status = ?", StatusPending).Exec(ctx); err != nil {
		return Request{}, fmt.Errorf("staffapproval: reject request: %w", err)
	}
	event := audit.Platform(staff(by), req.Action+".rejected", targetType, id.String()).With(statusOf(before), statusOf(req)).Because(note)
	return req, audit.Record(ctx, tx, event)
}

// MarkExecuted records that an approved request's action ran, with its result; only an approved request moves, so the action is recorded once.
func MarkExecuted(ctx context.Context, tx bun.IDB, id uuid.UUID, result any) (Request, error) {
	req, err := lockRequest(ctx, tx, id)
	if err != nil {
		return Request{}, err
	}
	if req.Status != StatusApproved {
		return req, ErrNotApproved
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return Request{}, fmt.Errorf("staffapproval: encode result: %w", err)
	}
	now := time.Now().UTC()
	req.Status, req.Result, req.ExecutedAt, req.UpdatedAt = StatusExecuted, raw, &now, now
	if _, err := tx.NewUpdate().Model(&req).Column("status", "result", "executed_at", "updated_at").WherePK().Where("status = ?", StatusApproved).Exec(ctx); err != nil {
		return Request{}, fmt.Errorf("staffapproval: mark executed: %w", err)
	}
	event := audit.Platform(audit.Actor{Type: audit.ActorSystem, ID: req.Service}, req.Action+".executed", targetType, id.String()).With(nil, result)
	return req, audit.Record(ctx, tx, event)
}

// Get returns one request and its decisions in the order they were made.
func Get(ctx context.Context, db bun.IDB, id uuid.UUID) (Request, []Decision, error) {
	var req Request
	if err := db.NewSelect().Model(&req).Where("id = ?", id).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Request{}, nil, ErrNotFound
		}
		return Request{}, nil, fmt.Errorf("staffapproval: read request: %w", err)
	}
	decisions, err := Decisions(ctx, db, id)
	return req, decisions, err
}

// Decisions returns every decision on a request in the order they were made.
func Decisions(ctx context.Context, db bun.IDB, id uuid.UUID) ([]Decision, error) {
	var rows []Decision
	if err := db.NewSelect().Model(&rows).Where("staff_approval_id = ?", id).Order("created_at", "platform_user_id").Scan(ctx); err != nil {
		return nil, fmt.Errorf("staffapproval: read decisions: %w", err)
	}
	return rows, nil
}

// List returns up to limit requests matching f with ids below before (none for the first page), newest first.
func List(ctx context.Context, db bun.IDB, f Filter, before uuid.UUID, limit int) ([]Request, error) {
	var rows []Request
	q := db.NewSelect().Model(&rows).OrderExpr("id DESC").Limit(int64(limit))
	if f.Service != "" {
		q = q.Where("service = ?", f.Service)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Action != "" {
		q = q.Where("action = ?", f.Action)
	}
	if f.TargetType != "" {
		q = q.Where("target_type = ?", f.TargetType)
	}
	if f.TargetID != "" {
		q = q.Where("target_id = ?", f.TargetID)
	}
	if before != uuid.Nil {
		q = q.Where("id < ?", before)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, fmt.Errorf("staffapproval: list requests: %w", err)
	}
	return rows, nil
}

// Decode reads a request's payload into v.
func (r Request) Decode(v any) error {
	if err := json.Unmarshal(r.Payload, v); err != nil {
		return fmt.Errorf("staffapproval: decode payload: %w", err)
	}
	return nil
}

// Digest encodes a payload as JSON and returns it with its SHA-256, so a retry with the same key must carry the same payload.
func Digest(payload any) (json.RawMessage, []byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, fmt.Errorf("staffapproval: encode payload: %w", err)
	}
	sum := sha256.Sum256(raw)
	return raw, sum[:], nil
}

// lockRequest reads a request for update, so decisions on one request take turns.
func lockRequest(ctx context.Context, tx bun.IDB, id uuid.UUID) (Request, error) {
	var req Request
	if err := tx.NewSelect().Model(&req).Where("id = ?", id).For("UPDATE").Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Request{}, ErrNotFound
		}
		return Request{}, fmt.Errorf("staffapproval: lock request: %w", err)
	}
	return req, nil
}

// hasDecided reports whether a staff member already decided on a request.
func hasDecided(ctx context.Context, tx bun.IDB, id, by uuid.UUID) (bool, error) {
	ok, err := tx.NewSelect().Model((*Decision)(nil)).Where("staff_approval_id = ?", id).Where("platform_user_id = ?", by).Exists(ctx)
	if err != nil {
		return false, fmt.Errorf("staffapproval: read decision: %w", err)
	}
	return ok, nil
}

// decide writes one staff member's decision; the table's key allows one per person.
func decide(ctx context.Context, tx bun.IDB, id, by uuid.UUID, decision, note string, at time.Time) error {
	row := Decision{StaffApprovalID: id, PlatformUserID: by, Decision: decision, CreatedAt: at}
	if note != "" {
		row.Note = &note
	}
	if _, err := tx.NewInsert().Model(&row).Exec(ctx); err != nil {
		return fmt.Errorf("staffapproval: record decision: %w", err)
	}
	return nil
}

// staff returns the audit actor for a staff member.
func staff(id uuid.UUID) audit.Actor {
	return audit.Actor{Type: audit.ActorPlatformUser, ID: id.String()}
}

// statusView is what the audit trail records of a request's state.
type statusView struct {
	Status string `json:"status"`
}

// statusOf returns the part of a request the audit trail compares before and after a decision.
func statusOf(r Request) statusView {
	return statusView{Status: r.Status}
}
