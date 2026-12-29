package engine

import (
	"errors"
	"fmt"
)

// UserError is why SyncUsers couldn't apply one user. An engine that returns
// only UserErrors has applied every other user.
type UserError struct {
	Username string
	Err      error
}

func (e *UserError) Error() string { return fmt.Sprintf("user %q: %v", e.Username, e.Err) }
func (e *UserError) Unwrap() error { return e.Err }

// UserErrors returns the errors of a SyncUsers error by username, or false
// when any of it isn't about a single user and so concerns all of them.
func UserErrors(err error) (map[string]error, bool) {
	byUser := map[string]error{}
	if !collectUserErrors(err, byUser) {
		return nil, false
	}
	return byUser, true
}

func collectUserErrors(err error, byUser map[string]error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !collectUserErrors(e, byUser) {
				return false
			}
		}
		return true
	}
	var userErr *UserError
	if !errors.As(err, &userErr) {
		return false
	}
	if _, found := byUser[userErr.Username]; !found {
		byUser[userErr.Username] = userErr.Err
	}
	return true
}
