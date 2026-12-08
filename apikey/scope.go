// The names of the permissions an API key can be given, the full list of them, and the read-only subset that a
// publishable key may hold. Shared by the service that issues keys and every service that checks them. The apps,
// webhooks, agents, logs and audit scopes cover the console settings a business may also run with a server key.

package apikey

// These are the permissions an API key can be given.
const (
	ScopeCustomersRead    = "customers:read"
	ScopeCustomersWrite   = "customers:write"
	ScopeCopyRead         = "copy:read"
	ScopeCopyWrite        = "copy:write"
	ScopeTreasuryRead     = "treasury:read"
	ScopeTreasuryWrite    = "treasury:write"
	ScopeAllocationsWrite = "allocations:write"
	ScopePayoutsRead      = "payouts:read"
	ScopePayoutsWrite     = "payouts:write"
	ScopeMovementsRead    = "movements:read"
	ScopeLedgerRead       = "ledger:read"
	ScopeReferralRead     = "referral:read"
	ScopeReferralWrite    = "referral:write"
	ScopeMarketsRead      = "markets:read"
	ScopeTradingRead      = "trading:read"
	ScopeTradingWrite     = "trading:write"
	ScopeMarketsWrite     = "markets:write"
	ScopeAppsRead         = "apps:read"
	ScopeAppsWrite        = "apps:write"
	ScopeWebhooksRead     = "webhooks:read"
	ScopeWebhooksWrite    = "webhooks:write"
	ScopeAgentsRead       = "agents:read"
	ScopeAgentsWrite      = "agents:write"
	ScopeLogsRead         = "logs:read"
	ScopeAuditRead        = "audit:read"
)

// Scopes lists every permission an API key can be given.
var Scopes = []string{
	ScopeCustomersRead, ScopeCustomersWrite, ScopeCopyRead, ScopeCopyWrite,
	ScopeTreasuryRead, ScopeTreasuryWrite, ScopeAllocationsWrite, ScopePayoutsRead, ScopePayoutsWrite, ScopeMovementsRead, ScopeLedgerRead,
	ScopeReferralRead, ScopeReferralWrite,
	ScopeMarketsRead, ScopeTradingRead, ScopeTradingWrite, ScopeMarketsWrite,
	ScopeAppsRead, ScopeAppsWrite, ScopeWebhooksRead, ScopeWebhooksWrite, ScopeAgentsRead, ScopeAgentsWrite,
	ScopeLogsRead, ScopeAuditRead,
}

// ReadScopes lists the permissions a publishable key may hold, since it is not a secret.
var ReadScopes = []string{ScopeCustomersRead, ScopeCopyRead, ScopeMarketsRead}
