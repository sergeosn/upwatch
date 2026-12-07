package domain

import "errors"

// Sentinel errors returned by repositories; callers match them with errors.Is (SPEC §5.2).
var (
	// ErrNotFound means the requested entity does not exist.
	ErrNotFound = errors.New("not found")
	// ErrAlreadyExists means an entity with the same unique key already exists.
	ErrAlreadyExists = errors.New("already exists")
	// ErrLimitReached means a configured limit (such as MAX_SITES) has been reached.
	ErrLimitReached = errors.New("limit reached")
)
