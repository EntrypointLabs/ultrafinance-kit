// Holds the wording of every email as data: the Spec and Fact types and the Specs map, one entry per email.
// Each entry is plain strings with {{.Variables}}; a name with a "/suffix" is a tailored version of the name
// before the slash. Nothing here renders or sends; render.go turns a Spec into a finished email.

package email

// Fact is one detail row of an email: a label, its value and whether the value is shown in red as a failure.
type Fact struct {
	Label string
	Value string
	Bad   bool
}

// Spec is the wording of one email: sender choice, needed variables, subject, preview line, heading, paragraphs, code, detail rows, button, quiet note and footer reason.
type Spec struct {
	Security  bool
	Required  []string
	Subject   string
	Preheader string
	Heading   string
	Body      []string
	Code      string
	Facts     []Fact
	CTA       string
	URL       string
	ShowURL   bool
	Note      string
	Reason    string
}

// These are the footer lines that tell a person why they received an email.
const (
	whyAccount = "You are receiving this because it concerns your own {{.Brand}} account. Account emails cannot be turned off."
	whyOwner   = "You are receiving this because you are an owner of {{.Org}}. Security emails cannot be turned off."
	whyAdmin   = "You are receiving this because you are an owner or admin of {{.Org}}. Security emails cannot be turned off."
	whyEntered = "You are receiving this because someone entered this address at {{.Brand}}."
)

// Specs holds every email by name; Brand and AppURL are filled in for all of them without being passed.
var Specs = map[string]Spec{
	VerifyEmail: {
		Required:  []string{"Code", "URL"},
		Subject:   "Verify your email address for {{.Brand}}",
		Preheader: "Enter this code to finish creating your account. It expires in {{.ExpiresIn}}.",
		Heading:   "Verify Your Email Address",
		Body:      []string{"Enter this code to finish creating your account. It expires in {{.ExpiresIn}}."},
		Code:      "{{.Code}}",
		CTA:       "Verify Email", URL: "{{.URL}}", ShowURL: true,
		Note:   "If you did not sign up for {{.Brand}}, ignore this email. No account exists until the code is used.",
		Reason: whyEntered,
	},
	SignInCode: {
		Required:  []string{"Code", "ExpiresIn"},
		Subject:   "Your {{.Brand}} code",
		Preheader: "Enter this code to sign in or finish creating your account. It expires in {{.ExpiresIn}}.",
		Heading:   "Your Sign-In Code",
		Body:      []string{"Enter this code to sign in or finish creating your account. It expires in {{.ExpiresIn}}."},
		Code:      "{{.Code}}",
		Note:      "If you did not ask for this code, you can ignore this email. Nobody can sign in without it.",
		Reason:    whyEntered,
	},
	AccountRecovery: {
		Security: true, Required: []string{"Email", "URL"},
		Subject:   "Recover your {{.Brand}} account",
		Preheader: "This link lets you register a new passkey. It works once and expires in {{.ExpiresIn}}.",
		Heading:   "Recover Your Account",
		Body:      []string{"We received a request to recover access to **{{.Email}}**. This link lets you register a new passkey. It works once and expires in {{.ExpiresIn}}."},
		Facts:     []Fact{{Label: "Requested from", Value: "{{.Device}}"}, {Label: "Location", Value: "{{.Location}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "Recover Account", URL: "{{.URL}}", ShowURL: true,
		Note:   "If you did not ask for this, do not use the link. Your account has not changed.",
		Reason: whyAccount,
	},
	Invitation: {
		Required:  []string{"Inviter", "Org", "Role", "URL"},
		Subject:   "{{.Inviter}} invited you to {{.Org}}",
		Preheader: "Join {{.Org}} on {{.Brand}} as {{.Role}}. The invitation expires on {{.ExpiresOn}}.",
		Heading:   "Join {{.Org}}",
		Body:      []string{"**{{.Inviter}}** invited you to join **{{.Org}}** on {{.Brand}}."},
		Facts:     []Fact{{Label: "Organization", Value: "{{.Org}}"}, {Label: "Your role", Value: "{{.Role}}"}, {Label: "Invited by", Value: "{{.InviterEmail}}"}, {Label: "Expires", Value: "{{.ExpiresOn}}"}},
		CTA:       "Accept Invitation", URL: "{{.URL}}", ShowURL: true,
		Note:   "{{.RoleSummary}}",
		Reason: "You are receiving this because {{.Inviter}} entered this address. If you do not know them, ignore this email.",
	},
	BusinessVerified: {
		Required:  []string{"Org"},
		Subject:   "{{.Org}} is verified",
		Preheader: "Your business is verified. Your apps are live and live keys now work.",
		Heading:   "Your Business Is Verified",
		Body:      []string{"{{.Org}} has passed business verification. Your apps are live, so live keys now work. Withdrawals still follow your approval rules."},
		Facts:     []Fact{{Label: "Business", Value: "{{.LegalName}}"}, {Label: "Registered in", Value: "{{.Country}}"}, {Label: "Verified", Value: "{{.At}}"}},
		CTA:       "Open Console", URL: "{{.AppURL}}",
		Reason: whyOwner,
	},
	BusinessSubmitted: {
		Required:  []string{"Org"},
		Subject:   "We received the business details for {{.Org}}",
		Preheader: "Your business is in review. We email you when it is decided.",
		Heading:   "Your Business Is in Review",
		Body:      []string{"We received the business details and documents for {{.Org}}. A person reviews them, usually within one business day. Test keys keep working while you wait."},
		Facts:     []Fact{{Label: "Business", Value: "{{.LegalName}}"}, {Label: "Registered in", Value: "{{.Country}}"}, {Label: "Submitted", Value: "{{.At}}"}},
		CTA:       "View Status", URL: "{{.AppURL}}/verification",
		Reason: whyOwner,
	},
	BusinessDocumentsNeeded: {
		Required:  []string{"Org", "Needed"},
		Subject:   "We need more documents for {{.Org}}",
		Preheader: "Verification is on hold until these are uploaded.",
		Heading:   "We Need More Documents",
		Body:      []string{"Verification for {{.Org}} is on hold. Upload the items below and the review continues, usually within one business day."},
		Facts:     []Fact{{Label: "Needed", Value: "{{.Needed}}"}, {Label: "Upload by", Value: "{{.UploadBy}}"}},
		CTA:       "Upload Documents", URL: "{{.AppURL}}/verification",
		Note:   "Your documents are stored privately and only the people who review your business can open them.",
		Reason: whyOwner,
	},
	BusinessRejected: {
		Required:  []string{"Org", "Why"},
		Subject:   "We could not verify {{.Org}}",
		Preheader: "Your business did not pass verification. Here is the reason and what you can do.",
		Heading:   "We Could Not Verify Your Business",
		Body:      []string{"{{.Org}} did not pass business verification, so its apps cannot go live."},
		Facts:     []Fact{{Label: "Reason", Value: "{{.Why}}"}, {Label: "Decided", Value: "{{.At}}"}},
		CTA:       "Review and Resubmit", URL: "{{.AppURL}}/verification",
		Note:   "If you believe this is a mistake, reply to this email and a person will look at it.",
		Reason: whyOwner,
	},

	CapabilityRestored: {
		Required:  []string{"App", "Capability"},
		Subject:   "{{.Capability}} is available again for {{.App}}",
		Preheader: "You can turn on {{.Capability}} for {{.App}} again.",
		Heading:   "{{.Capability}} Is Available Again",
		Body:      []string{"We lifted the restriction on {{.Capability}} for **{{.App}}**. It stays off until you turn it on."},
		Facts:     []Fact{{Label: "App", Value: "{{.App}}"}, {Label: "Product", Value: "{{.Capability}}"}, {Label: "Leverage limit", Value: "{{.LeverageLimit}}"}, {Label: "Countries", Value: "{{.Countries}}"}, {Label: "Decided", Value: "{{.At}}"}},
		CTA:       "Turn On {{.Capability}}", URL: "{{.AppURL}}/products",
		Reason: whyAdmin,
	},
	CapabilityRestoredCopyTrading: {
		Required:  []string{"App"},
		Subject:   "Copy trading is available again for {{.App}}",
		Preheader: "Check your fees and limits, then turn it on.",
		Heading:   "Copy Trading Is Available Again",
		Body:      []string{"We lifted the restriction on copy trading for **{{.App}}**. It stays off until you turn it on."},
		Facts:     []Fact{{Label: "App", Value: "{{.App}}"}, {Label: "Product", Value: "Copy trading"}, {Label: "Countries", Value: "{{.Countries}}"}, {Label: "Decided", Value: "{{.At}}"}},
		CTA:       "Open Copy Trading", URL: "{{.AppURL}}/copy-trading",
		Reason: whyAdmin,
	},
	CapabilityRestricted: {
		Required:  []string{"App", "Capability", "Why"},
		Subject:   "{{.Capability}} is restricted for {{.App}}",
		Preheader: "It is switched off. Here is the reason.",
		Heading:   "{{.Capability}} Is Restricted",
		Body:      []string{"We restricted {{.Capability}} for **{{.App}}** and switched it off. It cannot be turned on until we lift the restriction. Your other products are not affected."},
		Facts:     []Fact{{Label: "App", Value: "{{.App}}"}, {Label: "Product", Value: "{{.Capability}}"}, {Label: "Reason", Value: "{{.Why}}"}, {Label: "Decided", Value: "{{.At}}"}},
		CTA:       "View Products", URL: "{{.AppURL}}/products",
		Note:   "If you believe this is a mistake, reply to this email and a person will look at it.",
		Reason: whyAdmin,
	},
	AppSuspended: {
		Security: true, Required: []string{"App", "Why"},
		Subject:   "{{.App}} has been suspended",
		Preheader: "The app cannot take new customers or sign anything until this is resolved.",
		Heading:   "{{.App}} Has Been Suspended",
		Body:      []string{"We have suspended **{{.App}}**. It cannot take new customers or sign anything until this is resolved. Customer balances are not affected."},
		Facts:     []Fact{{Label: "Reason", Value: "{{.Why}}"}, {Label: "To restore", Value: "{{.ToRestore}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "Resolve Now", URL: "{{.AppURL}}",
		Note:   "Reply to this email to reach a person.",
		Reason: whyAdmin,
	},
	NewSignIn: {
		Security: true, Required: []string{"Device"},
		Subject:   "New sign-in to your {{.Brand}} account",
		Preheader: "{{.Device}}. If this was you, nothing to do.",
		Heading:   "New Sign-In to Your Account",
		Body:      []string{"Your account was just used on a device we have not seen before. If this was you, there is nothing to do."},
		Facts:     []Fact{{Label: "Device", Value: "{{.Device}}"}, {Label: "Location", Value: "{{.Location}}"}, {Label: "IP address", Value: "{{.IP}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "Review Sessions", URL: "{{.AppURL}}/account/security",
		Note:   "If this was not you, sign out of all sessions and remove any passkey you do not recognise.",
		Reason: whyAccount,
	},
	SignInMethodAdded: {
		Security: true, Required: []string{"Email", "Method"},
		Subject:   "A sign-in method was added to your account",
		Preheader: "{{.Method}}. If this was you, nothing to do.",
		Heading:   "A Sign-In Method Was Added",
		Body:      []string{"A new sign-in method can now be used for **{{.Email}}**."},
		Facts:     []Fact{{Label: "Method", Value: "{{.Method}}"}, {Label: "Added from", Value: "{{.Device}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "Review Sign-In Methods", URL: "{{.AppURL}}/account/security",
		Note:   "If you did not add this, remove it now and recover your account.",
		Reason: whyAccount,
	},
	SignInMethodRemoved: {
		Security: true, Required: []string{"Email", "Method"},
		Subject:   "A sign-in method was removed from your account",
		Preheader: "{{.Method}} can no longer sign in.",
		Heading:   "A Sign-In Method Was Removed",
		Body:      []string{"This sign-in method can no longer be used for **{{.Email}}**."},
		Facts:     []Fact{{Label: "Method", Value: "{{.Method}}"}, {Label: "Removed from", Value: "{{.Device}}"}, {Label: "Methods left", Value: "{{.Remaining}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "Review Sign-In Methods", URL: "{{.AppURL}}/account/security",
		Note:   "If you did not remove this, recover your account now.",
		Reason: whyAccount,
	},
	APIKeyCreated: {
		Security: true, Required: []string{"App", "Key"},
		Subject:   "A secret API key was created for {{.App}}",
		Preheader: "{{.Label}}, created by {{.Actor}}.",
		Heading:   "A Secret API Key Was Created",
		Body:      []string{"A new secret key can now act on **{{.App}}**."},
		Facts:     []Fact{{Label: "Key", Value: "{{.Key}}"}, {Label: "Label", Value: "{{.Label}}"}, {Label: "Can do", Value: "{{.Scopes}}"}, {Label: "Allowed from", Value: "{{.AllowedFrom}}"}, {Label: "Created by", Value: "{{.Actor}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "View API Keys", URL: "{{.AppURL}}/keys",
		Note:   "If nobody on your team created this, revoke it now.",
		Reason: whyAdmin,
	},
	APIKeyRevoked: {
		Security: true, Required: []string{"App", "Key"},
		Subject:   "A secret API key was revoked for {{.App}}",
		Preheader: "{{.Label}} stopped working immediately.",
		Heading:   "A Secret API Key Was Revoked",
		Body:      []string{"This key stopped working immediately. Anything still using it will get an authentication error."},
		Facts:     []Fact{{Label: "Key", Value: "{{.Key}}"}, {Label: "Label", Value: "{{.Label}}"}, {Label: "Revoked by", Value: "{{.Actor}}"}, {Label: "Reason", Value: "{{.Why}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "View API Keys", URL: "{{.AppURL}}/keys",
		Reason: whyAdmin,
	},
	APIKeyRevokedByStaff: {
		Security: true, Required: []string{"App", "Key", "Why"},
		Subject:   "{{.Brand}} staff revoked an API key for {{.App}}",
		Preheader: "{{.Label}} stopped working immediately.",
		Heading:   "Our Staff Revoked an API Key",
		Body:      []string{"A member of our team revoked this key on **{{.App}}**. It stopped working immediately, and anything still using it will get an authentication error.", "Create a new key in the console and move your servers to it."},
		Facts:     []Fact{{Label: "Key", Value: "{{.Key}}"}, {Label: "Label", Value: "{{.Label}}"}, {Label: "Reason", Value: "{{.Why}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "View API Keys", URL: "{{.AppURL}}/keys",
		Note:   "The revoke is recorded in your audit log. If you have questions, reply to this email.",
		Reason: whyOwner,
	},
	SigningPaused: {
		Security: true, Required: []string{"App"},
		Subject:   "Signing is paused for {{.App}}",
		Preheader: "No withdrawals, transfers or wallet funding will be signed until it is resumed.",
		Heading:   "Signing Is Paused",
		Body:      []string{"Nothing will be signed for **{{.App}}** until signing is resumed. That covers withdrawals, transfers and wallet funding."},
		Facts:     []Fact{{Label: "Paused by", Value: "{{.Actor}}"}, {Label: "Reason", Value: "{{.Why}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "Open Console", URL: "{{.AppURL}}",
		Reason: whyAdmin,
	},
	SigningResumed: {
		Security: true, Required: []string{"App"},
		Subject:   "Signing has resumed for {{.App}}",
		Preheader: "Withdrawals, transfers and wallet funding are being signed again.",
		Heading:   "Signing Has Resumed",
		Body:      []string{"**{{.App}}** is signing again. Requests that waited during the pause are now being processed in order."},
		Facts:     []Fact{{Label: "Resumed by", Value: "{{.Actor}}"}, {Label: "Paused for", Value: "{{.PausedFor}}"}, {Label: "Time", Value: "{{.At}}"}},
		CTA:       "Open Console", URL: "{{.AppURL}}",
		Reason: whyAdmin,
	},
	ReconciliationMismatch: {
		Security: true, Required: []string{"App", "Difference"},
		Subject:   "Balance mismatch on {{.App}}",
		Preheader: "Our records and the chain disagree by {{.Difference}}. Signing is paused.",
		Heading:   "We Found a Balance Mismatch",
		Body:      []string{"Our records and the chain disagree about a balance on **{{.App}}**. Signing was paused automatically while we look into it."},
		Facts:     []Fact{{Label: "Wallet", Value: "{{.Wallet}}"}, {Label: "Asset", Value: "{{.Asset}}"}, {Label: "Our records", Value: "{{.Ledger}}"}, {Label: "On chain", Value: "{{.OnChain}}"}, {Label: "Difference", Value: "{{.Difference}}", Bad: true}, {Label: "Signing", Value: "Paused automatically"}, {Label: "Found", Value: "{{.At}}"}},
		CTA:       "Open Treasury", URL: "{{.AppURL}}/treasury",
		Note:   "Our team has been alerted and is already looking. You do not need to do anything, and we will email you when it is resolved.",
		Reason: whyAdmin,
	},
	StaffAccess: {
		Security: true, Required: []string{"App", "Why"},
		Subject:   "{{.Brand}} staff opened access to {{.App}}",
		Preheader: "{{.Access}}, until {{.EndsAt}}.",
		Heading:   "Our Staff Opened Access to Your App",
		Body:      []string{"A member of our team opened time-limited access to **{{.App}}**. A second member of staff approved it."},
		Facts:     []Fact{{Label: "Who", Value: "{{.StaffRole}}"}, {Label: "Access", Value: "{{.Access}}"}, {Label: "Reason", Value: "{{.Why}}"}, {Label: "Ticket", Value: "{{.Ticket}}"}, {Label: "Ends", Value: "{{.EndsAt}}"}},
		CTA:       "View Access Log", URL: "{{.AppURL}}/audit",
		Note:   "Everything they view is recorded in your audit log. If you did not ask for help, reply to this email.",
		Reason: whyOwner,
	},
	PayoutDestinationAdded: {
		Security: true, Required: []string{"App", "Destination", "ActiveFrom"},
		Subject:   "New payout destination added to {{.App}}",
		Preheader: "It can receive payouts from {{.ActiveFrom}}.",
		Heading:   "A New Payout Destination Was Added",
		Body:      []string{"A new place to send payouts was added to **{{.App}}**. For your safety it cannot receive money until {{.ActiveFrom}}."},
		Facts:     []Fact{{Label: "Destination", Value: "{{.Destination}}"}, {Label: "Kind", Value: "{{.Kind}}"}, {Label: "Usable from", Value: "{{.ActiveFrom}}"}, {Label: "Added", Value: "{{.At}}"}},
		CTA:       "Review Payout Destinations", URL: "{{.AppURL}}/revenue",
		Note:   "If you did not expect this, remove the destination before {{.ActiveFrom}} and pause signing for the app.",
		Reason: whyOwner,
	},
	AppAccessChanged: {
		Security: true, Required: []string{"App", "Networks", "Websites", "By"},
		Subject:   "Trusted networks or websites changed for {{.App}}",
		Preheader: "API keys for {{.App}} now follow the new lists.",
		Heading:   "Where Your API Keys Work Has Changed",
		Body:      []string{"{{.By}} changed where the API keys of **{{.App}}** may be used from. The change is already in force for every key."},
		Facts:     []Fact{{Label: "Trusted networks", Value: "{{.Networks}}"}, {Label: "Websites", Value: "{{.Websites}}"}, {Label: "Changed by", Value: "{{.By}}"}, {Label: "Changed", Value: "{{.At}}"}},
		CTA:       "Review Trusted Networks", URL: "{{.AppURL}}/settings/access",
		Note:   "If you did not expect this, change the lists back and review who has the admin role.",
		Reason: whyOwner,
	},
	AppTradingFeeChanged: {
		Security: true, Required: []string{"App", "Perps", "Spot", "From", "By"},
		Subject:   "Trading fee changed for {{.App}}",
		Preheader: "Customers of {{.App}} pay the new fee from {{.From}}.",
		Heading:   "Your Trading Fee Has Changed",
		Body:      []string{"{{.By}} changed the fee customers of **{{.App}}** pay on each trade. It applies to every order placed from {{.From}}."},
		Facts:     []Fact{{Label: "Perps fee", Value: "{{.Perps}}"}, {Label: "Spot fee", Value: "{{.Spot}}"}, {Label: "In force from", Value: "{{.From}}"}, {Label: "Changed by", Value: "{{.By}}"}, {Label: "Changed", Value: "{{.At}}"}},
		CTA:       "Review Trading Fee", URL: "{{.AppURL}}/revenue",
		Note:   "If you did not expect this, save the old fee again and review who has the admin role.",
		Reason: whyOwner,
	},
	PayoutApprovalRequested: {
		Security: true, Required: []string{"App", "Amount", "Destination", "By"},
		Subject:   "A payout from {{.App}} is waiting for approval",
		Preheader: "{{.Amount}} to {{.Destination}}, asked for by {{.By}}.",
		Heading:   "A Payout Is Waiting for Approval",
		Body:      []string{"A payout from **{{.App}}** is on hold until your team approves it. Nothing is sent before then."},
		Facts:     []Fact{{Label: "Amount", Value: "{{.Amount}}"}, {Label: "Destination", Value: "{{.Destination}}"}, {Label: "Paid from", Value: "{{.Source}}"}, {Label: "Asked for by", Value: "{{.By}}"}, {Label: "Approvals needed", Value: "{{.Needed}}"}, {Label: "Asked for", Value: "{{.At}}"}},
		CTA:       "Review Payout", URL: "{{.AppURL}}/treasury",
		Note:   "If you do not recognise this payout, reject it and review your API keys.",
		Reason: "You are receiving this because you can approve payouts for {{.Org}}. Security emails cannot be turned off.",
	},
	PayoutApproved: {
		Security: true, Required: []string{"App", "Amount", "Destination"},
		Subject:   "Your payout from {{.App}} was approved",
		Preheader: "{{.Amount}} to {{.Destination}} is being sent.",
		Heading:   "Your Payout Was Approved",
		Body:      []string{"The payout you asked for from **{{.App}}** has the approvals it needed and is being sent."},
		Facts:     []Fact{{Label: "Amount", Value: "{{.Amount}}"}, {Label: "Destination", Value: "{{.Destination}}"}, {Label: "Paid from", Value: "{{.Source}}"}, {Label: "Approved by", Value: "{{.By}}"}, {Label: "Approved", Value: "{{.At}}"}},
		CTA:       "Open Treasury", URL: "{{.AppURL}}/treasury",
		Reason: "You are receiving this because a payout was made with an API key you created for {{.Org}}. Security emails cannot be turned off.",
	},
	PayoutRejected: {
		Security: true, Required: []string{"App", "Amount", "Destination"},
		Subject:   "Your payout from {{.App}} was rejected",
		Preheader: "{{.Amount}} to {{.Destination}} was cancelled and the money released.",
		Heading:   "Your Payout Was Rejected",
		Body:      []string{"The payout you asked for from **{{.App}}** was rejected. It was cancelled and the money it held is available again."},
		Facts:     []Fact{{Label: "Amount", Value: "{{.Amount}}"}, {Label: "Destination", Value: "{{.Destination}}"}, {Label: "Paid from", Value: "{{.Source}}"}, {Label: "Rejected by", Value: "{{.By}}"}, {Label: "Reason", Value: "{{.Why}}"}, {Label: "Rejected", Value: "{{.At}}"}},
		CTA:       "Open Treasury", URL: "{{.AppURL}}/treasury",
		Reason: "You are receiving this because a payout was made with an API key you created for {{.Org}}. Security emails cannot be turned off.",
	},
	WebhookEndpointDisabled: {
		Required:  []string{"App", "URL", "Failures"},
		Subject:   "A webhook endpoint for {{.App}} was turned off",
		Preheader: "It failed {{.Failures}} times in a row, so we stopped sending to it.",
		Heading:   "A Webhook Endpoint Was Turned Off",
		Body:      []string{"Your webhook endpoint for **{{.App}}** failed {{.Failures}} deliveries in a row, so we stopped sending events to it. Events that happen while it is off are not sent to it, so turn it back on as soon as it is fixed."},
		Facts:     []Fact{{Label: "Endpoint", Value: "{{.URL}}"}, {Label: "Last error", Value: "{{.LastError}}"}, {Label: "Turned off", Value: "{{.At}}"}},
		CTA:       "Review Webhooks", URL: "{{.AppURL}}/webhooks",
		Reason: whyAdmin,
	},
}
