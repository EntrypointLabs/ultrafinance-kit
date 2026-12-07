// Lets any email carry files. An Attachment is a name, an optional content type and the file's bytes; a
// Message holds any number of them and every Sender passes them on. Each file is checked before sending:
// a plain file name, real content, a valid content type, and limits on how many and how large in total.

package email

import (
	"errors"
	"fmt"
	"mime"
	"strings"
)

// These cap how many files one email may carry, their total size and the length of a file name.
const (
	maxAttachments        = 10
	maxAttachmentBytes    = 25 << 20
	maxAttachmentNameSize = 255
)

// Attachment is one file sent with an email; ContentType may be left empty to be worked out from the file name.
type Attachment struct {
	Filename    string
	ContentType string
	Content     []byte
}

// validate checks the file has a plain one-line name with no folders, some content and a well-formed content type.
func (a Attachment) validate() error {
	name := a.Filename
	if name == "" || name != strings.TrimSpace(name) || len(name) > maxAttachmentNameSize || strings.ContainsAny(name, "/\\\r\n\x00") {
		return errors.New("attachment file name must be a plain name without folders")
	}
	if len(a.Content) == 0 {
		return fmt.Errorf("attachment %s is empty", name)
	}
	if _, _, err := mime.ParseMediaType(a.ContentType); a.ContentType != "" && err != nil {
		return fmt.Errorf("attachment %s has a malformed content type", name)
	}
	return nil
}

// validateAttachments checks every file, that no two share a name, and that their number and total size are within the limits.
func validateAttachments(files []Attachment) []error {
	var errs []error
	if len(files) > maxAttachments {
		errs = append(errs, fmt.Errorf("more than %d attachments", maxAttachments))
	}
	total, seen := 0, map[string]bool{}
	for _, file := range files {
		if err := file.validate(); err != nil {
			errs = append(errs, err)
		}
		if seen[file.Filename] {
			errs = append(errs, fmt.Errorf("attachment %s is listed twice", file.Filename))
		}
		seen[file.Filename] = true
		total += len(file.Content)
	}
	if total > maxAttachmentBytes {
		errs = append(errs, fmt.Errorf("attachments are larger than %d MB in total", maxAttachmentBytes>>20))
	}
	return errs
}
