package walcli

import (
	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MaxHistoryLimit is the most entries one history page returns.
const MaxHistoryLimit = 500

// HistoryQuery selects a branch's history entries. Zero LSNs and empty
// strings mean "no filter".
type HistoryQuery struct {
	BranchID   string
	FromLSN    int64
	ToLSN      int64
	Actor      string
	Collection string
	// Limit is the page size; a value below 1 or above MaxHistoryLimit
	// becomes MaxHistoryLimit.
	Limit int64
	// Ascending orders oldest first; the default is newest first.
	Ascending bool
}

// ListHistory returns one page of a branch's WAL entries and whether more
// follow. It backs both GET .../entries and the MCP argon_history tool, so
// the two return the same rows.
func (s *Services) ListHistory(q HistoryQuery) (entries []*wal.Entry, hasMore bool, err error) {
	filter := bson.M{"branch_id": q.BranchID}
	lsnRange := bson.M{}
	if q.FromLSN > 0 {
		lsnRange["$gte"] = q.FromLSN
	}
	if q.ToLSN > 0 {
		lsnRange["$lte"] = q.ToLSN
	}
	if len(lsnRange) > 0 {
		filter["lsn"] = lsnRange
	}
	if q.Actor != "" {
		filter["actor"] = q.Actor
	}
	if q.Collection != "" {
		filter["collection"] = q.Collection
	}

	limit := q.Limit
	if limit < 1 || limit > MaxHistoryLimit {
		limit = MaxHistoryLimit
	}
	order := -1 // newest first: the timeline reads backwards
	if q.Ascending {
		order = 1
	}

	// One extra row answers "is there another page" without a count.
	opts := options.Find().
		SetSort(bson.D{{Key: "lsn", Value: order}}).
		SetLimit(limit + 1)
	entries, err = s.WAL.GetEntries(filter, opts)
	if err != nil {
		return nil, false, err
	}
	if int64(len(entries)) > limit {
		hasMore = true
		entries = entries[:limit]
	}
	return entries, hasMore, nil
}
