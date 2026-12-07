package filestore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// maxKeyBytes is the longest storage name allowed, in bytes.
const maxKeyBytes = 1024

// Store is the set of actions needed to save, delete and link to stored files.
type Store interface {
	ObjectKey(parts ...string) (string, error)
	Put(ctx context.Context, key string, body io.Reader, contentType string, size int64) (string, error)
	Delete(ctx context.Context, key string) error
	URLForKey(key string) string
	KeyFromURL(rawURL string) (string, error)
}

// S3Config holds the bucket, region, login and public link settings for S3 storage.
type S3Config struct {
	Bucket          string
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	PublicBaseURL   string
	KeyPrefix       string
	UsePathStyle    bool
}

// S3Store saves and deletes files in an S3 bucket and builds their public links.
type S3Store struct {
	client    *s3.Client
	bucket    string
	keyPrefix string
	baseURL   *url.URL
}

// This line makes the build fail if S3Store stops matching the Store interface.
var _ Store = (*S3Store)(nil)

// NewS3Store checks the settings and connects to S3, returning a ready store.
func NewS3Store(ctx context.Context, cfg S3Config) (*S3Store, error) {
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, NewValidationError("bucket", "is required")
	}
	if strings.TrimSpace(cfg.Region) == "" {
		return nil, NewValidationError("region", "is required")
	}
	if (cfg.AccessKeyID == "") != (cfg.SecretAccessKey == "") {
		return nil, NewValidationError("credentials", "access key id and secret access key must be set together")
	}
	baseURL, err := parseBaseURL(cfg.PublicBaseURL)
	if err != nil {
		return nil, err
	}
	keyPrefix := strings.Trim(cfg.KeyPrefix, "/")
	if keyPrefix != "" {
		if err := validateSegments("key prefix", keyPrefix); err != nil {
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
	return &S3Store{client: client, bucket: cfg.Bucket, keyPrefix: keyPrefix, baseURL: baseURL}, nil
}

// s3ClientConfig holds the connection settings every S3 client in this package is built from.
type s3ClientConfig struct {
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	UsePathStyle    bool
}

// newS3Client loads AWS settings, using fixed keys when given, and returns an S3 client for the region or endpoint.
func newS3Client(ctx context.Context, cfg s3ClientConfig) (*s3.Client, error) {
	httpClient := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.TLSClientConfig = pqtls.Config("")
	})
	loadOpts := []func(*config.LoadOptions) error{config.WithRegion(cfg.Region), config.WithHTTPClient(httpClient)}
	if cfg.AccessKeyID != "" {
		loadOpts = append(loadOpts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		))
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, NewStorageError("load aws config", err)
	}
	return s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.UsePathStyle
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
	}), nil
}

// Put uploads a file under the given name and returns its public link.
func (s *S3Store) Put(ctx context.Context, key string, body io.Reader, contentType string, size int64) (string, error) {
	if err := s.validateKey(key); err != nil {
		return "", err
	}
	input := &s3.PutObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), Body: body}
	if contentType != "" {
		input.ContentType = aws.String(contentType)
	}
	if size >= 0 {
		input.ContentLength = aws.Int64(size)
	}
	if _, err := s.client.PutObject(ctx, input); err != nil {
		return "", NewStorageError("put object", err)
	}
	return s.URLForKey(key), nil
}

// Delete removes a file by name and treats a file that is already gone as success.
func (s *S3Store) Delete(ctx context.Context, key string) error {
	if err := s.validateKey(key); err != nil {
		return err
	}
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil && !isObjectNotFound(err) {
		return NewStorageError("delete object", err)
	}
	return nil
}

// ObjectKey joins safe name parts into a full storage name under the store prefix.
func (s *S3Store) ObjectKey(parts ...string) (string, error) {
	if len(parts) == 0 {
		return "", NewValidationError("key", "at least one part is required")
	}
	for _, part := range parts {
		if strings.HasPrefix(part, "/") {
			return "", NewValidationError("key", "parts must not be absolute paths")
		}
		if err := validateSegments("key", part); err != nil {
			return "", err
		}
	}
	key := strings.Join(parts, "/")
	if s.keyPrefix != "" {
		key = s.keyPrefix + "/" + key
	}
	if len(key) > maxKeyBytes {
		return "", NewValidationError("key", "exceeds 1024 bytes")
	}
	return key, nil
}

// URLForKey returns the public link for a stored file name.
func (s *S3Store) URLForKey(key string) string {
	return s.baseURL.JoinPath(strings.Split(key, "/")...).String()
}

// KeyFromURL turns one of this store's public links back into its storage name.
func (s *S3Store) KeyFromURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", NewValidationError("url", "is not a valid URL")
	}
	if u.Scheme != s.baseURL.Scheme || !strings.EqualFold(u.Host, s.baseURL.Host) ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", NewValidationError("url", "is not under the public base URL")
	}
	basePath := strings.TrimSuffix(s.baseURL.Path, "/") + "/"
	key, ok := strings.CutPrefix(u.Path, basePath)
	if !ok {
		return "", NewValidationError("url", "is not under the public base URL")
	}
	if err := s.validateKey(key); err != nil {
		return "", err
	}
	return key, nil
}

// validateKey checks a storage name is safe, short enough and inside the store prefix.
func (s *S3Store) validateKey(key string) error {
	if err := validateSegments("key", key); err != nil {
		return err
	}
	if len(key) > maxKeyBytes {
		return NewValidationError("key", "exceeds 1024 bytes")
	}
	if s.keyPrefix != "" && !strings.HasPrefix(key, s.keyPrefix+"/") {
		return NewValidationError("key", "is outside the store key prefix")
	}
	return nil
}

// validateSegments rejects paths with empty parts, dot parts, backslashes or control characters.
func validateSegments(field, path string) error {
	if !utf8.ValidString(path) {
		return NewValidationError(field, "must be valid UTF-8")
	}
	for segment := range strings.SplitSeq(path, "/") {
		switch {
		case segment == "":
			return NewValidationError(field, "must not contain empty path segments")
		case segment == "." || segment == "..":
			return NewValidationError(field, "must not contain relative path segments")
		case strings.ContainsFunc(segment, func(r rune) bool { return r == '\\' || unicode.IsControl(r) }):
			return NewValidationError(field, "must not contain backslashes or control characters")
		}
	}
	return nil
}

// parseBaseURL checks the public base link is a plain http or https address.
func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, NewValidationError("public base URL", "must be an absolute http(s) URL without query or fragment")
	}
	return u, nil
}

// isObjectNotFound reports whether S3 said the file was missing, but not the whole bucket.
func isObjectNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchBucket" {
		return false
	}
	var respErr *awshttp.ResponseError
	return errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound
}
