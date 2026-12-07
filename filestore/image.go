package filestore

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"net/http"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// These are the supported image file types and the default JPEG quality.
const (
	ContentTypePNG  = "image/png"
	ContentTypeJPEG = "image/jpeg"
	ContentTypeGIF  = "image/gif"
	ContentTypeWebP = "image/webp"

	DefaultJPEGQuality = 85
)

// imageFormats lists each supported image type with its decoder name and file extension.
var imageFormats = map[string]struct {
	decoderName string
	extension   string
}{
	ContentTypePNG:  {decoderName: "png", extension: ".png"},
	ContentTypeJPEG: {decoderName: "jpeg", extension: ".jpg"},
	ContentTypeGIF:  {decoderName: "gif", extension: ".gif"},
	ContentTypeWebP: {decoderName: "webp", extension: ".webp"},
}

// DetectImageContentType works out the image type from the file bytes and rejects unsupported types.
func DetectImageContentType(b []byte) (string, error) {
	ct := http.DetectContentType(b)
	if _, ok := imageFormats[ct]; !ok {
		return "", NewValidationError("content type", "unsupported image type")
	}
	return ct, nil
}

// ExtensionForContentType returns the file extension to use for a supported image type.
func ExtensionForContentType(ct string) (string, error) {
	f, ok := imageFormats[ct]
	if !ok {
		return "", NewValidationError("content type", "unsupported image type")
	}
	return f.extension, nil
}

// ResizeImage shrinks an image to fit within a maximum width and height while keeping its shape.
func ResizeImage(img image.Image, maxW, maxH int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return img
	}
	scale := 1.0
	if maxW > 0 && w > maxW {
		scale = min(scale, float64(maxW)/float64(w))
	}
	if maxH > 0 && h > maxH {
		scale = min(scale, float64(maxH)/float64(h))
	}
	if scale >= 1 {
		return img
	}
	dw := max(1, int(float64(w)*scale+0.5))
	dh := max(1, int(float64(h)*scale+0.5))
	if maxW > 0 {
		dw = min(dw, maxW)
	}
	if maxH > 0 {
		dh = min(dh, maxH)
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Src, nil)
	return dst
}

// EncodeImage saves an image as PNG or JPEG bytes depending on the requested type.
func EncodeImage(img image.Image, contentType string) ([]byte, error) {
	switch contentType {
	case ContentTypePNG:
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, fmt.Errorf("filestore: encode png: %w", err)
		}
		return buf.Bytes(), nil
	case ContentTypeJPEG:
		return EncodeImageJPEG(img, DefaultJPEGQuality)
	default:
		return nil, NewValidationError("content type", "encoding is supported for image/png and image/jpeg only")
	}
}

// EncodeImageJPEG saves an image as JPEG bytes at the given quality from 1 to 100.
func EncodeImageJPEG(img image.Image, quality int) ([]byte, error) {
	if quality < 1 || quality > 100 {
		return nil, NewValidationError("quality", "must be between 1 and 100")
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("filestore: encode jpeg: %w", err)
	}
	return buf.Bytes(), nil
}

// decodeConfig reads the image size from its header and checks it matches the detected type.
func decodeConfig(data []byte, contentType string) (image.Config, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return image.Config{}, NewValidationError("image", "cannot read image header")
	}
	if imageFormats[contentType].decoderName != format {
		return image.Config{}, NewValidationError("image", "content does not match its detected type")
	}
	return cfg, nil
}

// decodeImage turns image bytes into a picture that can be resized or re-saved.
func decodeImage(data []byte) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, NewValidationError("image", "cannot decode image")
	}
	return img, nil
}
