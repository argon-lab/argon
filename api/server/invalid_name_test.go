package server

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/argon-lab/argon/v2/pkg/walcli"
)

func TestInvalidNameIsABadRequest(t *testing.T) {
	for _, err := range []error{
		walcli.ErrBranchNameEmpty,
		walcli.ErrBranchNameSlash,
		walcli.ErrBranchNameDot,
		walcli.ErrProjectNameEmpty,
		walcli.ErrProjectNameSlash,
		walcli.ErrProjectNameDot,
		walcli.ErrPinNameEmpty,
		walcli.ErrPinNameSlash,
		walcli.ErrPinNameDot,
		fmt.Errorf("create sandbox: %w", walcli.ErrBranchNameSlash),
	} {
		if !isInvalidName(err) {
			t.Errorf("isInvalidName(%v) = false, want true", err)
		}
		if got := sandboxCreateStatus(err); got != http.StatusBadRequest {
			t.Errorf("sandboxCreateStatus(%v) = %d, want %d", err, got, http.StatusBadRequest)
		}
	}
	for _, err := range []error{walcli.ErrBranchExists, errors.New("boom")} {
		if isInvalidName(err) {
			t.Errorf("isInvalidName(%v) = true, want false", err)
		}
	}
}
