// Package audit writes the record of who changed what, in a form that shows
// afterwards if any entry was altered or removed.
//
// # How it works
//
// There is one trail for the platform as a whole, one per organization and
// one per app. Build an event with Platform, Org or App, optionally add the
// values before and after with With and the caller's reason with Because,
// then pass it to Record.
//
// Record must be called inside the same transaction as the change it
// describes, so the change and its entry are saved together or not at all.
// For each event it:
//
//   - locks the trail's head row, creating it on first use, so two writers
//     to the same trail take turns while other trails are not held up;
//   - gives the event the next number in that trail;
//   - computes the event's hash from the previous event's hash and every
//     field of the event, which chains the entries together;
//   - saves the event, saves its detail row, and moves the head forward.
//
// Changing or removing an old entry breaks every hash after it. Hash is
// exported so a checker can recompute the chain from the stored rows.
//
// Where the request came from (address, user agent and the client's device
// id) is read from the context: ClientInfo in the middleware package saves it
// once per request with WithClient, so no handler passes it by hand. Work no
// request started records an empty client.
//
// The before and after values and the caller's client may hold data that
// has to be erased one day. They are kept in a separate detail row, and the
// chain covers only a fingerprint of them, so erasing the detail later does
// not break the chain.
//
// DetailDigest computes that fingerprint and is exported for the same
// checker. It rewrites the JSON with sorted keys and no spacing before
// hashing, covers the address, user agent and device id, and uses the address in its standard form, so the result is the
// same whether it is computed from the values being written or from the
// detail row as the database hands it back.
//
// The request id is taken from the context. Empty text fields are stored as
// null. Events are never updated or deleted by this package.
//
// It lives in the kit because every service writes to the same trails in the
// shared database, and two writers must lock, number and hash identically.
package audit
