package wal

import (
	"errors"
	"testing"
)

func TestCreateBranchRejectsBlankName(t *testing.T) {
	s := &BranchService{}
	for _, name := range []string{"", "  ", "\t"} {
		if _, err := s.CreateBranch("project", name, ""); !errors.Is(err, ErrBranchNameEmpty) {
			t.Errorf("CreateBranch(%q) err = %v, want ErrBranchNameEmpty", name, err)
		}
	}
}
