package session

import "errors"

var (
	ErrSessionNotFound      = errors.New("SESSION_NOT_FOUND")
	ErrSessionBusy          = errors.New("SESSION_BUSY")
	ErrPermissionNotFound   = errors.New("PERMISSION_REQUEST_NOT_FOUND")
	ErrResourceExhausted    = errors.New("RESOURCE_EXHAUSTED")
	ErrInvalidArgument      = errors.New("INVALID_ARGUMENT")
)
