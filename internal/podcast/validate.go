package podcast

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tvaroska/podcaster/internal/cover"
	"github.com/tvaroska/podcaster/internal/episode"
)

const (
	// MinListenerSecretLength is the minimum rune length for custom listener passwords and feed tokens.
	MinListenerSecretLength = 8
	// MaxListenerSecretLength is the maximum rune length for custom listener passwords and feed tokens.
	MaxListenerSecretLength = 256
	// MaxAuthorLength caps podcast author runes to keep Firestore documents well under 1 MiB.
	MaxAuthorLength = 200
	// MaxDescriptionLength caps podcast description runes to keep Firestore documents well under 1 MiB.
	MaxDescriptionLength = 10_000
)

var slugRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// ValidSlug reports whether id is a valid, non-reserved podcast slug.
func ValidSlug(id string) bool {
	if !slugRe.MatchString(id) {
		return false
	}
	if strings.Contains(id, "--") || strings.HasSuffix(id, "-") {
		return false
	}
	_, reserved := reservedIDs[id]
	return !reserved
}

var reservedIDs = map[string]struct{}{
	"v1": {}, "api": {}, "mcp": {}, "healthz": {}, "readyz": {},
	"podcast": {}, "feed": {}, "audio": {}, "cover": {}, "p": {},
	"admin": {}, "static": {}, "default": {},
}

func validateImageURL(raw string) ([]byte, string, error) {
	if !utf8.ValidString(raw) {
		return nil, "", &episode.ValidationError{Field: "image_url", Message: "image_url must be valid UTF-8"}
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, "", nil
	}
	if cover.IsInlineDataURI(s) {
		data, ct, err := cover.DecodeInlineDataURI(s)
		if err != nil {
			return nil, "", &episode.ValidationError{Field: "image_url", Message: err.Error()}
		}
		return data, ct, nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", &episode.ValidationError{Field: "image_url", Message: "image_url must be a valid http:// or https:// URL"}
	}
	return nil, "", nil
}

func validateListenerSecret(field, raw string) error {
	if !utf8.ValidString(raw) {
		return &episode.ValidationError{Field: field, Message: field + " must be valid UTF-8"}
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	n := utf8.RuneCountInString(s)
	if n < MinListenerSecretLength || n > MaxListenerSecretLength {
		return &episode.ValidationError{
			Field:   field,
			Message: fmt.Sprintf("%s must be between %d and %d characters", field, MinListenerSecretLength, MaxListenerSecretLength),
		}
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return &episode.ValidationError{Field: field, Message: field + " must not contain whitespace or control characters"}
		}
	}
	return nil
}

// ValidateRotate checks custom listener secrets and explicit no-op flags in a rotation payload.
func ValidateRotate(opts RotateOptions) error {
	if err := validateListenerSecret("password", opts.Password); err != nil {
		return err
	}
	if err := validateListenerSecret("token", opts.Token); err != nil {
		return err
	}
	if opts.RotateListener != nil && !*opts.RotateListener &&
		!opts.RotateSubmitKey && strings.TrimSpace(opts.Password) == "" && strings.TrimSpace(opts.Token) == "" {
		return &episode.ValidationError{
			Field:   "rotate_listener",
			Message: "at least one credential rotation or update option must be enabled",
		}
	}
	return nil
}

// ValidateCreate checks a create-podcast payload.
func ValidateCreate(in CreateInput) error {
	_, _, err := DecodeAndValidateCreate(in)
	return err
}

// DecodeAndValidateCreate validates in and decodes any inline image_url once.
func DecodeAndValidateCreate(in CreateInput) ([]byte, string, error) {
	id := strings.ToLower(strings.TrimSpace(in.ID))
	title := strings.TrimSpace(in.Title)
	if id == "" {
		return nil, "", &episode.ValidationError{Field: "id", Message: "id is required"}
	}
	if !slugRe.MatchString(id) {
		return nil, "", &episode.ValidationError{Field: "id", Message: "id must be 2–32 chars, start with a letter, and use only lowercase letters, digits, and hyphens"}
	}
	if strings.Contains(id, "--") || strings.HasSuffix(id, "-") {
		return nil, "", &episode.ValidationError{Field: "id", Message: "id must not end with a hyphen or contain consecutive hyphens"}
	}
	if _, ok := reservedIDs[id]; ok {
		return nil, "", &episode.ValidationError{Field: "id", Message: "id is reserved"}
	}
	if title == "" {
		return nil, "", &episode.ValidationError{Field: "title", Message: "title is required"}
	}
	if utf8.RuneCountInString(title) > episode.DefaultMaxTitleLength {
		return nil, "", &episode.ValidationError{Field: "title", Message: fmt.Sprintf("title must be at most %d characters", episode.DefaultMaxTitleLength)}
	}
	if !utf8.ValidString(title) {
		return nil, "", &episode.ValidationError{Field: "title", Message: "title must be valid UTF-8"}
	}
	if !utf8.ValidString(in.Description) {
		return nil, "", &episode.ValidationError{Field: "description", Message: "description must be valid UTF-8"}
	}
	if utf8.RuneCountInString(strings.TrimSpace(in.Description)) > MaxDescriptionLength {
		return nil, "", &episode.ValidationError{Field: "description", Message: fmt.Sprintf("description must be at most %d characters", MaxDescriptionLength)}
	}
	if !utf8.ValidString(in.Author) {
		return nil, "", &episode.ValidationError{Field: "author", Message: "author must be valid UTF-8"}
	}
	if utf8.RuneCountInString(strings.TrimSpace(in.Author)) > MaxAuthorLength {
		return nil, "", &episode.ValidationError{Field: "author", Message: fmt.Sprintf("author must be at most %d characters", MaxAuthorLength)}
	}
	var (
		inlineData []byte
		inlineCT   string
	)
	if in.ImageURL != "" {
		var err error
		inlineData, inlineCT, err = validateImageURL(in.ImageURL)
		if err != nil {
			return nil, "", err
		}
	}
	if err := validateListenerSecret("password", in.Password); err != nil {
		return nil, "", err
	}
	if err := validateListenerSecret("token", in.Token); err != nil {
		return nil, "", err
	}
	return inlineData, inlineCT, nil
}

// ValidateUpdate checks a podcast metadata update payload.
func ValidateUpdate(in UpdateInput) error {
	_, _, err := DecodeAndValidateUpdate(in)
	return err
}

// DecodeAndValidateUpdate validates in and decodes any inline image_url once.
func DecodeAndValidateUpdate(in UpdateInput) ([]byte, string, error) {
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return nil, "", &episode.ValidationError{Field: "title", Message: "title is required"}
		}
		if utf8.RuneCountInString(title) > episode.DefaultMaxTitleLength {
			return nil, "", &episode.ValidationError{Field: "title", Message: fmt.Sprintf("title must be at most %d characters", episode.DefaultMaxTitleLength)}
		}
		if !utf8.ValidString(title) {
			return nil, "", &episode.ValidationError{Field: "title", Message: "title must be valid UTF-8"}
		}
	}
	if in.Description != nil {
		if !utf8.ValidString(*in.Description) {
			return nil, "", &episode.ValidationError{Field: "description", Message: "description must be valid UTF-8"}
		}
		if utf8.RuneCountInString(strings.TrimSpace(*in.Description)) > MaxDescriptionLength {
			return nil, "", &episode.ValidationError{Field: "description", Message: fmt.Sprintf("description must be at most %d characters", MaxDescriptionLength)}
		}
	}
	if in.Author != nil {
		if !utf8.ValidString(*in.Author) {
			return nil, "", &episode.ValidationError{Field: "author", Message: "author must be valid UTF-8"}
		}
		if utf8.RuneCountInString(strings.TrimSpace(*in.Author)) > MaxAuthorLength {
			return nil, "", &episode.ValidationError{Field: "author", Message: fmt.Sprintf("author must be at most %d characters", MaxAuthorLength)}
		}
	}
	var (
		inlineData []byte
		inlineCT   string
	)
	if in.ImageURL != nil {
		var err error
		inlineData, inlineCT, err = validateImageURL(*in.ImageURL)
		if err != nil {
			return nil, "", err
		}
	}
	return inlineData, inlineCT, nil
}
