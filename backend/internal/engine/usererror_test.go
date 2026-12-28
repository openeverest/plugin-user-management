package engine

import (
	"errors"
	"fmt"
	"testing"
)

func TestUserErrors(t *testing.T) {
	a := &UserError{Username: "a", Err: ErrInvalid}
	b := &UserError{Username: "b", Err: errors.New("boom")}

	got, ok := UserErrors(errors.Join(a, fmt.Errorf("sync: %w", b)))
	if !ok || len(got) != 2 || !errors.Is(got["a"], ErrInvalid) || got["b"].Error() != "boom" {
		t.Errorf("got %v, %v", got, ok)
	}
	if got, ok := UserErrors(errors.Join(a, errors.New("connection refused"))); ok {
		t.Errorf("an instance error was taken for a user's: %v", got)
	}
}
