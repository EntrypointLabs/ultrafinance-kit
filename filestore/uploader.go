package filestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
)

// These are the default size and dimension limits applied to uploaded images.
const (
	defaultMaxBytes  = 10 << 20
	defaultMaxWidth  = 2048
	defaultMaxHeight = 2048
	defaultMaxPixels = 40_000_000
)

// ImageConfig sets the size, dimension and file type limits for uploaded images.
type ImageConfig struct {
	MaxBytes     int64
	MaxWidth     int
	MaxHeight    int
	MaxPixels    int64
	AllowedTypes []string
}

// UploadedImageUploader checks uploaded images and saves them to file storage.
type UploadedImageUploader struct {
	store   Store
	cfg     ImageConfig
	allowed map[string]bool
}

// NewUploadedImageUploader checks the settings, fills in defaults and returns a ready uploader.
func NewUploadedImageUploader(store Store, cfg ImageConfig) (*UploadedImageUploader, error) {
	if store == nil {
		return nil, NewValidationError("store", "is required")
	}
	if cfg.MaxBytes < 0 || cfg.MaxWidth < 0 || cfg.MaxHeight < 0 || cfg.MaxPixels < 0 {
		return nil, NewValidationError("image config", "limits must not be negative")
	}
	cfg = cfg.withDefaults()
	allowed := make(map[string]bool, len(cfg.AllowedTypes))
	for _, ct := range cfg.AllowedTypes {
		if _, ok := imageFormats[ct]; !ok {
			return nil, NewValidationError("allowed types", "unsupported image type "+ct)
		}
		allowed[ct] = true
	}
	return &UploadedImageUploader{store: store, cfg: cfg, allowed: allowed}, nil
}

// withDefaults fills any limit left at zero with its standard default value.
func (c ImageConfig) withDefaults() ImageConfig {
	if c.MaxBytes == 0 {
		c.MaxBytes = defaultMaxBytes
	}
	if c.MaxWidth == 0 {
		c.MaxWidth = defaultMaxWidth
	}
	if c.MaxHeight == 0 {
		c.MaxHeight = defaultMaxHeight
	}
	if c.MaxPixels == 0 {
		c.MaxPixels = defaultMaxPixels
	}
	if len(c.AllowedTypes) == 0 {
		c.AllowedTypes = []string{ContentTypePNG, ContentTypeJPEG, ContentTypeWebP}
	}
	return c
}

// Upload checks an image, shrinks it to fit the size limits, re-saves it and returns its public link.
func (u *UploadedImageUploader) Upload(ctx context.Context, prefix string, r io.Reader) (string, error) {
	data, contentType, err := u.readImage(r)
	if err != nil {
		return "", err
	}
	img, err := decodeImage(data)
	if err != nil {
		return "", err
	}
	outType := ContentTypePNG
	if contentType == ContentTypeJPEG {
		outType = ContentTypeJPEG
	}
	encoded, err := EncodeImage(ResizeImage(img, u.cfg.MaxWidth, u.cfg.MaxHeight), outType)
	if err != nil {
		return "", err
	}
	return u.put(ctx, prefix, encoded, outType)
}

// UploadOriginal checks an image and saves it exactly as given, returning its public link.
func (u *UploadedImageUploader) UploadOriginal(ctx context.Context, prefix string, r io.Reader) (string, error) {
	data, contentType, err := u.readImage(r)
	if err != nil {
		return "", err
	}
	if _, err := decodeImage(data); err != nil {
		return "", err
	}
	return u.put(ctx, prefix, data, contentType)
}

// Delete removes a previously uploaded image using its public link.
func (u *UploadedImageUploader) Delete(ctx context.Context, url string) error {
	key, err := u.store.KeyFromURL(url)
	if err != nil {
		return err
	}
	return u.store.Delete(ctx, key)
}

// readImage reads an image within the size limit and checks its type and dimensions.
func (u *UploadedImageUploader) readImage(r io.Reader) ([]byte, string, error) {
	data, err := readLimited(r, u.cfg.MaxBytes)
	if err != nil {
		return nil, "", err
	}
	contentType, err := DetectImageContentType(data)
	if err != nil {
		return nil, "", err
	}
	if !u.allowed[contentType] {
		return nil, "", NewValidationError("content type", "image type is not allowed")
	}
	cfg, err := decodeConfig(data, contentType)
	if err != nil {
		return nil, "", err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > u.cfg.MaxPixels {
		return nil, "", NewValidationError("image", "dimensions exceed the pixel limit")
	}
	return data, contentType, nil
}

// put saves image bytes under a name based on their content and returns the public link.
func (u *UploadedImageUploader) put(ctx context.Context, prefix string, data []byte, contentType string) (string, error) {
	key, err := u.contentKey(prefix, data, contentType)
	if err != nil {
		return "", err
	}
	return u.store.Put(ctx, key, bytes.NewReader(data), contentType, int64(len(data)))
}

// contentKey builds a storage name from a fingerprint of the image bytes, so the same image always gets the same name.
func (u *UploadedImageUploader) contentKey(prefix string, data []byte, contentType string) (string, error) {
	ext, err := ExtensionForContentType(contentType)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	parts := []string{hex.EncodeToString(sum[:]) + ext}
	if prefix != "" {
		parts = append([]string{prefix}, parts...)
	}
	return u.store.ObjectKey(parts...)
}

// readLimited reads all data up to a size limit and rejects data that is too large or empty.
func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("filestore: read image: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, NewValidationError("image", "exceeds the maximum size")
	}
	if len(data) == 0 {
		return nil, NewValidationError("image", "is empty")
	}
	return data, nil
}
