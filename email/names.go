// Names every email in the catalogue so a service picks one by constant instead of typing its name.
// Each constant is the key of a Spec in Specs; a tailored email carries its suffix after a slash.

package email

// These are the names of the emails a service can send with Mailer.Send.
const (
	VerifyEmail                   = "verify_email"
	SignInCode                    = "sign_in_code"
	AccountRecovery               = "account_recovery"
	Invitation                    = "invitation"
	BusinessSubmitted             = "business_submitted"
	BusinessVerified              = "business_verified"
	BusinessDocumentsNeeded       = "business_documents_needed"
	BusinessRejected              = "business_rejected"
	CapabilityRestored            = "capability_restored"
	CapabilityRestoredCopyTrading = "capability_restored/copy_trading"
	CapabilityRestricted          = "capability_restricted"
	AppSuspended                  = "app_suspended"
	NewSignIn                     = "new_sign_in"
	SignInMethodAdded             = "sign_in_method_added"
	SignInMethodRemoved           = "sign_in_method_removed"
	APIKeyCreated                 = "api_key_created"
	APIKeyRevoked                 = "api_key_revoked"
	APIKeyRevokedByStaff          = "api_key_revoked/staff"
	SigningPaused                 = "signing_paused"
	SigningResumed                = "signing_resumed"
	ReconciliationMismatch        = "reconciliation_mismatch"
	StaffAccess                   = "staff_access"
	PayoutDestinationAdded        = "payout_destination_added"
	WebhookEndpointDisabled       = "webhook_endpoint_disabled"
	AppAccessChanged              = "app_access_changed"
	AppTradingFeeChanged          = "app_trading_fee_changed"
	PayoutApprovalRequested       = "payout_approval_requested"
	PayoutApproved                = "payout_approved"
	PayoutRejected                = "payout_rejected"
)
