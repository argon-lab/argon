package wal

import (
	"errors"
	"testing"

	"github.com/argon-lab/argon/v2/internal/wal"
)

func TestCreateProjectRejectsBlankName(t *testing.T) {
	s := &ProjectService{}
	for _, name := range []string{"", "  ", "\t"} {
		if _, err := s.CreateProject(name); !errors.Is(err, wal.ErrProjectNameEmpty) {
			t.Errorf("CreateProject(%q) err = %v, want ErrProjectNameEmpty", name, err)
		}
	}
}
