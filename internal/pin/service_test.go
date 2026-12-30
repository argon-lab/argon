package pin

import (
	"errors"
	"testing"
)

func TestCreateRejectsEmptyName(t *testing.T) {
	s := &Service{}
	for _, name := range []string{"", "  ", "\t"} {
		if _, err := s.Create("project", "branch", name, 0, ""); !errors.Is(err, ErrPinNameEmpty) {
			t.Errorf("Create(%q) err = %v, want ErrPinNameEmpty", name, err)
		}
	}
}

func TestCreateRejectsSlashInName(t *testing.T) {
	s := &Service{}
	for _, name := range []string{"v1/eval", "/", "v1/"} {
		if _, err := s.Create("project", "branch", name, 0, ""); !errors.Is(err, ErrPinNameSlash) {
			t.Errorf("Create(%q) err = %v, want ErrPinNameSlash", name, err)
		}
	}
}

func TestCreateRejectsDotSegments(t *testing.T) {
	s := &Service{}
	for _, name := range []string{".", ".."} {
		if _, err := s.Create("project", "branch", name, 0, ""); !errors.Is(err, ErrPinNameDot) {
			t.Errorf("Create(%q) err = %v, want ErrPinNameDot", name, err)
		}
	}
}
