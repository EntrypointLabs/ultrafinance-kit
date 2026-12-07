// Package outbox queues messages about a change so that work which happens
// later, such as sending a webhook, is never lost and never queued twice.
//
// # How it works
//
// Enqueue writes one row to the app's outbox table using the caller's
// transaction. Call it inside the same transaction as the change it
// announces: the message is then saved if and only if the change is.
//
// Each message has a topic, a payload stored as JSON, and a dedupe key. The
// database allows one row per app, topic and dedupe key, and Enqueue quietly
// does nothing when that row already exists. Pick a dedupe key that is the
// same every time the same change is retried, such as the id of the row that
// changed, and a retried request will not queue a second message.
//
// This package only adds messages. Workers that read the table claim a row
// for a limited time, do the work and mark it done. A message can be handed
// out more than once, so whatever handles it must be safe to run twice.
package outbox
