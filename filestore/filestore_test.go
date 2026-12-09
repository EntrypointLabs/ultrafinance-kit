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
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// memStore is an in-memory file store used by tests.
type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	types   map[string]string
	puts    int
}

// newMemStore returns an empty in-memory store.
func newMemStore() *memStore {
	return &memStore{objects: map[string][]byte{}, types: map[string]string{}}
}

// ObjectKey checks the name parts and joins them under a fixed media folder.
func (m *memStore) ObjectKey(parts ...string) (string, error) {
	for _, p := range parts {
		if err := validateSegments("key", p); err != nil {
			return "", err
		}
	}
	return "media/" + strings.Join(parts, "/"), nil
}

// Put saves the file bytes and type in memory and returns a test link.
func (m *memStore) Put(_ context.Context, key string, body io.Reader, contentType string, _ int64) (string, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = data
	m.types[key] = contentType
	m.puts++
	return m.URLForKey(key), nil
}

// Delete removes a file from memory.
func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

// URLForKey returns a test link for a stored file name.
func (m *memStore) URLForKey(key string) string {
	return "https://cdn.test/" + key
}

// KeyFromURL turns a test link back into its stored file name.
func (m *memStore) KeyFromURL(rawURL string) (string, error) {
	key, ok := strings.CutPrefix(rawURL, "https://cdn.test/")
	if !ok {
		return "", NewValidationError("url", "is not under the public base URL")
	}
	return key, nil
}

// keys lists the names of all files currently stored.
func (m *memStore) keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Keys(m.objects))
}

// testImage builds a colourful image of the given size for tests.
func testImage(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.NRGBA{R: uint8(x * 7), G: uint8(y * 13), B: uint8((x ^ y) * 3), A: 255})
		}
	}
	return img
}

// pngBytes returns a test image of the given size saved as PNG.
func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, testImage(w, h)); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// jpegBytes returns a test image of the given size saved as JPEG.
func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, testImage(w, h), nil); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

// pngHeader builds just the start of a PNG file claiming the given size, with no picture data.
func pngHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := []byte{
		0, 0, 0, 13, 'I', 'H', 'D', 'R',
		byte(w >> 24), byte(w >> 16), byte(w >> 8), byte(w),
		byte(h >> 24), byte(h >> 16), byte(h >> 8), byte(h),
		8, 6, 0, 0, 0,
	}
	buf.Write(ihdr)
	buf.WriteString(strings.Repeat("\x00", 4))
	return buf.Bytes()
}

// newUploader builds an image uploader backed by an in-memory store for tests.
func newUploader(t *testing.T, cfg ImageConfig) (*UploadedImageUploader, *memStore) {
	t.Helper()
	store := newMemStore()
	u, err := NewUploadedImageUploader(store, cfg)
	if err != nil {
		t.Fatalf("NewUploadedImageUploader: %v", err)
	}
	return u, store
}

// allowLoopback blocks the same addresses as normal but lets tests reach the local machine.
func allowLoopback(addr netip.Addr) bool {
	return !addr.Unmap().IsLoopback() && isDisallowedIP(addr)
}

// newImageServer starts a local test web server that serves images and various redirects.
func newImageServer(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/img.png", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/chunked.png", func(w http.ResponseWriter, _ *http.Request) {
		for chunk := range slices.Chunk(body, 64) {
			_, _ = w.Write(chunk)
			w.(http.Flusher).Flush()
		}
	})
	mux.HandleFunc("/to-private", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://10.0.0.1/img.png", http.StatusFound)
	})
	mux.HandleFunc("/to-metadata", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://169.254.169.254/latest/meta-data/", http.StatusFound)
	})
	mux.HandleFunc("/to-http", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/img.png", http.StatusFound)
	})
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newRehoster builds a rehoster backed by an in-memory store for tests.
func newRehoster(t *testing.T, client *http.Client, cfg RehostConfig, blocked func(netip.Addr) bool) (*ImageRehoster, *memStore) {
	t.Helper()
	u, store := newUploader(t, ImageConfig{})
	r, err := NewImageRehoster(u, client, cfg)
	if err != nil {
		t.Fatalf("NewImageRehoster: %v", err)
	}
	if blocked != nil {
		r.blocked = blocked
	}
	return r, store
}

// fakeS3 is a tiny stand-in for the S3 service that keeps files in memory.
type fakeS3 struct {
	mu        sync.Mutex
	objects   map[string][]byte
	types     map[string]string
	encrypted map[string]string
}

// ServeHTTP handles upload, read and delete requests like S3 would for one known bucket.
func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != "media-bucket" {
		writeS3Error(w, "NoSuchBucket")
		return
	}
	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.objects[key] = data
		f.types[key] = r.Header.Get("Content-Type")
		if f.encrypted != nil {
			f.encrypted[key] = r.Header.Get("x-amz-server-side-encryption")
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		data, ok := f.objects[key]
		if !ok {
			writeS3Error(w, "NoSuchKey")
			return
		}
		w.Header().Set("Content-Type", f.types[key])
		_, _ = w.Write(data)
	case http.MethodDelete:
		if _, ok := f.objects[key]; !ok {
			writeS3Error(w, "NoSuchKey")
			return
		}
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// writeS3Error sends a not-found error in the same format S3 uses.
func writeS3Error(w http.ResponseWriter, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>not found</Message></Error>`)
}

// newTestS3Store builds an S3Store that talks to the fake S3 server.
func newTestS3Store(t *testing.T, bucket string) (*S3Store, *fakeS3) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("AWS_CONFIG_FILE", missing)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", missing)
	fake := &fakeS3{objects: map[string][]byte{}, types: map[string]string{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	store, err := NewS3Store(context.Background(), S3Config{
		Bucket:          bucket,
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		PublicBaseURL:   "https://cdn.example.com/assets/",
		KeyPrefix:       "/uploads/",
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("NewS3Store: %v", err)
	}
	return store, fake
}

// TestEndToEnd walks the main flow of uploading, re-uploading, deleting and rehosting an image.
func TestEndToEnd(t *testing.T) {
	t.Run("upload resizes and reencodes", func(t *testing.T) {
		u, store := newUploader(t, ImageConfig{MaxWidth: 50, MaxHeight: 50})
		url, err := u.Upload(context.Background(), "avatars", bytes.NewReader(pngBytes(t, 200, 100)))
		if err != nil {
			t.Fatalf("Upload: %v", err)
		}
		key, err := store.KeyFromURL(url)
		if err != nil {
			t.Fatalf("KeyFromURL: %v", err)
		}
		stored := store.objects[key]
		sum := sha256.Sum256(stored)
		if want := "media/avatars/" + hex.EncodeToString(sum[:]) + ".png"; key != want {
			t.Fatalf("key = %q, want %q", key, want)
		}
		img, err := png.Decode(bytes.NewReader(stored))
		if err != nil {
			t.Fatalf("stored object is not png: %v", err)
		}
		if b := img.Bounds(); b.Dx() != 50 || b.Dy() != 25 {
			t.Fatalf("stored image is %dx%d, want 50x25", b.Dx(), b.Dy())
		}
	})

	t.Run("same content gets the same link", func(t *testing.T) {
		u, store := newUploader(t, ImageConfig{})
		ctx := context.Background()
		data := pngBytes(t, 30, 20)

		first, err := u.Upload(ctx, "p", bytes.NewReader(data))
		if err != nil {
			t.Fatalf("first Upload: %v", err)
		}
		second, err := u.Upload(ctx, "p", bytes.NewReader(data))
		if err != nil {
			t.Fatalf("second Upload: %v", err)
		}
		if first != second {
			t.Fatalf("same content produced different URLs %q and %q", first, second)
		}
		other, err := u.Upload(ctx, "p", bytes.NewReader(pngBytes(t, 31, 20)))
		if err != nil {
			t.Fatalf("other Upload: %v", err)
		}
		if other == first {
			t.Fatal("different content produced the same URL")
		}
		original := jpegBytes(t, 30, 20)
		orig1, err := u.UploadOriginal(ctx, "p", bytes.NewReader(original))
		if err != nil {
			t.Fatalf("UploadOriginal: %v", err)
		}
		orig2, err := u.UploadOriginal(ctx, "p", bytes.NewReader(original))
		if err != nil {
			t.Fatalf("UploadOriginal again: %v", err)
		}
		sum := sha256.Sum256(original)
		if want := "https://cdn.test/media/p/" + hex.EncodeToString(sum[:]) + ".jpg"; orig1 != want || orig2 != want {
			t.Fatalf("UploadOriginal urls = %q, %q; want %q", orig1, orig2, want)
		}
		if len(store.keys()) != 3 {
			t.Fatalf("stored %d objects, want 3", len(store.keys()))
		}
	})

	t.Run("delete removes the upload and refuses foreign links", func(t *testing.T) {
		u, store := newUploader(t, ImageConfig{})
		url, err := u.Upload(context.Background(), "p", bytes.NewReader(pngBytes(t, 10, 10)))
		if err != nil {
			t.Fatalf("Upload: %v", err)
		}
		if err := u.Delete(context.Background(), url); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if len(store.keys()) != 0 {
			t.Fatal("object was not deleted")
		}
		if err := u.Delete(context.Background(), "https://elsewhere.test/x.png"); !IsValidation(err) {
			t.Fatalf("Delete foreign url error = %v, want validation error", err)
		}
	})

	t.Run("rehost copies a remote image once", func(t *testing.T) {
		srv := newImageServer(t, pngBytes(t, 40, 30))
		r, store := newRehoster(t, srv.Client(), RehostConfig{Prefix: "rehosted"}, allowLoopback)
		for _, path := range []string{"/img.png", "/chunked.png"} {
			url, err := r.Rehost(context.Background(), srv.URL+path)
			if err != nil {
				t.Fatalf("Rehost(%s): %v", path, err)
			}
			if !strings.HasPrefix(url, "https://cdn.test/media/rehosted/") {
				t.Fatalf("Rehost url = %q", url)
			}
		}
		if len(store.keys()) != 1 {
			t.Fatalf("stored %d objects, want 1 content-addressed object", len(store.keys()))
		}
	})
}

// TestImageSafety checks unsafe, oversized or unsupported images are refused and resizing stays in bounds.
func TestImageSafety(t *testing.T) {
	t.Parallel()

	t.Run("upload limits", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			cfg  ImageConfig
			data func(t *testing.T) []byte
		}{
			{name: "too many bytes", cfg: ImageConfig{MaxBytes: 64}, data: func(t *testing.T) []byte { return pngBytes(t, 40, 40) }},
			{name: "too many pixels", cfg: ImageConfig{MaxPixels: 399}, data: func(t *testing.T) []byte { return pngBytes(t, 20, 20) }},
			{name: "type not allowed", cfg: ImageConfig{AllowedTypes: []string{ContentTypePNG}}, data: func(t *testing.T) []byte { return jpegBytes(t, 8, 8) }},
			{name: "gif not allowed by default", cfg: ImageConfig{}, data: func(*testing.T) []byte { return []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00") }},
			{name: "not an image", cfg: ImageConfig{}, data: func(*testing.T) []byte { return []byte("<html></html>") }},
			{name: "empty", cfg: ImageConfig{}, data: func(*testing.T) []byte { return nil }},
			{name: "truncated png", cfg: ImageConfig{}, data: func(t *testing.T) []byte { return pngBytes(t, 20, 20)[:60] }},
			{name: "decompression bomb header", cfg: ImageConfig{}, data: func(*testing.T) []byte { return pngHeader(100_000, 100_000) }},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				u, store := newUploader(t, tt.cfg)
				for _, upload := range []func(context.Context, string, io.Reader) (string, error){u.Upload, u.UploadOriginal} {
					if _, err := upload(context.Background(), "p", bytes.NewReader(tt.data(t))); !IsValidation(err) {
						t.Fatalf("error = %v, want validation error", err)
					}
				}
				if len(store.keys()) != 0 {
					t.Fatal("rejected upload must not be stored")
				}
			})
		}
	})

	t.Run("content type detection", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			data    []byte
			want    string
			wantErr bool
		}{
			{name: "png", data: pngBytes(t, 4, 4), want: ContentTypePNG},
			{name: "jpeg", data: jpegBytes(t, 4, 4), want: ContentTypeJPEG},
			{name: "gif", data: []byte("GIF89a\x01\x00\x01\x00"), want: ContentTypeGIF},
			{name: "webp", data: []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), want: ContentTypeWebP},
			{name: "html", data: []byte("<html><body>hi</body></html>"), wantErr: true},
			{name: "svg", data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), wantErr: true},
			{name: "empty", data: nil, wantErr: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				got, err := DetectImageContentType(tt.data)
				if tt.wantErr {
					if !IsValidation(err) {
						t.Fatalf("error = %v, want validation error", err)
					}
					return
				}
				if err != nil || got != tt.want {
					t.Fatalf("DetectImageContentType = %q, %v; want %q", got, err, tt.want)
				}
			})
		}
	})

	t.Run("svg is never allowed", func(t *testing.T) {
		t.Parallel()
		if _, err := ExtensionForContentType("image/svg+xml"); !IsValidation(err) {
			t.Fatalf("svg error = %v, want validation error", err)
		}
		if _, err := NewUploadedImageUploader(newMemStore(), ImageConfig{AllowedTypes: []string{"image/svg+xml"}}); !IsValidation(err) {
			t.Fatalf("svg allowed type error = %v, want validation error", err)
		}
	})

	t.Run("resize stays in bounds", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			w, h       int
			maxW, maxH int
			wantW      int
			wantH      int
		}{
			{name: "portrait bounded by height", w: 300, h: 600, maxW: 200, maxH: 150, wantW: 75, wantH: 150},
			{name: "smaller image is not upscaled", w: 50, h: 40, maxW: 100, maxH: 100, wantW: 50, wantH: 40},
			{name: "zero height bound means unbounded", w: 400, h: 1000, maxW: 200, maxH: 0, wantW: 200, wantH: 500},
			{name: "extreme ratio keeps one pixel", w: 1000, h: 2, maxW: 100, maxH: 100, wantW: 100, wantH: 1},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				got := ResizeImage(testImage(tt.w, tt.h), tt.maxW, tt.maxH).Bounds()
				if got.Dx() != tt.wantW || got.Dy() != tt.wantH {
					t.Fatalf("ResizeImage(%dx%d, %d, %d) = %dx%d, want %dx%d",
						tt.w, tt.h, tt.maxW, tt.maxH, got.Dx(), got.Dy(), tt.wantW, tt.wantH)
				}
			})
		}
	})
}

// TestRehosterSSRF checks the rehoster refuses private, local, insecure or oversized sources.
func TestRehosterSSRF(t *testing.T) {
	t.Parallel()

	t.Run("unsafe sources", func(t *testing.T) {
		t.Parallel()
		srv := newImageServer(t, pngBytes(t, 40, 30))
		loopbackURL := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
		tests := []struct {
			name    string
			url     string
			blocked func(netip.Addr) bool
		}{
			{name: "plain http", url: "http://example.com/img.png"},
			{name: "loopback literal", url: "https://127.0.0.1/img.png"},
			{name: "ipv4 mapped loopback", url: "https://[::ffff:127.0.0.1]/img.png"},
			{name: "ipv6 loopback", url: "https://[::1]/img.png"},
			{name: "metadata address", url: "https://169.254.169.254/latest/meta-data/"},
			{name: "private address", url: "https://10.1.2.3/img.png"},
			{name: "cgnat address", url: "https://100.100.100.200/img.png"},
			{name: "unspecified address", url: "https://0.0.0.0/img.png"},
			{name: "user info", url: "https://user:pass@example.com/img.png"},
			{name: "hostname resolving to loopback is blocked at dial", url: loopbackURL + "/img.png"},
			{name: "redirect to private address", url: srv.URL + "/to-private", blocked: allowLoopback},
			{name: "redirect to metadata address", url: srv.URL + "/to-metadata", blocked: allowLoopback},
			{name: "redirect to http", url: srv.URL + "/to-http", blocked: allowLoopback},
			{name: "too many redirects", url: srv.URL + "/loop", blocked: allowLoopback},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				r, store := newRehoster(t, srv.Client(), RehostConfig{}, tt.blocked)
				if _, err := r.Rehost(context.Background(), tt.url); !IsValidation(err) {
					t.Fatalf("Rehost(%q) error = %v, want validation error", tt.url, err)
				}
				if len(store.keys()) != 0 {
					t.Fatal("rejected source must not be stored")
				}
			})
		}
	})

	t.Run("oversize", func(t *testing.T) {
		t.Parallel()
		body := pngBytes(t, 64, 64)
		srv := newImageServer(t, body)
		for _, path := range []string{"/img.png", "/chunked.png"} {
			t.Run(path, func(t *testing.T) {
				t.Parallel()
				r, store := newRehoster(t, srv.Client(), RehostConfig{MaxBytes: int64(len(body) - 1)}, allowLoopback)
				if _, err := r.Rehost(context.Background(), srv.URL+path); !IsValidation(err) {
					t.Fatalf("Rehost oversize error = %v, want validation error", err)
				}
				if len(store.keys()) != 0 {
					t.Fatal("oversize source must not be stored")
				}
			})
		}
	})

	t.Run("disallowed addresses", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			addr string
			want bool
		}{
			{addr: "8.8.8.8", want: false},
			{addr: "2606:4700:4700::1111", want: false},
			{addr: "127.0.0.1", want: true},
			{addr: "10.0.0.1", want: true},
			{addr: "172.16.0.1", want: true},
			{addr: "192.168.1.1", want: true},
			{addr: "169.254.169.254", want: true},
			{addr: "100.64.0.1", want: true},
			{addr: "0.0.0.0", want: true},
			{addr: "255.255.255.255", want: true},
			{addr: "224.0.0.1", want: true},
			{addr: "::1", want: true},
			{addr: "fe80::1", want: true},
			{addr: "fd00:ec2::254", want: true},
			{addr: "::ffff:10.0.0.1", want: true},
			{addr: "64:ff9b::a00:1", want: true},
			{addr: "2002:a00:1::", want: true},
		}
		for _, tt := range tests {
			t.Run(tt.addr, func(t *testing.T) {
				t.Parallel()
				if got := isDisallowedIP(netip.MustParseAddr(tt.addr)); got != tt.want {
					t.Fatalf("isDisallowedIP(%s) = %v, want %v", tt.addr, got, tt.want)
				}
			})
		}
	})
}

// TestS3Store checks the S3 store builds safe names, refuses foreign links, repeats writes safely and validates its settings.
func TestS3Store(t *testing.T) {
	t.Run("object key", func(t *testing.T) {
		store, _ := newTestS3Store(t, "media-bucket")
		tests := []struct {
			name    string
			parts   []string
			want    string
			wantErr bool
		}{
			{name: "single part", parts: []string{"a.png"}, want: "uploads/a.png"},
			{name: "nested parts", parts: []string{"avatars/user-1", "a.png"}, want: "uploads/avatars/user-1/a.png"},
			{name: "no parts", parts: nil, wantErr: true},
			{name: "empty part", parts: []string{"avatars", ""}, wantErr: true},
			{name: "dot dot part", parts: []string{"..", "a.png"}, wantErr: true},
			{name: "embedded traversal", parts: []string{"avatars/../../etc", "passwd"}, wantErr: true},
			{name: "absolute part", parts: []string{"/etc/passwd"}, wantErr: true},
			{name: "trailing slash", parts: []string{"avatars/"}, wantErr: true},
			{name: "backslash", parts: []string{`..\secret`}, wantErr: true},
			{name: "control character", parts: []string{"a\x00b"}, wantErr: true},
			{name: "single dot", parts: []string{".", "a.png"}, wantErr: true},
			{name: "too long", parts: []string{strings.Repeat("a", 1100)}, wantErr: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := store.ObjectKey(tt.parts...)
				if tt.wantErr {
					if !IsValidation(err) {
						t.Fatalf("ObjectKey(%q) error = %v, want validation error", tt.parts, err)
					}
					return
				}
				if err != nil || got != tt.want {
					t.Fatalf("ObjectKey(%q) = %q, %v; want %q", tt.parts, got, err, tt.want)
				}
			})
		}
	})

	t.Run("url round trip", func(t *testing.T) {
		store, _ := newTestS3Store(t, "media-bucket")
		key, err := store.ObjectKey("avatars", "my photo #1.png")
		if err != nil {
			t.Fatalf("ObjectKey: %v", err)
		}
		u := store.URLForKey(key)
		if want := "https://cdn.example.com/assets/uploads/avatars/my%20photo%20%231.png"; u != want {
			t.Fatalf("URLForKey = %q, want %q", u, want)
		}
		got, err := store.KeyFromURL(u)
		if err != nil || got != key {
			t.Fatalf("KeyFromURL(%q) = %q, %v; want %q", u, got, err, key)
		}

		rejects := []struct {
			name string
			url  string
		}{
			{name: "other host", url: "https://evil.example.com/assets/uploads/a.png"},
			{name: "other scheme", url: "http://cdn.example.com/assets/uploads/a.png"},
			{name: "outside base path", url: "https://cdn.example.com/other/uploads/a.png"},
			{name: "base path prefix trick", url: "https://cdn.example.com/assetsX/uploads/a.png"},
			{name: "outside key prefix", url: "https://cdn.example.com/assets/private/a.png"},
			{name: "traversal", url: "https://cdn.example.com/assets/uploads/../private/a.png"},
			{name: "encoded traversal", url: "https://cdn.example.com/assets/uploads/%2e%2e/private/a.png"},
			{name: "query", url: "https://cdn.example.com/assets/uploads/a.png?x=1"},
			{name: "user info", url: "https://user@cdn.example.com/assets/uploads/a.png"},
			{name: "base only", url: "https://cdn.example.com/assets/"},
		}
		for _, tt := range rejects {
			t.Run(tt.name, func(t *testing.T) {
				if _, err := store.KeyFromURL(tt.url); !IsValidation(err) {
					t.Fatalf("KeyFromURL(%q) error = %v, want validation error", tt.url, err)
				}
			})
		}
	})

	t.Run("put and delete are replay safe", func(t *testing.T) {
		store, fake := newTestS3Store(t, "media-bucket")
		ctx := context.Background()
		key, err := store.ObjectKey("docs", "a.txt")
		if err != nil {
			t.Fatalf("ObjectKey: %v", err)
		}
		for range 2 {
			u, err := store.Put(ctx, key, strings.NewReader("hello"), "text/plain", 5)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if u != store.URLForKey(key) {
				t.Fatalf("Put url = %q, want %q", u, store.URLForKey(key))
			}
		}
		fake.mu.Lock()
		if len(fake.objects) != 1 || string(fake.objects[key]) != "hello" || fake.types[key] != "text/plain" {
			t.Fatalf("unexpected stored objects %v types %v", fake.objects, fake.types)
		}
		fake.mu.Unlock()

		if err := store.Delete(ctx, key); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := store.Delete(ctx, key); err != nil {
			t.Fatalf("Delete of missing object: %v", err)
		}
		if _, err := store.Put(ctx, "private/a.txt", strings.NewReader("x"), "text/plain", 1); !IsValidation(err) {
			t.Fatalf("Put outside prefix error = %v, want validation error", err)
		}
	})

	t.Run("delete on missing bucket fails", func(t *testing.T) {
		store, _ := newTestS3Store(t, "other-bucket")
		key, err := store.ObjectKey("a.txt")
		if err != nil {
			t.Fatalf("ObjectKey: %v", err)
		}
		err = store.Delete(context.Background(), key)
		var storageErr *StorageError
		if !errors.As(err, &storageErr) {
			t.Fatalf("Delete error = %v, want StorageError", err)
		}
	})

	t.Run("bad settings are rejected", func(t *testing.T) {
		tests := []struct {
			name string
			cfg  S3Config
		}{
			{name: "half credentials", cfg: S3Config{Bucket: "b", Region: "r", PublicBaseURL: "https://x.test", AccessKeyID: "a"}},
			{name: "bad base url", cfg: S3Config{Bucket: "b", Region: "r", PublicBaseURL: "cdn.test/x"}},
			{name: "bad key prefix", cfg: S3Config{Bucket: "b", Region: "r", PublicBaseURL: "https://x.test", KeyPrefix: "a/../b"}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if _, err := NewS3Store(context.Background(), tt.cfg); !IsValidation(err) {
					t.Fatalf("NewS3Store error = %v, want validation error", err)
				}
			})
		}
	})
}

// fakeVersion is one version of a key in the fake bucket, or a delete marker.
type fakeVersion struct {
	id     string
	body   []byte
	marker bool
}

// fakeLockedS3 is an in-memory versioned S3 bucket that honours If-None-Match, delete markers and version reads, and checks object lock, KMS and checksum headers.
type fakeLockedS3 struct {
	mu         sync.Mutex
	objects    map[string][]fakeVersion
	puts       int
	versioning string
	lockMode   string
	headerErrs []string
}

// newFakeLockedS3 returns a fake bucket with versioning and compliance-mode object lock on.
func newFakeLockedS3() *fakeLockedS3 {
	return &fakeLockedS3{objects: map[string][]fakeVersion{}, versioning: "Enabled", lockMode: "COMPLIANCE"}
}

// latest returns the newest version of a key, if it has one that is not a delete marker.
func (f *fakeLockedS3) latest(key string) (fakeVersion, bool) {
	versions := f.objects[key]
	if len(versions) == 0 || versions[len(versions)-1].marker {
		return fakeVersion{}, false
	}
	return versions[len(versions)-1], true
}

// ServeHTTP answers the bucket configuration reads, version listings, object writes, deletes and reads the anchor store makes.
func (f *fakeLockedS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/anchors/")
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && query.Has("versioning"):
		fmt.Fprintf(w, `<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>`, f.versioning)
	case r.Method == http.MethodGet && query.Has("object-lock"):
		fmt.Fprintf(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>%s</Mode><Years>10</Years></DefaultRetention></Rule></ObjectLockConfiguration>`, f.lockMode)
	case r.Method == http.MethodGet && query.Has("versions"):
		f.listVersions(w, query.Get("prefix"))
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		f.checkPutHeaders(r, body)
		if _, ok := f.latest(key); ok && r.Header.Get("If-None-Match") == "*" {
			w.WriteHeader(http.StatusPreconditionFailed)
			fmt.Fprint(w, `<Error><Code>PreconditionFailed</Code><Message>exists</Message></Error>`)
			return
		}
		f.puts++
		id := fmt.Sprintf("v%d", f.puts)
		f.objects[key] = append(f.objects[key], fakeVersion{id: id, body: body})
		w.Header().Set("x-amz-version-id", id)
	case r.Method == http.MethodDelete:
		f.objects[key] = append(f.objects[key], fakeVersion{id: fmt.Sprintf("d%d", len(f.objects[key])), marker: true})
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet:
		found, ok := f.latest(key)
		if id := query.Get("versionId"); id != "" {
			ok = false
			for _, v := range f.objects[key] {
				if v.id == id && !v.marker {
					found, ok = v, true
				}
			}
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`)
			return
		}
		w.Header().Set("x-amz-version-id", found.id)
		_, _ = w.Write(found.body)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// listVersions writes every version and delete marker under prefix, newest first per key, as S3 does.
func (f *fakeLockedS3) listVersions(w http.ResponseWriter, prefix string) {
	fmt.Fprint(w, `<ListVersionsResult><Name>anchors</Name><IsTruncated>false</IsTruncated>`)
	for key, versions := range f.objects {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		for i := len(versions) - 1; i >= 0; i-- {
			tag := "Version"
			if versions[i].marker {
				tag = "DeleteMarker"
			}
			fmt.Fprintf(w, `<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%t</IsLatest></%s>`, tag, key, versions[i].id, i == len(versions)-1, tag)
		}
	}
	fmt.Fprint(w, `</ListVersionsResult>`)
}

// checkPutHeaders records any write that is missing the lock, encryption or checksum headers.
func (f *fakeLockedS3) checkPutHeaders(r *http.Request, body []byte) {
	sum := md5.Sum(body)
	want := map[string]string{
		"x-amz-object-lock-mode":                      "COMPLIANCE",
		"x-amz-server-side-encryption":                "aws:kms",
		"x-amz-server-side-encryption-aws-kms-key-id": "kms-key",
		"Content-Md5":                                 base64.StdEncoding.EncodeToString(sum[:]),
		"If-None-Match":                               "*",
	}
	for h, v := range want {
		if r.Header.Get(h) != v {
			f.headerErrs = append(f.headerErrs, fmt.Sprintf("%s=%q want %q", h, r.Header.Get(h), v))
		}
	}
	until, err := time.Parse(time.RFC3339, r.Header.Get("x-amz-object-lock-retain-until-date"))
	if err != nil || until.Before(time.Now().AddDate(9, 11, 0)) {
		f.headerErrs = append(f.headerErrs, "retain-until date missing or under 10 years")
	}
}

// newTestAnchor returns an anchor store pointed at the fake bucket.
func newTestAnchor(t *testing.T, srv *httptest.Server) *S3Anchor {
	t.Helper()
	a, err := NewS3Anchor(context.Background(), AnchorConfig{
		Bucket: "anchors", Region: "us-east-1", Endpoint: srv.URL, AccessKeyID: "k", SecretAccessKey: "s",
		KeyPrefix: "ledger", KMSKeyID: "kms-key", RetentionYears: 10, UsePathStyle: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestS3AnchorWritesOnce checks locked writes, same-digest replays across replicas, mismatch refusal and bucket checks.
func TestS3AnchorWritesOnce(t *testing.T) {
	fake := newFakeLockedS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	ctx := context.Background()
	digest := sha256.Sum256([]byte("checkpoint"))

	if err := newTestAnchor(t, srv).Verify(ctx); err != nil {
		t.Fatalf("verify: %v", err)
	}
	refs := make([]string, 5)
	var wg sync.WaitGroup
	for i := range refs {
		wg.Go(func() {
			ref, err := newTestAnchor(t, srv).Put(ctx, "ledger-checkpoint/00000000000000000010", digest[:])
			if err != nil {
				t.Errorf("replica %d: %v", i, err)
			}
			refs[i] = ref
		})
	}
	wg.Wait()
	for _, r := range refs {
		if r != "s3://anchors/ledger/ledger-checkpoint/00000000000000000010?versionId=v1" {
			t.Fatalf("ref = %q", r)
		}
	}
	if fake.puts != 1 {
		t.Fatalf("puts = %d, want 1", fake.puts)
	}
	if len(fake.headerErrs) > 0 {
		t.Fatalf("bad write headers: %v", fake.headerErrs)
	}
	a := newTestAnchor(t, srv)
	got, err := a.Get(ctx, "ledger-checkpoint/00000000000000000010")
	if err != nil || !bytes.Equal(got, digest[:]) {
		t.Fatalf("get = %x, %v", got, err)
	}
	other := sha256.Sum256([]byte("tampered"))
	if _, err := a.Put(ctx, "ledger-checkpoint/00000000000000000010", other[:]); !errors.Is(err, ErrAnchorMismatch) {
		t.Fatalf("different digest: %v", err)
	}
	if _, err := a.Get(ctx, "ledger-checkpoint/missing"); !errors.Is(err, ErrAnchorNotFound) {
		t.Fatalf("missing: %v", err)
	}
	fake.mu.Lock()
	fake.lockMode = "GOVERNANCE"
	fake.mu.Unlock()
	if err := a.Verify(ctx); !errors.Is(err, ErrBucketNotLocked) {
		t.Fatalf("governance mode accepted: %v", err)
	}
	fake.mu.Lock()
	fake.lockMode, fake.versioning = "COMPLIANCE", "Suspended"
	fake.mu.Unlock()
	if err := a.Verify(ctx); !errors.Is(err, ErrBucketNotLocked) {
		t.Fatalf("suspended versioning accepted: %v", err)
	}
	if _, err := NewS3Anchor(ctx, AnchorConfig{Bucket: "b", Region: "r", RetentionYears: 10}); !IsValidation(err) {
		t.Fatalf("missing kms key accepted: %v", err)
	}
}

// TestS3AnchorSurvivesDeleteMarker deletes an anchored key, writes a different digest under it and proves the first digest still wins.
func TestS3AnchorSurvivesDeleteMarker(t *testing.T) {
	fake := newFakeLockedS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	ctx := context.Background()
	a := newTestAnchor(t, srv)
	first := sha256.Sum256([]byte("checkpoint"))
	forged := sha256.Sum256([]byte("forged"))
	key := "ledger-checkpoint/00000000000000000020"
	ref, err := a.Put(ctx, key, first[:])
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	fake.mu.Lock()
	full := "ledger/" + key
	fake.objects[full] = append(fake.objects[full], fakeVersion{id: "d1", marker: true})
	fake.mu.Unlock()

	if _, err := a.Put(ctx, key, forged[:]); !errors.Is(err, ErrAnchorMismatch) {
		t.Fatalf("forged digest after a delete marker: %v", err)
	}
	got, err := a.Get(ctx, key)
	if err != nil || !bytes.Equal(got, first[:]) {
		t.Fatalf("get after a delete marker = %x, %v", got, err)
	}
	again, err := a.Put(ctx, key, first[:])
	if err != nil || again != ref {
		t.Fatalf("replay = %q, %v; want %q", again, err, ref)
	}
}

// TestPrivateStore checks that private files are written encrypted under the prefix, read back, deleted, and that bad keys and settings are refused, for the S3 store and its in-memory stand-in.
func TestPrivateStore(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("AWS_CONFIG_FILE", missing)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", missing)
	fake := &fakeS3{objects: map[string][]byte{}, types: map[string]string{}, encrypted: map[string]string{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	s3Store, err := NewS3PrivateStore(context.Background(), PrivateConfig{
		Bucket: "media-bucket", Region: "us-east-1", Endpoint: srv.URL, AccessKeyID: "test", SecretAccessKey: "test",
		KeyPrefix: "/checks/", UsePathStyle: true,
	})
	if err != nil {
		t.Fatalf("NewS3PrivateStore: %v", err)
	}
	stores := map[string]PrivateStore{"s3": s3Store, "memory": NewMemoryPrivateStore()}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := store.Get(ctx, "org-1/a.pdf"); !errors.Is(err, ErrFileNotFound) {
				t.Fatalf("Get before Put error = %v, want ErrFileNotFound", err)
			}
			if err := store.Put(ctx, "org-1/a.pdf", []byte("%PDF-1.7 one"), "application/pdf"); err != nil {
				t.Fatalf("Put: %v", err)
			}
			if err := store.Put(ctx, "org-1/a.pdf", []byte("%PDF-1.7 two"), "application/pdf"); err != nil {
				t.Fatalf("Put again: %v", err)
			}
			got, err := store.Get(ctx, "org-1/a.pdf")
			if err != nil || string(got) != "%PDF-1.7 two" {
				t.Fatalf("Get = %q, %v; want the second write", got, err)
			}
			for _, bad := range []string{"", "/etc/passwd", "../a.pdf", "org-1//a.pdf", `org-1\a.pdf`} {
				if err := store.Put(ctx, bad, []byte("x"), "application/pdf"); !IsValidation(err) {
					t.Fatalf("Put(%q) error = %v, want validation error", bad, err)
				}
			}
			if err := store.Delete(ctx, "org-1/a.pdf"); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if err := store.Delete(ctx, "org-1/a.pdf"); err != nil {
				t.Fatalf("Delete again: %v", err)
			}
			if _, err := store.Get(ctx, "org-1/a.pdf"); !errors.Is(err, ErrFileNotFound) {
				t.Fatalf("Get after Delete error = %v, want ErrFileNotFound", err)
			}
		})
	}
	if err := s3Store.Put(context.Background(), "org-2/b.png", []byte("png"), "image/png"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if fake.encrypted["checks/org-2/b.png"] != "AES256" || fake.types["checks/org-2/b.png"] != "image/png" {
		t.Fatalf("stored under the prefix with encryption %q and type %q, want AES256 and image/png", fake.encrypted["checks/org-2/b.png"], fake.types["checks/org-2/b.png"])
	}
	for name, cfg := range map[string]PrivateConfig{
		"no bucket":        {Region: "r"},
		"no region":        {Bucket: "b"},
		"half credentials": {Bucket: "b", Region: "r", AccessKeyID: "a"},
		"bad key prefix":   {Bucket: "b", Region: "r", KeyPrefix: "a/../b"},
	} {
		if _, err := NewS3PrivateStore(context.Background(), cfg); !IsValidation(err) {
			t.Fatalf("NewS3PrivateStore with %s error = %v, want validation error", name, err)
		}
	}
}
