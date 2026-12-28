package timetravel

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/argon-lab/argon/v2/internal/materializer"
	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/bson"
)

// Service provides time travel capabilities for WAL-based branches. All
// state reconstruction delegates to the materializer, which owns ancestry
// traversal and deterministic replay; this service adds LSN validation and
// timestamp-to-LSN resolution on top.
type Service struct {
	wal          *wal.Service
	materializer *materializer.Service
}

// NewService creates a new time travel service
func NewService(walService *wal.Service, materializerService *materializer.Service) *Service {
	return &Service{
		wal:          walService,
		materializer: materializerService,
	}
}

// MaterializeAtLSN reconstructs the state of a collection at a specific LSN
func (s *Service) MaterializeAtLSN(branch *wal.Branch, collection string, targetLSN int64) (map[string]bson.M, error) {
	if err := s.validateTargetLSN(branch, targetLSN); err != nil {
		return nil, err
	}
	return s.materializer.MaterializeCollectionAtLSN(branch, collection, targetLSN)
}

// CheckPage refuses a skip or limit that no reader of a collection at an LSN
// accepts, so the CLI, REST and MCP have the same bounds and messages.
func (s *Service) CheckPage(skip, limit int64) error {
	if skip < 0 {
		return errors.New("skip must be at least 0")
	}
	if limit < 1 || limit > 500 {
		return errors.New("limit must be between 1 and 500")
	}
	return nil
}

// PageDocuments orders materialized documents by id and returns the page that
// starts at skip and holds at most limit of them, with the total before
// paging. It refuses what CheckPage refuses.
func (s *Service) PageDocuments(docsByID map[string]bson.M, skip, limit int64) (documents []bson.M, total int, err error) {
	if err := s.CheckPage(skip, limit); err != nil {
		return nil, 0, err
	}
	ids := make([]string, 0, len(docsByID))
	for id := range docsByID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if skip > int64(len(ids)) {
		skip = int64(len(ids))
	}
	end := skip + limit
	if end > int64(len(ids)) {
		end = int64(len(ids))
	}
	documents = make([]bson.M, 0, end-skip)
	for _, id := range ids[skip:end] {
		documents = append(documents, docsByID[id])
	}
	return documents, len(ids), nil
}

// MaterializeAtTime reconstructs the state of a collection at a specific timestamp
func (s *Service) MaterializeAtTime(branch *wal.Branch, collection string, timestamp time.Time) (map[string]bson.M, error) {
	targetLSN, err := s.FindLSNAtTime(branch, timestamp)
	if err != nil {
		return nil, fmt.Errorf("failed to find LSN at time: %w", err)
	}
	return s.MaterializeAtLSN(branch, collection, targetLSN)
}

// FindLSNAtTime finds the latest LSN in the branch's history at or before
// the given timestamp.
//
// The answer is historical: it is where the branch stood at that moment,
// even if a later reset discarded that stretch of history. Such an LSN can
// be read and forked (that is how discarded work is recovered), but a reset
// to it is refused — see wal.Branch.ValidateResetTarget. Bounding the search
// by the history high-water mark instead of the head keeps the answer the
// same before and after the first post-reset write.
func (s *Service) FindLSNAtTime(branch *wal.Branch, timestamp time.Time) (int64, error) {
	if timestamp.After(time.Now()) {
		return 0, fmt.Errorf("cannot find LSN for future timestamp %s", timestamp.UTC().Format(time.RFC3339))
	}

	latestLSN, err := s.wal.LatestLSNAtOrBefore(branch.ProjectID, branch.ID, timestamp, branch.HistoryHighWater())
	if err != nil {
		return 0, fmt.Errorf("failed to look up entries by timestamp: %w", err)
	}
	if latestLSN == 0 {
		return 0, fmt.Errorf("no entries found before timestamp %s", timestamp.UTC().Format(time.RFC3339))
	}

	return latestLSN, nil
}

// GetBranchStateAtLSN returns the complete state of all collections at a specific LSN
func (s *Service) GetBranchStateAtLSN(branch *wal.Branch, targetLSN int64) (map[string]map[string]bson.M, error) {
	if err := s.validateTargetLSN(branch, targetLSN); err != nil {
		return nil, err
	}
	return s.materializer.MaterializeBranchAtLSN(branch, targetLSN)
}

// GetDocumentHistoryAtLSN returns the history of a document up to a specific LSN
func (s *Service) GetDocumentHistoryAtLSN(branch *wal.Branch, collection, documentID string, targetLSN int64) ([]*wal.Entry, error) {
	if err := s.validateTargetLSN(branch, targetLSN); err != nil {
		return nil, err
	}
	return s.wal.GetDocumentHistory(branch.ID, collection, documentID, 0, targetLSN)
}

// FindModifiedCollections returns collections that were modified between two LSNs
func (s *Service) FindModifiedCollections(branch *wal.Branch, fromLSN, toLSN int64) ([]string, error) {
	entries, err := s.wal.GetBranchEntries(branch.ID, "", fromLSN, toLSN)
	if err != nil {
		return nil, fmt.Errorf("failed to get WAL entries: %w", err)
	}

	collections := make(map[string]bool)
	for _, entry := range entries {
		if entry.Collection != "" {
			collections[entry.Collection] = true
		}
	}

	result := make([]string, 0, len(collections))
	for col := range collections {
		result = append(result, col)
	}

	return result, nil
}

// GetTimeTravelInfo returns metadata about available time travel range
func (s *Service) GetTimeTravelInfo(branch *wal.Branch) (*TimeTravelInfo, error) {
	// Only data entries are meaningful travel points; control records
	// (branch creation etc.) carry no document state. The summary comes
	// from the index: loading every entry, images included, to count them
	// made opening a branch cost as much as replaying it.
	span, err := s.wal.DataEntrySpan(branch.ID, branch.HeadLSN)
	if err != nil {
		return nil, fmt.Errorf("failed to get WAL entries: %w", err)
	}

	if span.Count == 0 {
		return &TimeTravelInfo{
			BranchID:    branch.ID,
			BranchName:  branch.Name,
			EarliestLSN: branch.BaseLSN,
			LatestLSN:   branch.HeadLSN,
			EntryCount:  0,
		}, nil
	}

	return &TimeTravelInfo{
		BranchID:     branch.ID,
		BranchName:   branch.Name,
		EarliestLSN:  span.EarliestLSN,
		LatestLSN:    span.LatestLSN,
		EarliestTime: span.EarliestTime,
		LatestTime:   span.LatestTime,
		EntryCount:   int(span.Count),
	}, nil
}

func (s *Service) validateTargetLSN(branch *wal.Branch, targetLSN int64) error {
	if targetLSN < 0 {
		return fmt.Errorf("invalid LSN: %d", targetLSN)
	}
	// History above the head, up to the high-water mark, was discarded by
	// a reset but is still there to be read.
	if limit := branch.HistoryHighWater(); targetLSN > limit {
		return fmt.Errorf("target LSN %d is beyond branch HEAD %d", targetLSN, limit)
	}
	return nil
}

// TimeTravelInfo contains metadata about time travel capabilities
type TimeTravelInfo struct {
	BranchID     string
	BranchName   string
	EarliestLSN  int64
	LatestLSN    int64
	EarliestTime time.Time
	LatestTime   time.Time
	EntryCount   int
}
