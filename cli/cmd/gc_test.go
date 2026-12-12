package cmd

import "testing"

func TestGCSummaryLine(t *testing.T) {
	tests := []struct {
		name           string
		dryRun         bool
		hasCutoffs     bool
		entriesRemoved int64
		want           string
	}{
		{
			name:       "a dry run with no cutoffs says there is nothing to reclaim",
			dryRun:     true,
			hasCutoffs: false,
			want:       "Nothing to reclaim.\n",
		},
		{
			name:           "a real run with no cutoffs says the same",
			hasCutoffs:     false,
			entriesRemoved: 0,
			want:           "Nothing to reclaim.\n",
		},
		{
			name:       "a dry run with cutoffs keeps the old line",
			dryRun:     true,
			hasCutoffs: true,
			want:       "Would remove entries below the cutoffs above (dry run).\n",
		},
		{
			name:           "a real run with cutoffs reports the count",
			hasCutoffs:     true,
			entriesRemoved: 42,
			want:           "Removed 42 entries.\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gcSummaryLine(tt.dryRun, tt.hasCutoffs, tt.entriesRemoved); got != tt.want {
				t.Fatalf("gcSummaryLine(%v, %v, %d) = %q, want %q", tt.dryRun, tt.hasCutoffs, tt.entriesRemoved, got, tt.want)
			}
		})
	}
}
