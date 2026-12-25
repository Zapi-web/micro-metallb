package domain

import "errors"

var (
	ErrNotFound = errors.New("not found")
	ErrNotReady = errors.New("service is not ready")
)
