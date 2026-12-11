package env

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

type Env struct {
	getenv func(string) string
	errs   []error
}

func New(getenv func(string) string) *Env {
	return &Env{getenv: getenv}
}

func (e *Env) Fail(format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf(format, args...))
}

func (e *Env) Err() error {
	return errors.Join(e.errs...)
}

func (e *Env) Required(name string) string {
	value := e.getenv(name)
	if value == "" {
		e.Fail("%s is required", name)
	}
	return value
}

func (e *Env) Default(name, fallback string) string {
	if value := e.getenv(name); value != "" {
		return value
	}
	return fallback
}

func (e *Env) Origin(name string) string {
	raw := e.Required(name)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		e.Fail("%s must be an absolute URL, got %q", name, raw)
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func (e *Env) PositiveInt(name string, fallback int) int {
	raw := e.getenv(name)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		e.Fail("%s must be a positive integer, got %q", name, raw)
		return fallback
	}
	return value
}

func (e *Env) Duration(name string, fallback time.Duration) time.Duration {
	raw := e.getenv(name)
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		e.Fail("%s must be a positive duration like 25s, got %q", name, raw)
		return fallback
	}
	return value
}
