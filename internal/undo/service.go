// Package undo reverts a range of WAL history by writing compensating
// operations. History stays append-only: an undo produces new entries (or
// new physical writes on a live branch) rather than deleting anything, so
// undos are themselves audited and can be undone.
//
// For every document touched in [fromLSN, toLSN], the state to restore is
// the pre-image of the *oldest* in-range entry for that document — the
// document as it stood just before the range began. A missing pre-image
// requires proof of insertion or recoverable earlier history. Later writes
// outside the selected range are conflicts and are preserved.
package undo

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	branchwal "github.com/argon-lab/argon/v2/internal/branch/wal"
	"github.com/argon-lab/argon/v2/internal/materializer"
	"github.com/argon-lab/argon/v2/internal/mongoexpr"
	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Service plans and applies range/actor undos.
type Service struct {
	wal      *wal.Service
	branches *branchwal.BranchService
	client   *mongo.Client
	mat      *materializer.Service
}

// NewService creates an undo service. The client reaches physical branch
// databases for live-branch application.
func NewService(walService *wal.Service, branches *branchwal.BranchService, client *mongo.Client, mats ...*materializer.Service) *Service {
	mat := materializer.NewService(walService, branches)
	if len(mats) > 0 {
		mat = mats[0]
	}
	return &Service{wal: walService, branches: branches, client: client, mat: mat}
}

// undoActor labels an undo's own writes.
const undoActor = "undo"

// Compensation is one document's planned restoration.
type Compensation struct {
	Collection string `json:"collection"`
	DocumentID string `json:"document_id"`
	// ID is the document's real BSON _id (recovered from the images), used
	// to address the document in a physical database.
	ID interface{} `json:"id"`
	// Restore is the document to put back; nil means the document did not
	// exist before the range (the compensation is a delete).
	Restore bson.M `json:"restore"`
	Before  bson.M `json:"before"`
}

// MarshalJSON writes an embedded document in _id as an object.
func (c Compensation) MarshalJSON() ([]byte, error) {
	type plain Compensation
	c.ID = wal.PlainJSON(c.ID)
	c.Restore = wal.PlainDocument(c.Restore)
	c.Before = wal.PlainDocument(c.Before)
	return json.Marshal(plain(c))
}

// Conflict marks a document changed after the selected range, or by another
// actor after filtered writes. Restoring it would discard an unselected change.
type Conflict struct {
	Collection string `json:"collection"`
	DocumentID string `json:"document_id"`
	OtherActor string `json:"other_actor"`
	AtLSN      int64  `json:"at_lsn"`
}

// Plan describes what an undo would do.
type Plan struct {
	BranchID      string         `json:"branch_id"`
	FromLSN       int64          `json:"from_lsn"`
	ToLSN         int64          `json:"to_lsn"`
	Actor         string         `json:"actor"` // empty: all actors
	HeadLSN       int64          `json:"head_lsn"`
	Compensations []Compensation `json:"compensations"`
	Conflicts     []Conflict     `json:"conflicts"`
	// Unrecoverable documents were touched in-range but their oldest entry
	// carries no pre-image (degraded capture); they cannot be restored.
	Unrecoverable []string `json:"unrecoverable"`

	// unrecoverableDocs keeps the collection and stored key of each
	// Unrecoverable entry apart, in the same order, so text output can show
	// the document ID readably. Collection names may contain '/'.
	unrecoverableDocs []docKey

	// mergePlan is the merge plan this undo reverts, if it was built for one.
	mergePlan string
}

// UnrecoverableDocuments returns the collection and stored document key of
// each Unrecoverable entry, in the same order.
func (p *Plan) UnrecoverableDocuments() [][2]string {
	docs := make([][2]string, len(p.unrecoverableDocs))
	for i, key := range p.unrecoverableDocs {
		docs[i] = [2]string{key.collection, key.id}
	}
	return docs
}

// BuildPlan computes the compensations for undoing [fromLSN, toLSN] on a
// branch, optionally restricted to one actor's writes.
func (s *Service) BuildPlan(branch *wal.Branch, fromLSN, toLSN int64, actor string) (*Plan, error) {
	selected := func(entry *wal.Entry) bool { return actor == "" || entry.Actor == actor }
	plan, _, err := s.buildPlan(branch, fromLSN, toLSN, actor, selected)
	return plan, err
}

// BuildMergePlan computes the compensations that undo one applied merge:
// the entries its plan wrote, from fromLSN (the plan's MergeFromLSN) to the
// branch head. Into a branch that is not checked out, the merge appended them
// itself (transaction "merge:<plan>"). Into a checked-out branch, capture
// recorded them with the plan in metadata merge_plan. Later writes to the
// same documents are reported as conflicts. The plan is refused while fewer
// than changes entries are recorded, so a merge is never partly undone.
func (s *Service) BuildMergePlan(branch *wal.Branch, planID string, fromLSN int64, changes int) (*Plan, error) {
	if planID == "" || fromLSN <= 0 {
		return nil, fmt.Errorf("merge plan %q has no recorded merge position; it was applied by a release that did not record one, so undo it by LSN range", planID)
	}
	if changes == 0 {
		// The merge changed nothing, so there is nothing to revert.
		return &Plan{BranchID: branch.ID, FromLSN: min(fromLSN, branch.HeadLSN), ToLSN: branch.HeadLSN, Actor: "merge plan " + planID, HeadLSN: branch.HeadLSN}, nil
	}
	// A restore reset that discarded the merge's position leaves nothing of
	// it on the branch's timeline, whether or not anything was written since.
	for _, r := range branch.EffectiveDiscardedRanges() {
		if fromLSN >= r.From && fromLSN <= r.To {
			return nil, fmt.Errorf("merge plan %s was discarded by a restore reset of branch %s; nothing of it remains to undo", planID, branch.Name)
		}
	}
	if fromLSN > branch.HeadLSN && branch.IsLive() {
		return nil, fmt.Errorf("capture has recorded 0 of the merge's %d changes on branch %s; let capture catch up (or start it) and try again", changes, branch.Name)
	}
	selected := func(entry *wal.Entry) bool {
		if entry.TxnID == "merge:"+planID {
			return true
		}
		plan, _ := entry.Metadata["merge_plan"].(string)
		return plan == planID
	}
	plan, found, err := s.buildPlan(branch, fromLSN, 0, "merge plan "+planID, selected)
	if err != nil {
		return nil, err
	}
	plan.mergePlan = planID
	if found < changes {
		if !branch.IsLive() {
			return nil, fmt.Errorf("branch %s holds %d of the merge's %d changes; the rest are no longer in its history", branch.Name, found, changes)
		}
		return nil, fmt.Errorf("capture has recorded %d of the merge's %d changes on branch %s; let capture catch up (or start it) and try again", found, changes, branch.Name)
	}
	return plan, nil
}

// buildPlan undoes the selected entries in [fromLSN, toLSN] and reports how
// many selected data entries it found. label names the selection in the plan.
func (s *Service) buildPlan(branch *wal.Branch, fromLSN, toLSN int64, label string, selected func(*wal.Entry) bool) (*Plan, int, error) {
	if toLSN == 0 {
		toLSN = branch.HeadLSN
	}
	if fromLSN <= 0 || fromLSN > toLSN {
		return nil, 0, fmt.Errorf("invalid undo range [%d, %d]", fromLSN, toLSN)
	}
	if toLSN > branch.HeadLSN {
		return nil, 0, fmt.Errorf("undo range end %d is beyond branch head %d", toLSN, branch.HeadLSN)
	}
	if fromLSN <= branch.BaseLSN {
		return nil, 0, fmt.Errorf("undo range start %d is at or below the branch fork point %d: undo operates on the branch's own history", fromLSN, branch.BaseLSN)
	}

	// An undo restores each document to its state just before the range,
	// which it learns from the oldest in-range entry. If GC has deleted
	// entries inside the range, the oldest survivor is not the oldest
	// write, and the plan would restore the wrong state.
	floors, err := s.wal.ReclaimFloors(branch.ID)
	if err != nil {
		return nil, 0, err
	}
	for collection, floor := range floors {
		if floor >= fromLSN {
			return nil, 0, fmt.Errorf("%w: undo from LSN %d reaches entries of collection %q at or below LSN %d that were deleted; start above LSN %d",
				wal.ErrHistoryReclaimed, fromLSN, collection, floor, floor)
		}
	}

	entries, err := s.wal.GetBranchEntries(branch.ID, "", fromLSN, branch.HeadLSN)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to load range: %w", err)
	}

	plan := &Plan{BranchID: branch.ID, FromLSN: fromLSN, ToLSN: toLSN, Actor: label, HeadLSN: branch.HeadLSN}
	found := 0

	oldest := make(map[docKey]*wal.Entry)
	conflicted := make(map[docKey]bool)

	for _, entry := range entries {
		if !entry.IsData() || branch.IsDiscardedForRead(entry.LSN, branch.HeadLSN) {
			continue
		}
		id := entry.DocumentID
		image := entry.PostImage
		if len(image) == 0 {
			image = entry.PreImage
		}
		if len(image) > 0 {
			docID, err := wal.DocumentIDFromImage(image)
			if err != nil {
				return nil, 0, err
			}
			id = wal.DocumentIDString(docID)
		}
		key := docKey{entry.Collection, id}

		if entry.LSN > toLSN || !selected(entry) {
			// A write not selected for undo must survive, including later
			// writes by the same actor when the selected range ends earlier.
			if _, ours := oldest[key]; ours && !conflicted[key] {
				conflicted[key] = true
				plan.Conflicts = append(plan.Conflicts, Conflict{
					Collection: entry.Collection,
					DocumentID: key.id,
					OtherActor: entry.Actor,
					AtLSN:      entry.LSN,
				})
			}
			continue
		}
		found++
		if _, seen := oldest[key]; !seen {
			oldest[key] = entry
		}
	}

	for key, entry := range oldest {
		if conflicted[key] {
			continue
		}
		switch {
		case len(entry.PreImage) > 0:
			var pre bson.M
			if err := wal.UnmarshalDocument(entry.PreImage, &pre); err != nil {
				return nil, 0, fmt.Errorf("failed to decode pre-image for %s/%s: %w", key.collection, key.id, err)
			}
			id, err := wal.DocumentIDFromImage(entry.PreImage)
			if err != nil {
				return nil, 0, err
			}
			pre["_id"] = id
			plan.Compensations = append(plan.Compensations, Compensation{
				Collection: key.collection,
				DocumentID: key.id,
				ID:         id,
				Restore:    pre,
			})
		case entry.Operation == wal.OpPut && safeCreation(entry):
			// Older metadata writers did not always include pre-images. Recover
			// the preceding state instead of guessing that every put is an insert.
			priorBranch := *branch
			priorBranch.HeadLSN = entry.LSN - 1
			prior, err := s.mat.MaterializeDocument(&priorBranch, key.collection, key.id)
			if err != nil {
				plan.Unrecoverable = append(plan.Unrecoverable, fmt.Sprintf("%s/%s", key.collection, key.id))
				plan.unrecoverableDocs = append(plan.unrecoverableDocs, key)
				continue
			}
			var post bson.M
			if err := wal.UnmarshalDocument(entry.PostImage, &post); err != nil {
				return nil, 0, fmt.Errorf("failed to decode post-image for %s/%s: %w", key.collection, key.id, err)
			}
			id, err := wal.DocumentIDFromImage(entry.PostImage)
			if err != nil {
				return nil, 0, err
			}
			plan.Compensations = append(plan.Compensations, Compensation{
				Collection: key.collection,
				DocumentID: key.id,
				ID:         id,
				Restore:    prior,
			})
		default:
			// A delete without a pre-image cannot be restored.
			plan.Unrecoverable = append(plan.Unrecoverable,
				fmt.Sprintf("%s/%s", key.collection, key.id))
			plan.unrecoverableDocs = append(plan.unrecoverableDocs, key)
		}
	}
	for i := range plan.Compensations {
		c := &plan.Compensations[i]
		current, err := s.mat.MaterializeDocument(branch, c.Collection, c.DocumentID)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to load current state for undo: %w", err)
		}
		c.Before = current
	}

	// Deterministic order for application and display.
	sort.Slice(plan.Compensations, func(i, j int) bool {
		a, b := plan.Compensations[i], plan.Compensations[j]
		if a.Collection != b.Collection {
			return a.Collection < b.Collection
		}
		return a.DocumentID < b.DocumentID
	})
	sort.Slice(plan.unrecoverableDocs, func(i, j int) bool {
		a, b := plan.unrecoverableDocs[i], plan.unrecoverableDocs[j]
		return fmt.Sprintf("%s/%s", a.collection, a.id) < fmt.Sprintf("%s/%s", b.collection, b.id)
	})
	sort.Strings(plan.Unrecoverable)
	return plan, found, nil
}

type docKey struct{ collection, id string }

// A missing pre-image is only evidence of insertion on a writer path that
// knows the prior state. Legacy ingested puts may have been degraded updates.
func safeCreation(entry *wal.Entry) bool {
	if op, ok := entry.Metadata["capture_operation"].(string); ok {
		return op == "insert"
	}
	if existed, ok := entry.Metadata["previous_exists"].(bool); ok {
		return !existed
	}
	return entry.Actor != "ingest"
}

// Apply executes a plan. On a live branch the compensations are written to
// the physical database (the ingester records them as new history); on a
// metadata-only branch they append directly to the WAL. Returns how many
// documents were restored and how many deleted.
func (s *Service) Apply(ctx context.Context, branch *wal.Branch, plan *Plan) (restored, deleted int, err error) {
	if branch.ID != plan.BranchID {
		return 0, 0, fmt.Errorf("plan belongs to branch %s, not %s", plan.BranchID, branch.ID)
	}
	if branch.IsFollower() {
		return 0, 0, branch.RefuseFollowerWrite("undo")
	}
	if branch.HeadLSN != plan.HeadLSN {
		return 0, 0, fmt.Errorf("undo plan is stale; branch head changed")
	}
	if branch.IsLive() {
		return s.applyPhysical(ctx, branch, plan)
	}
	return s.applyWAL(ctx, branch, plan)
}

func (s *Service) applyPhysical(ctx context.Context, branch *wal.Branch, plan *Plan) (restored, deleted int, err error) {
	own, err := branch.OwnDatabase()
	if err != nil {
		return 0, 0, err
	}
	physical := s.client.Database(own)
	markers := physical.Collection(wal.MergeMarkerCollection)
	marker := bson.M{"_id": "undo:" + primitive.NewObjectID().Hex(), "actor": undoActor}
	if plan.mergePlan != "" {
		marker[wal.UndoneMergePlanKey] = plan.mergePlan
	}
	_, err = s.wal.WithTransaction(ctx, func(sc mongo.SessionContext) (interface{}, error) {
		restored, deleted = 0, 0
		if err := s.branches.FenceBranch(sc, branch); err != nil {
			return nil, err
		}
		if len(plan.Compensations) == 0 {
			return nil, nil
		}
		// As for a merge, the marker comes first, so capture reads it before
		// the changes of the same transaction, and goes last.
		if _, err := markers.InsertOne(sc, marker); err != nil {
			return nil, fmt.Errorf("failed to mark the undo for capture: %w", err)
		}
		for _, c := range plan.Compensations {
			coll := physical.Collection(c.Collection)
			var current bson.M
			raw, err := coll.FindOne(sc, bson.M{"_id": c.ID}).Raw()
			if err == nil {
				if err := wal.UnmarshalDocument(raw, &current); err != nil {
					return nil, err
				}
			} else if err != mongo.ErrNoDocuments {
				return nil, err
			}
			equal, err := mongoexpr.CanonicalEqual(current, c.Before)
			if err != nil {
				return nil, err
			}
			if !equal {
				return nil, fmt.Errorf("undo plan is stale: %s/%s changed before capture caught up", c.Collection, c.DocumentID)
			}
			if c.Restore == nil {
				if _, err := coll.DeleteOne(sc, bson.M{"_id": c.ID}); err != nil {
					return nil, fmt.Errorf("failed to delete %s/%s: %w", c.Collection, c.DocumentID, err)
				}
				deleted++
				continue
			}
			if _, err := coll.ReplaceOne(sc,
				bson.M{"_id": c.ID},
				c.Restore,
				options.Replace().SetUpsert(true),
			); err != nil {
				return nil, fmt.Errorf("failed to restore %s/%s: %w", c.Collection, c.DocumentID, err)
			}
			restored++
		}
		if _, err := markers.DeleteOne(sc, bson.M{"_id": marker["_id"]}); err != nil {
			return nil, fmt.Errorf("failed to remove the undo marker: %w", err)
		}
		return nil, nil
	})
	if err != nil {
		return 0, 0, err
	}
	return restored, deleted, err
}

func (s *Service) applyWAL(ctx context.Context, branch *wal.Branch, plan *Plan) (restored, deleted int, err error) {
	entries := make([]*wal.Entry, 0, len(plan.Compensations))
	for _, c := range plan.Compensations {
		entry := &wal.Entry{
			ProjectID:  branch.ProjectID,
			BranchID:   branch.ID,
			Collection: c.Collection,
			DocumentID: c.DocumentID,
			Actor:      undoActor,
			Metadata:   map[string]interface{}{"previous_exists": c.Before != nil},
		}
		if plan.mergePlan != "" {
			entry.Metadata[wal.UndoneMergePlanKey] = plan.mergePlan
		}
		if c.Before != nil {
			pre, err := bson.Marshal(c.Before)
			if err != nil {
				return 0, 0, err
			}
			entry.PreImage = pre
		}
		if c.Restore == nil {
			entry.Operation = wal.OpDelete
			deleted++
		} else {
			entry.Operation = wal.OpPut
			post, err := bson.Marshal(c.Restore)
			if err != nil {
				return 0, 0, fmt.Errorf("failed to encode restoration for %s/%s: %w", c.Collection, c.DocumentID, err)
			}
			entry.PostImage = post
			restored++
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return 0, 0, nil
	}
	_, err = s.wal.WithTransaction(ctx, func(sc mongo.SessionContext) (interface{}, error) {
		if err := s.branches.FenceBranch(sc, branch); err != nil {
			return nil, err
		}
		lsns, err := s.wal.AppendBatchContext(sc, entries)
		if err != nil {
			return nil, err
		}
		return nil, s.branches.CompareAndSetHead(sc, branch.ID, plan.HeadLSN, lsns[len(lsns)-1])
	})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to append compensations: %w", err)
	}
	return restored, deleted, nil
}
