package wal

import (
	"errors"
	"strings"
	"testing"
)

func TestFormatActiveChildrenError(t *testing.T) {
	t.Run("two children", func(t *testing.T) {
		err := formatActiveChildrenError("sb1", []string{"fromv1", "v1-run-5e21006d"}, 0)
		if !errors.Is(err, ErrBranchHasChildren) {
			t.Fatalf("expected errors.Is(err, ErrBranchHasChildren), got %v", err)
		}
		msg := err.Error()
		for _, want := range []string{
			"cannot delete branch with active children: fromv1, v1-run-5e21006d",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected error %q to contain %q", msg, want)
			}
		}
		if strings.Contains(msg, "more") {
			t.Errorf("unexpected overflow suffix in %q", msg)
		}
	})

	t.Run("capped list with overflow", func(t *testing.T) {
		err := formatActiveChildrenError("parent", []string{"c1", "c2", "c3", "c4", "c5"}, 3)
		if !errors.Is(err, ErrBranchHasChildren) {
			t.Fatalf("expected errors.Is(err, ErrBranchHasChildren), got %v", err)
		}
		msg := err.Error()
		for _, want := range []string{"c1, c2, c3, c4, c5", "and 3 more"} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected error %q to contain %q", msg, want)
			}
		}
	})

	t.Run("empty fallback", func(t *testing.T) {
		err := formatActiveChildrenError("sb1", nil, 0)
		if !errors.Is(err, ErrBranchHasChildren) {
			t.Fatalf("expected ErrBranchHasChildren, got %v", err)
		}
	})
}

func TestCreateBranchRejectsBlankName(t *testing.T) {
	s := &BranchService{}
	for _, name := range []string{"", "  ", "\t"} {
		if _, err := s.CreateBranch("project", name, ""); !errors.Is(err, ErrBranchNameEmpty) {
			t.Errorf("CreateBranch(%q) err = %v, want ErrBranchNameEmpty", name, err)
		}
	}
}
