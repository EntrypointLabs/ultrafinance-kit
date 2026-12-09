// Keeps private files in an S3 bucket that has no public links: a file is written, read back and deleted only by the
// service that holds the store, every write asks S3 to encrypt it at rest, and a read is capped in size.
// MemoryPrivateStore is the in-memory stand-in for tests and local runs.

package filestore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// MaxPrivateFileBytes is the largest private file the store writes or reads back.
const MaxPrivateFileBytes = 32 << 20

var ErrFileNotFound = errors.New("filestore: no file is stored under this key")

// PrivateStore is the set of actions needed to keep files nobody outside the service can link to.
type PrivateStore interface {
	Put(ctx context.Context, key string, data []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

// PrivateConfig holds the bucket, region, login and key prefix of a private S3 bucket.
type PrivateConfig struct {
	Bucket          string
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	KeyPrefix       string
	UsePathStyle    bool
}

// S3PrivateStore writes, reads and deletes files in a private S3 bucket under one key prefix.
type S3PrivateStore struct {
	client    *s3.Client
	bucket    string
	keyPrefix string
}

// MemoryPrivateStore keeps private files in memory instead of S3, so tests and local runs need no bucket.
type MemoryPrivateStore struct {
	mu    sync.Mutex
	files map[string][]byte
}

// These lines make the build fail if a store stops matching the PrivateStore interface.
var (
	_ PrivateStore = (*S3PrivateStore)(nil)
	_ PrivateStore = (*MemoryPrivateStore)(nil)
)

// NewS3PrivateStore checks the settings and connects to S3, returning a ready private store.
func NewS3PrivateStore(ctx context.Context, cfg PrivateConfig) (*S3PrivateStore, error) {
	switch {
	case strings.TrimSpace(cfg.Bucket) == "":
		return nil, NewValidationError("bucket", "is required")
	case strings.TrimSpace(cfg.Region) == "":
		return nil, NewValidationError("region", "is required")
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
	return &S3PrivateStore{client: client, bucket: cfg.Bucket, keyPrefix: prefix}, nil
}

// Put writes the file under key, encrypted at rest, replacing whatever was there.
func (s *S3PrivateStore) Put(ctx context.Context, key string, data []byte, contentType string) error {
	full, err := privateKey(s.keyPrefix, key)
	if err != nil {
		return err
	}
	if len(data) > MaxPrivateFileBytes {
		return NewValidationError("file", "is larger than the store keeps")
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:               aws.String(s.bucket),
		Key:                  aws.String(full),
		Body:                 bytes.NewReader(data),
		ContentLength:        aws.Int64(int64(len(data))),
		ContentType:          aws.String(contentType),
		ServerSideEncryption: types.ServerSideEncryptionAes256,
	})
	if err != nil {
		return NewStorageError("put private object", err)
	}
	return nil
}

// Get returns the file stored under key, or ErrFileNotFound when there is none.
func (s *S3PrivateStore) Get(ctx context.Context, key string) ([]byte, error) {
	full, err := privateKey(s.keyPrefix, key)
	if err != nil {
		return nil, err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(full)})
	if err != nil {
		if isObjectNotFound(err) {
			return nil, ErrFileNotFound
		}
		return nil, NewStorageError("get private object", err)
	}
	defer func() { _ = out.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(out.Body, MaxPrivateFileBytes+1))
	if err != nil {
		return nil, NewStorageError("read private object", err)
	}
	if len(data) > MaxPrivateFileBytes {
		return nil, NewValidationError("file", "is larger than the store keeps")
	}
	return data, nil
}

// Delete removes the file stored under key and treats one that is already gone as success.
func (s *S3PrivateStore) Delete(ctx context.Context, key string) error {
	full, err := privateKey(s.keyPrefix, key)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(full)})
	if err != nil && !isObjectNotFound(err) {
		return NewStorageError("delete private object", err)
	}
	return nil
}

// NewMemoryPrivateStore creates an empty in-memory private store for tests and local runs.
func NewMemoryPrivateStore() *MemoryPrivateStore {
	return &MemoryPrivateStore{files: map[string][]byte{}}
}

// Put keeps a copy of the file under key, replacing whatever was there.
func (m *MemoryPrivateStore) Put(_ context.Context, key string, data []byte, _ string) error {
	full, err := privateKey("", key)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[full] = bytes.Clone(data)
	return nil
}

// Get returns a copy of the file kept under key, or ErrFileNotFound when there is none.
func (m *MemoryPrivateStore) Get(_ context.Context, key string) ([]byte, error) {
	if _, err := privateKey("", key); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[key]
	if !ok {
		return nil, ErrFileNotFound
	}
	return bytes.Clone(data), nil
}

// Delete forgets the file kept under key; one that is already gone is success.
func (m *MemoryPrivateStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, key)
	return nil
}

// Keys lists the key of every file the in-memory store holds, for tests.
func (m *MemoryPrivateStore) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.files))
	for key := range m.files {
		keys = append(keys, key)
	}
	return keys
}

// privateKey checks a caller's key and puts it under the store prefix.
func privateKey(prefix, key string) (string, error) {
	if strings.HasPrefix(key, "/") {
		return "", NewValidationError("key", "must not be an absolute path")
	}
	if err := validateSegments("key", key); err != nil {
		return "", err
	}
	if prefix != "" {
		key = prefix + "/" + key
	}
	if len(key) > maxKeyBytes {
		return "", NewValidationError("key", "exceeds 1024 bytes")
	}
	return key, nil
}
