// Package audit writes audit events as hash chains (platform, per organization, per app) shared by every service.
// Record locks the chain head, numbers the event, hashes it and saves the event, its detail row and the new head in the
// caller's transaction, or in its own on a plain connection. The detail row holds the before and after values and the
// caller's client from ClientInfo; the chain covers only their fingerprint, which DetailDigest recomputes.
package audit

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"net/netip"
	"strconv"
	"time"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

// ChainHeadRow is one row of the audit_chain_head table: the last number and hash of one trail.
type ChainHeadRow struct {
	bun.BaseModel `bun:"table:audit_chain_head,alias:audit_chain_head"`

	ScopeType string `bun:"scope_type,pk"`
	ScopeID   int    `bun:"scope_id,pk"`
	Seq       int64  `bun:"seq"`
	Hash      []byte `bun:"hash"`
}

// EventRow is one row of the audit_event table: one hashed entry of a trail.
type EventRow struct {
	bun.BaseModel `bun:"table:audit_event,alias:audit_event"`

	ScopeType    string    `bun:"scope_type,pk"`
	ScopeID      int       `bun:"scope_id,pk"`
	Seq          int64     `bun:"seq,pk"`
	OccurredAt   time.Time `bun:"occurred_at,nullzero,default:now()"`
	ActorType    string    `bun:"actor_type"`
	ActorID      *string   `bun:"actor_id"`
	Action       string    `bun:"action"`
	TargetType   *string   `bun:"target_type"`
	TargetID     *string   `bun:"target_id"`
	RequestID    *string   `bun:"request_id"`
	Reason       *string   `bun:"reason"`
	DetailDigest []byte    `bun:"detail_digest"`
	PrevHash     []byte    `bun:"prev_hash"`
	Hash         []byte    `bun:"hash"`
}

// EventDetailRow is one row of the audit_event_detail table: the erasable part of an event.
type EventDetailRow struct {
	bun.BaseModel `bun:"table:audit_event_detail,alias:audit_event_detail"`

	ScopeType string          `bun:"scope_type,pk"`
	ScopeID   int             `bun:"scope_id,pk"`
	Seq       int64           `bun:"seq,pk"`
	Before    json.RawMessage `bun:"before,type:jsonb"`
	After     json.RawMessage `bun:"after,type:jsonb"`
	IP        *string         `bun:"ip,type:inet"`
	UserAgent *string         `bun:"user_agent"`
	DeviceID  *string         `bun:"device_id"`
	ErasedAt  *time.Time      `bun:"erased_at"`
}

// These are the three kinds of audit trail a change can belong to.
const (
	ScopePlatform = "platform"
	ScopeOrg      = "org"
	ScopeApp      = "app"
)

// These are the kinds of caller that can appear in the audit trail.
const (
	ActorConsoleUser  = "console_user"
	ActorAPIKey       = "api_key"
	ActorAgent        = "agent"
	ActorPlatformUser = "platform_user"
	ActorSystem       = "system"
)

// Actor says who made a change.
type Actor struct {
	Type string
	ID   string
}

// Client is where a request came from: its address, its browser or library, and the device id the client sent.
type Client struct {
	IP        string `json:"ip"`
	UserAgent string `json:"user_agent"`
	DeviceID  string `json:"device_id"`
}

// clientKey is the private key under which the request's client is saved on a context.
type clientKey struct{}

// WithClient returns ctx carrying where the request came from, so every event recorded with it names that client.
func WithClient(ctx context.Context, c Client) context.Context {
	return context.WithValue(ctx, clientKey{}, c)
}

// ClientFrom returns where the request behind ctx came from, or an empty client for work no request started.
func ClientFrom(ctx context.Context) Client {
	c, _ := ctx.Value(clientKey{}).(Client)
	return c
}

// Event describes one change to write to the audit trail.
type Event struct {
	ScopeType  string
	ScopeID    int
	Actor      Actor
	Action     string
	TargetType string
	TargetID   string
	Reason     string
	Before     any
	After      any
}

// detail is the erasable part of an event that is hashed into the chain.
type detail struct {
	Before json.RawMessage
	After  json.RawMessage
	Client Client
}

// Platform returns an event in the single platform-wide trail.
func Platform(actor Actor, action, targetType, targetID string) Event {
	return Event{ScopeType: ScopePlatform, Actor: actor, Action: action, TargetType: targetType, TargetID: targetID}
}

// Org returns an event in one organization's trail.
func Org(orgID int, actor Actor, action, targetType, targetID string) Event {
	return Event{ScopeType: ScopeOrg, ScopeID: orgID, Actor: actor, Action: action, TargetType: targetType, TargetID: targetID}
}

// App returns an event in one app's trail.
func App(appID int, actor Actor, action, targetType, targetID string) Event {
	return Event{ScopeType: ScopeApp, ScopeID: appID, Actor: actor, Action: action, TargetType: targetType, TargetID: targetID}
}

// With returns the event with the values before and after the change attached.
func (e Event) With(before, after any) Event {
	e.Before, e.After = before, after
	return e
}

// Because returns the event with the reason the caller gave attached.
func (e Event) Because(reason string) Event {
	e.Reason = reason
	return e
}

// OnPlatform returns a copy of the event for the platform-wide trail, so a staff change to a tenant shows in both.
func (e Event) OnPlatform() Event {
	e.ScopeType, e.ScopeID = ScopePlatform, 0
	return e
}

// Record appends the event to its hash chain; call it inside the same transaction as the change it describes. Given a plain connection it opens a transaction of its own, so writers at the same moment wait their turn on the chain head.
func Record(ctx context.Context, tx bun.IDB, e Event) error {
	if db, ok := tx.(*bun.DB); ok {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return record(ctx, tx, e)
		})
	}
	return record(ctx, tx, e)
}

// record locks the chain head and saves the event, its detail row and the new head; the lock holds until the transaction ends.
func record(ctx context.Context, tx bun.IDB, e Event) error {
	d, err := newDetail(e, ClientFrom(ctx))
	if err != nil {
		return err
	}
	digest, err := d.digest()
	if err != nil {
		return err
	}
	head, err := lockHead(ctx, tx, e.ScopeType, e.ScopeID)
	if err != nil {
		return err
	}
	row := EventRow{
		ScopeType:    e.ScopeType,
		ScopeID:      e.ScopeID,
		Seq:          head.Seq + 1,
		OccurredAt:   time.Now().UTC().Truncate(time.Microsecond),
		ActorType:    e.Actor.Type,
		ActorID:      optional(e.Actor.ID),
		Action:       e.Action,
		TargetType:   optional(e.TargetType),
		TargetID:     optional(e.TargetID),
		RequestID:    optional(logger.RequestIDFromContext(ctx)),
		Reason:       optional(e.Reason),
		DetailDigest: digest,
		PrevHash:     head.Hash,
	}
	row.Hash = Hash(row)
	if _, err := tx.NewInsert().Model(&row).Exec(ctx); err != nil {
		return fmt.Errorf("audit: insert event: %w", err)
	}
	detailRow := EventDetailRow{
		ScopeType: row.ScopeType,
		ScopeID:   row.ScopeID,
		Seq:       row.Seq,
		Before:    d.Before,
		After:     d.After,
		IP:        optional(d.Client.IP),
		UserAgent: optional(d.Client.UserAgent),
		DeviceID:  optional(d.Client.DeviceID),
	}
	if _, err := tx.NewInsert().Model(&detailRow).Exec(ctx); err != nil {
		return fmt.Errorf("audit: insert detail: %w", err)
	}
	head.Seq, head.Hash = row.Seq, row.Hash
	if _, err := tx.NewUpdate().Model(head).Column("seq", "hash").WherePK().Exec(ctx); err != nil {
		return fmt.Errorf("audit: move chain head: %w", err)
	}
	return nil
}

// lockHead makes sure the chain head for a scope exists and locks it until the transaction ends.
func lockHead(ctx context.Context, tx bun.IDB, scopeType string, scopeID int) (*ChainHeadRow, error) {
	head := &ChainHeadRow{ScopeType: scopeType, ScopeID: scopeID, Hash: []byte{}}
	if _, err := tx.NewInsert().Model(head).On("conflict (scope_type, scope_id) do nothing").Exec(ctx); err != nil {
		return nil, fmt.Errorf("audit: create chain head: %w", err)
	}
	if err := tx.NewSelect().Model(head).WherePK().For("update").Scan(ctx); err != nil {
		return nil, fmt.Errorf("audit: lock chain head: %w", err)
	}
	return head, nil
}

// Hash computes the chain hash of an event from the previous hash and every field of the event.
func Hash(e EventRow) []byte {
	h := sha256.New()
	for _, part := range [][]byte{
		e.PrevHash,
		[]byte(e.ScopeType),
		[]byte(strconv.Itoa(e.ScopeID)),
		[]byte(strconv.FormatInt(e.Seq, 10)),
		[]byte(e.OccurredAt.UTC().Format(time.RFC3339Nano)),
		[]byte(e.ActorType),
		[]byte(value(e.ActorID)),
		[]byte(e.Action),
		[]byte(value(e.TargetType)),
		[]byte(value(e.TargetID)),
		[]byte(value(e.RequestID)),
		[]byte(value(e.Reason)),
		e.DetailDigest,
	} {
		writePart(h, part)
	}
	return h.Sum(nil)
}

// newDetail turns the before and after values of an event into stored JSON and puts the client's address in its standard form.
func newDetail(e Event, client Client) (detail, error) {
	before, err := encode(e.Before)
	if err != nil {
		return detail{}, err
	}
	after, err := encode(e.After)
	if err != nil {
		return detail{}, err
	}
	if addr, err := netip.ParseAddr(client.IP); err == nil {
		client.IP = addr.String()
	}
	return detail{Before: before, After: after, Client: client}, nil
}

// digest returns the fingerprint of the detail that the chain hash covers.
func (d detail) digest() ([]byte, error) {
	return DetailDigest(d.Before, d.After, d.Client)
}

// DetailDigest fingerprints an event's detail in a form that can be recomputed from the stored rows.
func DetailDigest(before, after json.RawMessage, client Client) ([]byte, error) {
	h := sha256.New()
	for _, part := range []json.RawMessage{before, after} {
		canonical, err := canonicalJSON(part)
		if err != nil {
			return nil, err
		}
		writePart(h, canonical)
	}
	for _, part := range []string{client.IP, client.UserAgent, client.DeviceID} {
		writePart(h, []byte(part))
	}
	return h.Sum(nil), nil
}

// canonicalJSON rewrites JSON with sorted keys and no spacing so the same value always gives the same bytes.
func canonicalJSON(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("audit: decode detail: %w", err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("audit: encode detail: %w", err)
	}
	return out, nil
}

// writePart adds one length-prefixed piece to a hash so pieces cannot run into each other.
func writePart(h hash.Hash, part []byte) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(part)))
	h.Write(size[:])
	h.Write(part)
}

// encode turns a value into JSON, or nothing when the value is absent.
func encode(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("audit: encode detail: %w", err)
	}
	return raw, nil
}

// optional returns nil for empty text so the column is stored as null.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// value returns the text behind a pointer, or empty text when there is none.
func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
