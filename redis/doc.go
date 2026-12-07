// Package redis wraps the Redis client every UltraFinance service shares.
//
// It connects to a single node or a cluster, offers typed get and set, a
// cache with single-flight loading, and channel subscriptions, and never
// prints its password. BusinessEnv lets a service read the business Redis
// from REDIS_BUSINESS_* while still accepting the old REDIS_* names.
package redis
