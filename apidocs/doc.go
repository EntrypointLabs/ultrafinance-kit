// Package apidocs serves a service's OpenAPI spec and a browsable reference page.
//
// Register mounts the reference page and the raw spec on a router, with the
// page's static assets embedded in the binary, behind any extra handlers the
// caller passes (for example a guard).
package apidocs
