package http

import (
	"errors"
	"net/url"
	"strings"
)

// Redact masks secret in text, both as given and as encoded in a query string.
func Redact(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.NewReplacer(url.QueryEscape(secret), "***", secret, "***").Replace(text)
}

// RedactError masks secret in err's message. The result matches the same errors.Is
// targets as err but does not unwrap, since the wrapped errors still hold the secret.
func RedactError(err error, secret string) error {
	if err == nil {
		return nil
	}
	return &redactedError{message: Redact(err.Error(), secret), err: err}
}

type redactedError struct {
	message string
	err     error
}

func (e *redactedError) Error() string { return e.message }

func (e *redactedError) Is(target error) bool { return errors.Is(e.err, target) }
