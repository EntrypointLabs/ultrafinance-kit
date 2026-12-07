// Package filestore stores files and images in S3-compatible object storage.
//
// It uploads and rehosts images with size, type and SSRF checks, and keeps
// write-once anchors: S3Anchor writes each digest once under Object Lock in
// COMPLIANCE mode with SSE-KMS and checksums, treats a key's oldest version as
// the anchor, and refuses to start unless the bucket is versioned and locked.
package filestore
