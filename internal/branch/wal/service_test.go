package wal

import (
	"errors"
	"testing"
	"time"

	"github.com/argon-lab/argon/v2/internal/wal"
)

func TestCreateBranchRejectsBlankName(t *testing.T) {
	s := &BranchService{}
	for _, name := range []string{"", "  ", "\t"} {
		if _, err := s.CreateBranch("project", name, ""); !errors.Is(err, ErrBranchNameEmpty) {
			t.Errorf("CreateBranch(%q) err = %v, want ErrBranchNameEmpty", name, err)
		}
	}
}

func TestCreateBranchRejectsSlashInName(t *testing.T) {
	s := &BranchService{}
	for _, name := range []string{"x y/z#1?", "feature/a", "/", "a/"} {
		if _, err := s.CreateBranch("project", name, ""); !errors.Is(err, ErrBranchNameSlash) {
			t.Errorf("CreateBranch(%q) err = %v, want ErrBranchNameSlash", name, err)
		}
		if _, err := s.CreateCredentialSandbox("project", name, "", time.Now().Add(time.Hour)); !errors.Is(err, ErrBranchNameSlash) {
			t.Errorf("CreateCredentialSandbox(%q) err = %v, want ErrBranchNameSlash", name, err)
		}
		// Pins and LSN restores create their branch through CreateBranchWithData.
		if err := s.CreateBranchWithData(&wal.Branch{ProjectID: "project", Name: name}); !errors.Is(err, ErrBranchNameSlash) {
			t.Errorf("CreateBranchWithData(%q) err = %v, want ErrBranchNameSlash", name, err)
		}
	}
}
