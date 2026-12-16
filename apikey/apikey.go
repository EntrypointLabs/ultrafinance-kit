// Package apikey checks API keys: the secret must match its stored SHA-256 hash, the key must not be expired, and the
// caller's address or website must be on both the app's list and the key's own list where either is set. An agent
// key's agent must be active and not expired, and the key comes back with the agent's allowance. The app must accept the key.
// Last use is recorded at most once per interval, and a failure to record it never refuses the request.
package apikey

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// These are the key kinds, the header a mobile app names itself with, and the statuses the checks read.
const (
	KindSecret      = "secret"
	KindPublishable = "publishable"
	KindAgent       = "agent"
	BundleIDHeader  = "X-UF-Bundle-Id"
	modeLive        = "live"
	appStatusDraft  = "draft"
	appStatusLive   = "live"
	agentActive     = "active"
	keyIDPrefix     = "uf_"
	maxKeyIDLength  = 64
)

// These are the error codes sent when a key is refused because of where the request came from, because a test key tried to write, or because its agent has expired or may not use the channel, and the target type audit events name a key by.
const (
	CodeIPNotAllowed      = "ip_not_allowed"
	CodeOriginNotAllowed  = "origin_not_allowed"
	CodeTestKeyReadOnly   = "test_key_read_only"
	CodeAgentExpired      = "agent_expired"
	CodeAgentAccessDenied = "agent_access_denied"
	AuditTarget           = "api_key"
)

var ErrDenied = errors.New("apikey: key refused")

var ErrAppUnavailable = errors.New("apikey: this app cannot be used with this key right now")

var ErrAgentInactive = errors.New("apikey: this agent is paused or retired")

var ErrAgentExpired = errors.New("apikey: this agent's access has expired")

var ErrIPNotAllowed = errors.New("apikey: this key cannot be used from this address")

var ErrOriginNotAllowed = errors.New("apikey: this key cannot be used from this website")

var errWrongSecret = fmt.Errorf("%w: wrong secret", ErrDenied)

// Row is one row of the api_key table.
type Row struct {
	bun.BaseModel `bun:"table:api_key,alias:api_key"`

	AppID            int        `bun:"app_id,pk"`
	ID               uuid.UUID  `bun:"id,pk,nullzero,default:uuidv7()"`
	Kind             string     `bun:"kind"`
	KeyID            string     `bun:"key_id"`
	SecretHash       []byte     `bun:"secret_hash"`
	AgentID          *uuid.UUID `bun:"agent_id"`
	Label            string     `bun:"label"`
	Scopes           []string   `bun:"scopes,array,nullzero,default:'{}'"`
	AllowedIPs       []string   `bun:"allowed_ips,array,type:cidr[]"`
	AllowedOrigins   []string   `bun:"allowed_origins,array"`
	AllowedBundleIDs []string   `bun:"allowed_bundle_ids,array"`
	CreatedBy        uuid.UUID  `bun:"created_by"`
	RotatedFrom      *uuid.UUID `bun:"rotated_from"`
	LastUsedAt       *time.Time `bun:"last_used_at"`
	LastUsedIP       *string    `bun:"last_used_ip,type:inet"`
	ExpiresAt        *time.Time `bun:"expires_at"`
	RevokedAt        *time.Time `bun:"revoked_at"`
	RevokedReason    *string    `bun:"revoked_reason"`
	CreatedAt        time.Time  `bun:"created_at,nullzero,default:now()"`

	AppAllowedIPs         []string `bun:"app_allowed_ips,array,scanonly"`
	AppAllowedOrigins     []string `bun:"app_allowed_origins,array,scanonly"`
	AgentSpendLimitUSDDay *string  `bun:"agent_spend_limit_usd_day,scanonly"`
	AgentOrderLimitUSD    *string  `bun:"agent_order_limit_usd,scanonly"`
	AgentMaxLeverage      *string  `bun:"agent_max_leverage,scanonly"`
	AgentAllowedMarkets   []string `bun:"agent_allowed_markets,array,scanonly"`
	AgentAccess           string   `bun:"agent_access,scanonly"`
}

// These are the channels an agent's keys may be used on.
const (
	AgentAccessAPI  = "api"
	AgentAccessMCP  = "mcp"
	AgentAccessBoth = "both"
)

// agentAllowance is what the agent table says an agent's keys may do.
type agentAllowance struct {
	SpendLimitUSDDay *string    `bun:"spend_limit_usd_day"`
	OrderLimitUSD    *string    `bun:"order_limit_usd"`
	MaxLeverage      *string    `bun:"max_leverage"`
	AllowedMarkets   []string   `bun:"allowed_markets,array"`
	Access           string     `bun:"access"`
	ExpiresAt        *time.Time `bun:"expires_at"`
}

// AllowsChannel reports whether a key may be used on the MCP channel when mcp is set, or on the REST API otherwise; only an agent key can be limited to one.
func (r Row) AllowsChannel(mcp bool) bool {
	switch r.AgentAccess {
	case AgentAccessAPI:
		return !mcp
	case AgentAccessMCP:
		return mcp
	}
	return true
}

// App is any bun model of the app table that can tell its status; Verify loads the key's app into it.
type App interface {
	AppStatus() string
}

// Request is what Verify needs from an incoming HTTP request.
type Request struct {
	Token    string
	Origin   string
	BundleID string
	IP       string
}

// FromHTTP reads the bearer token, origin, bundle id and caller address from a request; ok is false without a token.
func FromHTTP(r *http.Request, clientIP string) (Request, bool) {
	token, ok := auth.ExtractBearer(r)
	if !ok {
		return Request{}, false
	}
	return Request{Token: token, Origin: r.Header.Get("Origin"), BundleID: r.Header.Get(BundleIDHeader), IP: clientIP}, true
}

// KeyIDOf returns the key id an API key token names, such as uf_sk_live_abc, or false when the token is not an API key.
func KeyIDOf(token string) (string, bool) {
	keyID, _, _ := strings.Cut(token, ".")
	if !strings.HasPrefix(keyID, keyIDPrefix) || len(keyID) > maxKeyIDLength {
		return "", false
	}
	return keyID, true
}

// Verifier checks API keys against the shared database.
type Verifier struct {
	db            bun.IDB
	lastUsedEvery time.Duration
}

// NewVerifier returns a verifier that records a key's last use at most once per lastUsedEvery.
func NewVerifier(db bun.IDB, lastUsedEvery time.Duration) *Verifier {
	return &Verifier{db: db, lastUsedEvery: lastUsedEvery}
}

// Verify returns the key a request may use, with an agent key's allowance, and loads its app into app; on an address or website refusal it still returns the key, so the refusal can be recorded, and a wrong secret for a key that exists counts against that key's lockout.
func (v *Verifier) Verify(ctx context.Context, req Request, app App) (Row, error) {
	_, keySecret, _ := strings.Cut(req.Token, ".")
	keyID, ok := KeyIDOf(req.Token)
	if !ok {
		return Row{}, ErrDenied
	}
	var key Row
	err := v.db.NewSelect().Model(&key).
		ColumnExpr("api_key.*").
		ColumnExpr("app.allowed_ips AS app_allowed_ips, app.allowed_origins AS app_allowed_origins").
		Join("JOIN app ON app.app_id = api_key.app_id").
		Where("api_key.key_id = ?", keyID).
		Where("api_key.revoked_at is null").
		Scan(ctx)
	if err != nil {
		return Row{}, lookupError(err)
	}
	if err := Check(key, req, keySecret, time.Now()); err != nil {
		if errors.Is(err, errWrongSecret) {
			middleware.ConfirmFailure(ctx)
		}
		return key, err
	}
	if err := v.db.NewSelect().Model(app).Where("app_id = ?", key.AppID).Scan(ctx); err != nil {
		return Row{}, lookupError(err)
	}
	if !AppServes(app.AppStatus(), keyID) {
		return Row{}, ErrAppUnavailable
	}
	if key.AgentID != nil {
		if err := v.agentAllowance(ctx, &key); err != nil {
			return Row{}, err
		}
	}
	v.touch(ctx, key, req.IP)
	return key, nil
}

// agentAllowance fills an agent key with its agent's limits, allowed markets and channels, or returns ErrAgentInactive when the agent is paused or retired and ErrAgentExpired once its expiry has passed.
func (v *Verifier) agentAllowance(ctx context.Context, key *Row) error {
	var agent agentAllowance
	err := v.db.NewSelect().Table("agent").
		Column("spend_limit_usd_day", "order_limit_usd", "max_leverage", "allowed_markets", "access", "expires_at").
		Where("app_id = ?", key.AppID).
		Where("id = ?", key.AgentID).
		Where("status = ?", agentActive).
		Scan(ctx, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAgentInactive
	}
	if err != nil {
		return fmt.Errorf("apikey: agent: %w", err)
	}
	if agent.ExpiresAt != nil && !agent.ExpiresAt.After(time.Now()) {
		return ErrAgentExpired
	}
	key.AgentSpendLimitUSDDay, key.AgentOrderLimitUSD, key.AgentMaxLeverage = agent.SpendLimitUSDDay, agent.OrderLimitUSD, agent.MaxLeverage
	key.AgentAllowedMarkets, key.AgentAccess = agent.AllowedMarkets, agent.Access
	return nil
}

// lookupError turns a missing row into ErrDenied and wraps any other database error.
func lookupError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDenied
	}
	return fmt.Errorf("apikey: lookup: %w", err)
}

// touch records when and from where a key was last used, at most once per interval across every replica.
func (v *Verifier) touch(ctx context.Context, key Row, ip string) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	if key.LastUsedAt != nil && now.Sub(*key.LastUsedAt) < v.lastUsedEvery {
		return
	}
	_, err := v.db.NewUpdate().Model((*Row)(nil)).
		Set("last_used_at = ?", now).
		Set("last_used_ip = ?", ip).
		Where("app_id = ?", key.AppID).
		Where("id = ?", key.ID).
		Where("last_used_at is null or last_used_at <= ?", now.Add(-v.lastUsedEvery)).
		Exec(ctx)
	if err != nil {
		logger.FromContext(ctx).Warn("api key last used update failed", zap.Error(err))
	}
}

// HashSecret returns the fingerprint under which a key's secret is stored.
func HashSecret(keySecret string) []byte {
	sum := sha256.Sum256([]byte(keySecret))
	return sum[:]
}

// Check returns nil when the request may use the key: unexpired, a matching secret, and an address or website (or a mobile app on the key's list) allowed by the app's and key's lists.
func Check(key Row, req Request, keySecret string, now time.Time) error {
	if key.ExpiresAt != nil && !key.ExpiresAt.After(now) {
		return ErrDenied
	}
	if key.Kind == KindPublishable {
		return checkPublishable(key, req, keySecret)
	}
	if keySecret == "" || subtle.ConstantTimeCompare(HashSecret(keySecret), key.SecretHash) != 1 {
		return errWrongSecret
	}
	if !AddressAllowed(req.IP, key.AppAllowedIPs) || !AddressAllowed(req.IP, key.AllowedIPs) {
		return ErrIPNotAllowed
	}
	return nil
}

// checkPublishable lets a publishable key through from a listed mobile app, or from a website on both lists.
func checkPublishable(key Row, req Request, keySecret string) error {
	switch {
	case keySecret != "":
		return ErrDenied
	case req.BundleID != "" && slices.Contains(key.AllowedBundleIDs, req.BundleID):
		return nil
	case req.Origin == "":
		return ErrDenied
	case !middleware.IsOriginAllowed(req.Origin, key.AllowedOrigins), !OriginAllowed(req.Origin, key.AppAllowedOrigins):
		return ErrOriginNotAllowed
	}
	return nil
}

// OriginAllowed reports whether a website is on a list; no list allows every website.
func OriginAllowed(origin string, origins []string) bool {
	return len(origins) == 0 || middleware.IsOriginAllowed(origin, origins)
}

// AddressAllowed reports whether an address is inside one of the key's networks; no list allows every address.
func AddressAllowed(ip string, networks []string) bool {
	if len(networks) == 0 {
		return true
	}
	addr := net.ParseIP(ip)
	if addr == nil {
		return false
	}
	return slices.ContainsFunc(networks, func(cidr string) bool {
		_, network, err := net.ParseCIDR(cidr)
		return err == nil && network.Contains(addr)
	})
}

// Refusal returns the answer for an error Verify returns when it refuses a key, or nil for any other error.
func Refusal(err error) *httperror.Error {
	switch {
	case errors.Is(err, ErrDenied):
		return httperror.Unauthorized("unauthorized")
	case errors.Is(err, ErrIPNotAllowed):
		return httperror.New(http.StatusForbidden, CodeIPNotAllowed, "this key cannot be used from this address")
	case errors.Is(err, ErrOriginNotAllowed):
		return httperror.New(http.StatusForbidden, CodeOriginNotAllowed, "this key cannot be used from this website")
	case errors.Is(err, ErrAppUnavailable):
		return httperror.Forbidden("this app cannot be used with this key right now")
	case errors.Is(err, ErrAgentInactive):
		return httperror.Forbidden("this agent is paused or retired")
	case errors.Is(err, ErrAgentExpired):
		return httperror.New(http.StatusUnauthorized, CodeAgentExpired, "this agent's access has expired")
	}
	return nil
}

// AccessReason returns ip_not_allowed or origin_not_allowed when a key was refused for where the request came from.
func AccessReason(err error) (string, bool) {
	switch {
	case errors.Is(err, ErrIPNotAllowed):
		return CodeIPNotAllowed, true
	case errors.Is(err, ErrOriginNotAllowed):
		return CodeOriginNotAllowed, true
	}
	return "", false
}

// NetworkWithin reports whether every address of network lies inside one of networks; no list contains everything.
func NetworkWithin(network string, networks []string) bool {
	if len(networks) == 0 {
		return true
	}
	inner, err := netip.ParsePrefix(network)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(networks, func(cidr string) bool {
		outer, err := netip.ParsePrefix(cidr)
		return err == nil && outer.Bits() <= inner.Bits() && outer.Contains(inner.Masked().Addr())
	})
}

// AppServes reports whether an app accepts a key: live keys need a live app, test keys also work on a draft app.
func AppServes(status, keyID string) bool {
	if status == appStatusLive {
		return true
	}
	return status == appStatusDraft && !strings.Contains(keyID, "_"+modeLive+"_")
}

// Mode reads live or test out of a key id such as uf_sk_live_abc, or returns an empty string for anything else.
func Mode(keyID string) string {
	parts := strings.Split(keyID, "_")
	if len(parts) < 4 {
		return ""
	}
	return parts[2]
}

// RequireLive returns a 403 test_key_read_only error unless the key id names a live key; anything not clearly live counts as a test key.
func RequireLive(keyID string) *httperror.Error {
	if Mode(keyID) == modeLive {
		return nil
	}
	return httperror.New(http.StatusForbidden, CodeTestKeyReadOnly, "test keys may read but not change anything")
}

// HasScope reports whether a key was given the named permission; a publishable key never holds one outside ReadScopes, even if an older key still lists it.
func HasScope(key Row, scope string) bool {
	if key.Kind == KindPublishable && !slices.Contains(ReadScopes, scope) {
		return false
	}
	return slices.Contains(key.Scopes, scope)
}
