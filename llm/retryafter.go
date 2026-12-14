package llm

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type providerWaitError struct {
	err  error
	wait time.Duration
}

func (e providerWaitError) Error() string { return e.err.Error() }

func (e providerWaitError) Unwrap() error { return e.err }

func (e providerWaitError) ProviderWait() time.Duration { return e.wait }

// WithProviderWait прикладывает ожидание из Retry-After или retry_after к ошибке адаптера.
func WithProviderWait(err error, header string, body []byte) error {
	if err == nil {
		return nil
	}
	wait, ok := parseRetryAfter(header, time.Now())
	if !ok {
		wait, ok = parseRetryAfterBody(body)
	}
	if !ok {
		return err
	}
	return providerWaitError{err: err, wait: wait}
}

func providerWait(err error) (time.Duration, bool) {
	var reported interface{ ProviderWait() time.Duration }
	if !errors.As(err, &reported) {
		return 0, false
	}
	wait := reported.ProviderWait()
	if wait <= 0 {
		return 0, false
	}
	return wait, true
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		wait := time.Duration(seconds * float64(time.Second))
		return wait, wait > 0
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	wait := at.Sub(now)
	return wait, wait > 0
}

func parseRetryAfterBody(body []byte) (time.Duration, bool) {
	if len(body) == 0 {
		return 0, false
	}
	var payload struct {
		RetryAfter json.RawMessage `json:"retry_after"`
		Error      struct {
			RetryAfter json.RawMessage `json:"retry_after"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0, false
	}
	for _, raw := range []json.RawMessage{payload.RetryAfter, payload.Error.RetryAfter} {
		if wait, ok := parseRetryAfterValue(raw); ok {
			return wait, true
		}
	}
	return 0, false
}

func parseRetryAfterValue(raw json.RawMessage) (time.Duration, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var seconds float64
	if err := json.Unmarshal(raw, &seconds); err == nil {
		wait := time.Duration(seconds * float64(time.Second))
		return wait, wait > 0
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, false
	}
	if wait, err := time.ParseDuration(strings.TrimSpace(text)); err == nil {
		return wait, wait > 0
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		return 0, false
	}
	wait := time.Duration(seconds * float64(time.Second))
	return wait, wait > 0
}
