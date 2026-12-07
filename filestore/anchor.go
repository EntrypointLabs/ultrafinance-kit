// Write-once S3 storage for small fingerprints such as ledger checkpoint digests. Each object is written once with
// If-None-Match, locked in compliance mode until its retain-until date, encrypted with a named KMS key and sent
// with MD5 and SHA-256 checksums. The anchor for a key is always its oldest version, found by listing versions,
// so a delete marker followed by a fresh write can never replace it. Writing the same key and digest again
// returns the first reference; a different digest under an existing key is an error. Verify checks the bucket
// keeps versions and has object lock on.

package filestore

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// These bound how long a write waits for a racing writer's object to become readable.
const (
	anchorReadTries = 5
	anchorReadPause = 200 * time.Millisecond
)

var ErrAnchorMismatch = errors.New("filestore: a different digest is already stored under this key")

var ErrAnchorNotFound = errors.New("filestore: no digest is stored under this key")

var ErrBucketNotLocked = errors.New("filestore: bucket is not safe for write-once storage")

// AnchorConfig holds the bucket, login, key prefix, KMS key and lock period for write-once digests.
type AnchorConfig struct {
	Bucket          string
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	KeyPrefix       string
	KMSKeyID        string
	RetentionYears  int
	UsePathStyle    bool
	Now             func() time.Time
}

// S3Anchor writes digests to S3 exactly once, each locked so nobody can change or delete it before its date.
type S3Anchor struct {
	client    *s3.Client
	bucket    string
	keyPrefix string
	kmsKeyID  string
	years     int
	now       func() time.Time
}

// NewS3Anchor checks the settings and returns a store that writes locked, KMS-encrypted digests to the bucket.
func NewS3Anchor(ctx context.Context, cfg AnchorConfig) (*S3Anchor, error) {
	switch {
	case strings.TrimSpace(cfg.Bucket) == "":
		return nil, NewValidationError("bucket", "is required")
	case strings.TrimSpace(cfg.Region) == "":
		return nil, NewValidationError("region", "is required")
	case strings.TrimSpace(cfg.KMSKeyID) == "":
		return nil, NewValidationError("kms key id", "is required")
	case cfg.RetentionYears < 1:
		return nil, NewValidationError("retention years", "must be at least 1")
	case (cfg.AccessKeyID == "") != (cfg.SecretAccessKey == ""):
		return nil, NewValidationError("credentials", "access key id and secret access key must be set together")
	}
	prefix := strings.Trim(cfg.KeyPrefix, "/")
	if prefix != "" {
		if err := validateSegments("key prefix", prefix); err != nil {
			return nil, err
		}
	}
	client, err := newS3Client(ctx, s3ClientConfig{
		Region: cfg.Region, Endpoint: cfg.Endpoint, AccessKeyID: cfg.AccessKeyID,
		SecretAccessKey: cfg.SecretAccessKey, UsePathStyle: cfg.UsePathStyle,
	})
	if err != nil {
		return nil, err
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &S3Anchor{client: client, bucket: cfg.Bucket, keyPrefix: prefix, kmsKeyID: cfg.KMSKeyID, years: cfg.RetentionYears, now: now}, nil
}

// Verify refuses unless the bucket keeps every version and has object lock on with a compliance-mode default.
func (a *S3Anchor) Verify(ctx context.Context) error {
	ver, err := a.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(a.bucket)})
	if err != nil {
		return NewStorageError("get bucket versioning", err)
	}
	if ver.Status != types.BucketVersioningStatusEnabled {
		return fmt.Errorf("%w: versioning is %q, want Enabled", ErrBucketNotLocked, ver.Status)
	}
	lock, err := a.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(a.bucket)})
	if err != nil {
		return NewStorageError("get object lock configuration", err)
	}
	conf := lock.ObjectLockConfiguration
	if conf == nil || conf.ObjectLockEnabled != types.ObjectLockEnabledEnabled {
		return fmt.Errorf("%w: object lock is not enabled", ErrBucketNotLocked)
	}
	if conf.Rule == nil || conf.Rule.DefaultRetention == nil || conf.Rule.DefaultRetention.Mode != types.ObjectLockRetentionModeCompliance {
		return fmt.Errorf("%w: default retention must be in COMPLIANCE mode", ErrBucketNotLocked)
	}
	return nil
}

// Put writes the digest under key once and returns its s3:// reference; the same digest again returns the same reference.
func (a *S3Anchor) Put(ctx context.Context, key string, digest []byte) (string, error) {
	full, err := a.fullKey(key)
	if err != nil {
		return "", err
	}
	if len(digest) == 0 {
		return "", NewValidationError("digest", "is required")
	}
	body := []byte(hex.EncodeToString(digest))
	sumMD5, sumSHA := md5.Sum(body), sha256.Sum256(body)
	out, err := a.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:                    aws.String(a.bucket),
		Key:                       aws.String(full),
		Body:                      bytes.NewReader(body),
		ContentLength:             aws.Int64(int64(len(body))),
		ContentType:               aws.String("text/plain"),
		ContentMD5:                aws.String(base64.StdEncoding.EncodeToString(sumMD5[:])),
		ChecksumSHA256:            aws.String(base64.StdEncoding.EncodeToString(sumSHA[:])),
		IfNoneMatch:               aws.String("*"),
		ObjectLockMode:            types.ObjectLockModeCompliance,
		ObjectLockRetainUntilDate: aws.Time(a.now().UTC().AddDate(a.years, 0, 0)),
		ServerSideEncryption:      types.ServerSideEncryptionAwsKms,
		SSEKMSKeyId:               aws.String(a.kmsKeyID),
	})
	if err != nil && !isAlreadyWritten(err) {
		return "", NewStorageError("put object", err)
	}
	if err == nil && aws.ToString(out.VersionId) == "" {
		return "", NewStorageError("put object", errors.New("no version id returned; is versioning on?"))
	}
	return a.existing(ctx, full, digest)
}

// Get returns the digest stored under key, or ErrAnchorNotFound when there is none.
func (a *S3Anchor) Get(ctx context.Context, key string) ([]byte, error) {
	full, err := a.fullKey(key)
	if err != nil {
		return nil, err
	}
	digest, _, err := a.read(ctx, full)
	return digest, err
}

// existing reads the object a racing or earlier writer stored and returns its reference only if it holds the same digest.
func (a *S3Anchor) existing(ctx context.Context, full string, digest []byte) (string, error) {
	for try := 1; ; try++ {
		stored, version, err := a.read(ctx, full)
		if errors.Is(err, ErrAnchorNotFound) && try < anchorReadTries {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(anchorReadPause):
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if !bytes.Equal(stored, digest) {
			return "", fmt.Errorf("%w: %s holds %x, want %x", ErrAnchorMismatch, full, stored, digest)
		}
		return a.ref(full, version), nil
	}
}

// oldest returns the id of the first version ever written under the full key, ignoring delete markers.
func (a *S3Anchor) oldest(ctx context.Context, full string) (string, error) {
	var first string
	pages := s3.NewListObjectVersionsPaginator(a.client, &s3.ListObjectVersionsInput{Bucket: aws.String(a.bucket), Prefix: aws.String(full)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return "", NewStorageError("list object versions", err)
		}
		for _, v := range page.Versions {
			if aws.ToString(v.Key) == full {
				first = aws.ToString(v.VersionId)
			}
		}
	}
	if first == "" {
		return "", ErrAnchorNotFound
	}
	return first, nil
}

// read fetches the oldest version under the full key and decodes the stored digest and its version.
func (a *S3Anchor) read(ctx context.Context, full string) ([]byte, string, error) {
	version, err := a.oldest(ctx, full)
	if err != nil {
		return nil, "", err
	}
	out, err := a.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(full), VersionId: aws.String(version)})
	if err != nil {
		return nil, "", NewStorageError("get object", err)
	}
	defer func() { _ = out.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(out.Body, 1024))
	if err != nil {
		return nil, "", NewStorageError("read object", err)
	}
	digest, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, "", NewStorageError("decode object", err)
	}
	return digest, aws.ToString(out.VersionId), nil
}

// fullKey checks the key and puts it under the store prefix.
func (a *S3Anchor) fullKey(key string) (string, error) {
	if err := validateSegments("key", key); err != nil {
		return "", err
	}
	if a.keyPrefix != "" {
		key = a.keyPrefix + "/" + key
	}
	if len(key) > maxKeyBytes {
		return "", NewValidationError("key", "exceeds 1024 bytes")
	}
	return key, nil
}

// ref builds the s3:// reference of one stored version.
func (a *S3Anchor) ref(full, version string) string {
	if version == "" {
		return fmt.Sprintf("s3://%s/%s", a.bucket, full)
	}
	return fmt.Sprintf("s3://%s/%s?versionId=%s", a.bucket, full, version)
}

// isAlreadyWritten reports whether S3 refused the write because the key exists or a racing write is in progress.
func isAlreadyWritten(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "PreconditionFailed" || apiErr.ErrorCode() == "ConditionalRequestConflict") {
		return true
	}
	var respErr *awshttp.ResponseError
	return errors.As(err, &respErr) &&
		(respErr.HTTPStatusCode() == http.StatusPreconditionFailed || respErr.HTTPStatusCode() == http.StatusConflict)
}
