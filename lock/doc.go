// Package lock lets replicas of a service take turns on a job.
//
// Advisory, TryAdvisory and AdvisoryXact use Postgres advisory locks, which
// need no table and are freed when the connection or transaction ends; a
// waiter polls and hands its connection back between tries. The Postgres and
// Redis lockers hold a leased, renewable lock with an owner token for work
// that must outlive one connection.
package lock
