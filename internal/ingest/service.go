// Package ingest feeds a checked-out branch's WAL from its physical
// database's change stream. Applications write to the database with any
// MongoDB driver; the ingester converts each change event into a physical
// WAL entry (put with post-image / delete with pre-image), so branching,
// time travel, diff and undo keep working on directly-written data.
//
// Each batch commits its WAL entries, branch head and resume token in one
// MongoDB transaction, so a crash cannot checkpoint writes that were not stored.
package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	branchwal "github.com/argon-lab/argon/v2/internal/branch/wal"
	"github.com/argon-lab/argon/v2/internal/checkout"
	"github.com/argon-lab/argon/v2/internal/dberr"
	"github.com/argon-lab/argon/v2/internal/indexspec"
	"github.com/argon-lab/argon/v2/internal/source"
	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// maxBatch bounds how many change events are appended in one WAL batch.
const maxBatch = 200

// Service turns change streams into WAL entries.
type Service struct {
	client   *mongo.Client
	wal      *wal.Service
	branches *branchwal.BranchService
	state    *mongo.Collection // wal_ingest_state: resume tokens per branch

	// Collections observed with pre/post images enabled, per run.
	seenMu       sync.Mutex
	seen         map[string]bool
	mu           sync.Mutex
	runs         map[string]*running
	statuses     map[string]Status
	autoSnapshot interface{ MaybeSnapshot(*wal.Branch) }
	indexes      *indexspec.Store
}

// SetIndexStore makes capture and following record index builds and drops,
// so later checkouts of the branch and of its descendants build them too.
func (s *Service) SetIndexStore(store *indexspec.Store) { s.indexes = store }

// refreshIndexes records the source's current index definitions after a
// resync, which may have missed index changes made during a gap. Collections
// the branch no longer holds keep no definitions. A source user without
// listIndexes leaves the recorded definitions as they were.
func (s *Service) refreshIndexes(ctx context.Context, branch *wal.Branch, src *mongo.Database, onSource, held []string) error {
	if s.indexes == nil {
		return nil
	}
	present := make(map[string]bool, len(onSource))
	for _, name := range onSource {
		present[name] = true
		specs, err := indexspec.FromCollection(ctx, src.Collection(name))
		if dberr.Unauthorized(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.indexes.Set(ctx, branch.ID, name, specs); err != nil {
			return err
		}
	}
	for _, name := range held {
		if !present[name] {
			if err := s.indexes.Set(ctx, branch.ID, name, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// recordIndexEvent applies a createIndexes or dropIndexes change event to the
// branch's recorded index definitions. Replaying the event after a restart
// gives the same result.
func (s *Service) recordIndexEvent(ctx context.Context, branch *wal.Branch, event *changeEvent) error {
	if s.indexes == nil {
		return nil
	}
	values, err := event.OperationDescription.Lookup("indexes").Array().Values()
	if err != nil {
		return nil // Not the shape MongoDB documents; nothing to record.
	}
	specs := make([]bson.Raw, 0, len(values))
	names := make([]string, 0, len(values))
	for _, v := range values {
		if doc, ok := v.DocumentOK(); ok {
			specs = append(specs, doc)
			names = append(names, indexspec.Name(doc))
		}
	}
	if event.OperationType == "dropIndexes" {
		err = s.indexes.Dropped(ctx, branch, event.NS.Collection, names, s.branches.GetBranchByID)
	} else {
		err = s.indexes.Created(ctx, branch, event.NS.Collection, specs, s.branches.GetBranchByID)
	}
	if err != nil {
		return fmt.Errorf("failed to record %s on %s: %w", event.OperationType, event.NS.Collection, err)
	}
	return nil
}

// NewService creates an ingester over the deployment holding both the
// Argon metadata and the physical branch databases.
func NewService(client *mongo.Client, metaDB *mongo.Database, walService *wal.Service, branches *branchwal.BranchService) *Service {
	return &Service{
		client:   client,
		wal:      walService,
		branches: branches,
		state:    metaDB.Collection("wal_ingest_state"),
		seen:     make(map[string]bool),
		runs:     make(map[string]*running),
		statuses: make(map[string]Status),
	}
}

// RunOption configures a Run invocation.
type RunOption func(*runConfig)

type runConfig struct {
	ready chan<- struct{}
	actor string
	// stream replaces capture of a physical database (following a source).
	stream func(ctx context.Context, run *running) error
	// redact cleans error text before it is stored in a status report.
	redact func(string) string
	lease  *sourceLease
	resync bool
}

// WithActor labels all native writes captured on this branch/run. MongoDB
// change streams do not identify individual application actors.
func WithActor(actor string) RunOption { return func(c *runConfig) { c.actor = actor } }

func (s *Service) SetAutoSnapshotter(a interface{ MaybeSnapshot(*wal.Branch) }) { s.autoSnapshot = a }

// WithReady signals on the channel once the change stream is open — i.e.
// and its position is durably checkpointed. Checkout also persists a start
// timestamp so a first watcher can recover writes made before it opened.
func WithReady(ch chan<- struct{}) RunOption {
	return func(c *runConfig) { c.ready = ch }
}

// Run watches the branch's physical database until the context is
// canceled, converting every data change into WAL entries and advancing
// the branch head. It resumes from the persisted token when one exists, so
// restarts don't lose events.
func (s *Service) runStream(ctx context.Context, branchID string, cfg runConfig, run *running) error {
	branch, err := s.branches.GetBranchByIDContext(ctx, branchID)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return &ConfigurationError{fmt.Sprintf("branch %s not found", branchID)}
		}
		return fmt.Errorf("branch %s not found: %w", branchID, err)
	}
	if !branch.IsLive() {
		return &ConfigurationError{fmt.Sprintf("branch %s is not checked out; run checkout first", branch.Name)}
	}

	// Capture enables images on, and writes markers into, the database it
	// watches. That may only ever be the branch's own.
	own, err := branch.OwnDatabase()
	if err != nil {
		return &ConfigurationError{err.Error()}
	}
	physical := s.client.Database(own)

	csOpts := options.ChangeStream().
		SetBatchSize(maxBatch).
		SetFullDocument(options.WhenAvailable).
		SetFullDocumentBeforeChange(options.WhenAvailable).
		SetShowExpandedEvents(true).
		SetMaxAwaitTime(500 * time.Millisecond)

	if token, start, actor, err := s.loadResumeState(ctx, branchID); err != nil {
		return err
	} else {
		if token != nil {
			csOpts.SetResumeAfter(token)
		} else if start != nil {
			csOpts.SetStartAtOperationTime(start)
		}
		if cfg.actor == "" {
			cfg.actor = actor
		}
	}
	if cfg.actor == "" {
		cfg.actor = "ingest"
	}
	actorResult, err := s.state.UpdateOne(ctx,
		bson.M{"_id": branchID, "$or": bson.A{bson.M{"actor": cfg.actor}, bson.M{"actor": bson.M{"$exists": false}}}},
		bson.M{"$set": bson.M{"actor": cfg.actor}})
	if err != nil {
		return err
	}
	if actorResult.MatchedCount != 1 {
		return &ConfigurationError{"capture actor differs from this branch's persisted label; use its existing actor or create a new sandbox for a new run"}
	}
	collections, err := physical.ListCollectionSpecifications(ctx, bson.M{})
	if err != nil {
		return err
	}
	for _, collection := range collections {
		if collection.Name == barrierCollection || collection.Name == wal.MergeMarkerCollection {
			continue
		}
		// Views hold no documents, and change streams do not report system.*
		// collections such as system.views, which lists the views.
		if collection.Type == "view" || source.SkipCollection(collection.Name) {
			continue
		}
		if collection.Type == "timeseries" {
			return timeSeriesError(collection.Name)
		}
		if err := s.ensurePrePostImages(ctx, physical, collection.Name); err != nil {
			return imageSetupError(err)
		}
	}

	stream, err := physical.Watch(ctx, mongo.Pipeline{}, csOpts)
	if err != nil {
		return fmt.Errorf("failed to open change stream on %s: %w", branch.PhysicalDB, err)
	}
	defer func() { _ = stream.Close(context.Background()) }()

	// Checkpoint the stream position immediately. Without a persisted
	// token a later restart would open the stream at "now" and silently
	// skip whatever landed while unsupervised; with this checkpoint the
	// capture gap closes at stream open instead of at the first event.
	if err := s.flush(branch, nil, stream.ResumeToken()); err != nil {
		return err
	}
	if err := s.report(branchID, "running", cfg.actor, "", nil); err != nil {
		return err
	}
	run.readyOnce.Do(func() {
		close(run.ready)
		if cfg.ready != nil {
			close(cfg.ready)
		}
	})

	batch := make([]*wal.Entry, 0, maxBatch)
	step := &timeStep{}
	lastSafeToken := append(bson.Raw(nil), stream.ResumeToken()...)
	var transactionStartToken bson.Raw
	transactionBarrier := ""
	// merging is the merge or undo whose marker opened the transaction being
	// read; its writes are attributed to it instead of the capture actor.
	// open stays set from the marker's insert to its delete, the
	// transaction's last write: until then no resume point past the marker is
	// saved, even when a cursor batch ends between it and the changes.
	var merging struct {
		txn, actor, plan, undone string
		open                     bool
	}
	flushCanceled := func() error {
		complete, token := completePrefix(batch, lastSafeToken, transactionStartToken)
		return s.flush(branch, complete, token)
	}
	for {
		if ctx.Err() != nil {
			return flushCanceled()
		}

		if stream.TryNext(ctx) {
			var marker changeEvent
			if err := bson.Unmarshal(stream.Current, &marker); err != nil {
				return err
			}
			if marker.NS.Collection == wal.MergeMarkerCollection {
				// A merge or undo on this checked-out branch marks its transaction
				// first. The marker is not data. The safe resume point stays
				// before it, so a restart inside the transaction reads the
				// marker again.
				switch {
				case marker.OperationType == "insert" && marker.txnID() != "":
					actor, _ := marker.FullDocument.Lookup("actor").StringValueOK()
					plan, _ := marker.FullDocument.Lookup("plan_id").StringValueOK()
					undone, _ := marker.FullDocument.Lookup(wal.UndoneMergePlanKey).StringValueOK()
					if actor != "" {
						merging.txn, merging.actor, merging.plan, merging.undone, merging.open = marker.txnID(), actor, plan, undone, true
					}
				case marker.txnID() == merging.txn:
					merging.open = false
				}
				continue
			}
			if marker.NS.Collection == barrierCollection {
				var acknowledgements []string
				internal, _ := marker.FullDocument.Lookup("internal").BooleanOK()
				if marker.OperationType == "insert" && !internal {
					acknowledgements = []string{fmt.Sprint(marker.DocumentKey.ID)}
				}
				if err := s.flush(branch, batch, stream.ResumeToken(), acknowledgements...); err != nil {
					return err
				}
				batch = batch[:0]
				transactionBarrier = ""
				lastSafeToken = append(lastSafeToken[:0], stream.ResumeToken()...)
				if marker.OperationType == "insert" {
					if internal {
						_, _ = physical.Collection(barrierCollection).DeleteOne(ctx, bson.M{"_id": marker.DocumentKey.ID})
					} else {
						s.ackBarrier(run, fmt.Sprint(marker.DocumentKey.ID))
					}
				}
				continue
			}
			entry, err := s.convertEvent(ctx, physical, branch, stream.Current, step)
			if err != nil {
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					// The current event is not converted or checkpointed. Keep
					// its safe predecessor so a restart can replay it intact.
					return flushCanceled()
				}
				complete, token := batch, lastSafeToken
				if len(batch) > 0 && marker.txnID() != "" && marker.txnID() == batch[len(batch)-1].TxnID {
					complete, token = completePrefix(batch, lastSafeToken, transactionStartToken)
				}
				if flushErr := s.flush(branch, complete, token); flushErr != nil {
					return flushErr
				}
				return err
			}
			if entry != nil {
				entry.Actor = cfg.actor
				if entry.TxnID != "" && entry.TxnID == merging.txn {
					entry.Actor = merging.actor
					if entry.Metadata == nil {
						entry.Metadata = map[string]interface{}{}
					}
					if merging.plan != "" {
						entry.Metadata["merge_plan"] = merging.plan
					}
					if merging.undone != "" {
						entry.Metadata[wal.UndoneMergePlanKey] = merging.undone
					}
				}
				// Never publish a head inside a multi-document transaction. Once
				// the size target is reached, finish the group before flushing.
				if len(batch) >= maxBatch && batch[len(batch)-1].TxnID != "" && batch[len(batch)-1].TxnID != entry.TxnID {
					if err := s.flush(branch, batch, lastSafeToken); err != nil {
						return err
					}
					batch = batch[:0]
				}
				if len(batch) == 0 || batch[len(batch)-1].TxnID != entry.TxnID {
					transactionStartToken = append(transactionStartToken[:0], lastSafeToken...)
					transactionBarrier = ""
				}
				batch = append(batch, entry)
			}
			// An event that records nothing (such as the create of a
			// collection the merge brings) does not move the resume point
			// past an open merge marker: a restart must read the marker again.
			if entry != nil || !merging.open {
				lastSafeToken = append(lastSafeToken[:0], stream.ResumeToken()...)
			}
			if len(batch) < maxBatch || (len(batch) > 0 && batch[len(batch)-1].TxnID != "") {
				continue
			}
		}

		if err := stream.Err(); err != nil {
			if ctx.Err() != nil {
				return flushCanceled()
			}
			return fmt.Errorf("change stream error: %w", err)
		}

		// An empty server batch is not a transaction-end signal. A later
		// database marker proves the complete committed group precedes it,
		// including groups spanning cursor batches. Resume tokens stay opaque.
		if (len(batch) > 0 && batch[len(batch)-1].TxnID != "") || merging.open {
			if transactionBarrier == "" {
				transactionBarrier = primitive.NewObjectID().Hex()
				if _, err := physical.Collection(barrierCollection).InsertOne(ctx, bson.M{"_id": transactionBarrier, "internal": true}); err != nil {
					if ctx.Err() != nil {
						return flushCanceled()
					}
					return err
				}
			}
			continue
		}
		// Stream drained (or batch full): flush and persist the token.
		if len(batch) > 0 || len(stream.ResumeToken()) > 0 {
			if err := s.flush(branch, batch, stream.ResumeToken()); err != nil {
				return err
			}
			batch = batch[:0]
			lastSafeToken = append(lastSafeToken[:0], stream.ResumeToken()...)
		}
	}
}

// Without a following event/barrier, cancellation cannot prove the trailing
// transaction is complete. Replay that entire group after the saved boundary.
func completePrefix(batch []*wal.Entry, last, beforeTransaction bson.Raw) ([]*wal.Entry, bson.Raw) {
	if len(batch) == 0 || batch[len(batch)-1].TxnID == "" {
		return batch, last
	}
	txn := batch[len(batch)-1].TxnID
	end := len(batch)
	for end > 0 && batch[end-1].TxnID == txn {
		end--
	}
	return batch[:end], beforeTransaction
}

// changeEvent is the subset of change-stream event fields the ingester
// consumes.
type changeEvent struct {
	WallTime      time.Time           `bson:"wallTime"`
	ClusterTime   primitive.Timestamp `bson:"clusterTime"`
	OperationType string              `bson:"operationType"`
	NS            struct {
		Collection string `bson:"coll"`
	} `bson:"ns"`
	DocumentKey struct {
		ID interface{} `bson:"_id"`
	} `bson:"documentKey"`
	FullDocument             bson.Raw `bson:"fullDocument"`
	FullDocumentBeforeChange bson.Raw `bson:"fullDocumentBeforeChange"`
	// Present on expanded events such as create.
	OperationDescription bson.Raw `bson:"operationDescription"`
	// Present on events that belong to a multi-document transaction.
	LSID      bson.Raw `bson:"lsid"`
	TxnNumber int64    `bson:"txnNumber"`
}

// txnID derives a stable identifier for the transaction an event belongs
// to, or "" for non-transactional writes.
func (e *changeEvent) txnID() string {
	if len(e.LSID) == 0 {
		return ""
	}
	sum := sha256.Sum256(e.LSID)
	return fmt.Sprintf("%s-%d", hex.EncodeToString(sum[:8]), e.TxnNumber)
}

// convertEvent maps one change event to a WAL entry (nil for events that
// carry no document state). Images MongoDB did not attach are read back from
// its snapshot history; see images.go.
func (s *Service) convertEvent(ctx context.Context, physical *mongo.Database, branch *wal.Branch, raw bson.Raw, step *timeStep) (*wal.Entry, error) {
	var event changeEvent
	if err := wal.UnmarshalDocument(raw, &event); err != nil {
		return nil, fmt.Errorf("failed to decode change event: %w", err)
	}

	switch event.OperationType {
	case "insert", "update", "replace", "delete":
		deleted := event.OperationType == "delete"
		if !deleted {
			// Enable images first: every later write to this collection then
			// carries its own, which keeps the recovery below to the few
			// writes that raced ahead.
			if err := s.ensurePrePostImages(ctx, physical, event.NS.Collection); err != nil {
				return nil, imageSetupError(err)
			}
		}
		key := documentKey(event.NS.Collection, raw)
		earlier, changedEarlier := step.earlier(event.ClusterTime, key)
		if changedEarlier && earlier.readBack {
			return nil, &CaptureError{Message: fmt.Sprintf("%s on %s follows an update of the same document at the same cluster time, made before exact images were enabled; the state between the two cannot be read back; history is incomplete; enable changeStreamPreAndPostImages before writing", event.OperationType, event.NS.Collection)}
		}
		needPost := !deleted && len(event.FullDocument) == 0
		needPre := event.OperationType != "insert" && len(event.FullDocumentBeforeChange) == 0
		if needPre && changedEarlier {
			// Not the document's first change at this cluster time, so the
			// state before the time step is not its pre-image. The previous
			// change's post-image is, and that event carried it.
			event.FullDocumentBeforeChange = earlier.post
			needPre = false
		}
		metadata := map[string]interface{}{"capture_operation": event.OperationType, "capture_wall_time": event.WallTime}
		if needPost || needPre {
			images, err := recoverImages(ctx, physical, raw, &event, needPost, needPre)
			if err != nil && !errors.Is(err, errSnapshotGone) {
				return nil, err
			}
			if needPost {
				if err != nil {
					return nil, &CaptureError{Message: fmt.Sprintf("exact post-image unavailable for %s on %s; history is incomplete; %v. Keep capture running while writing, or enable changeStreamPreAndPostImages before writing", event.OperationType, event.NS.Collection, err)}
				}
				event.FullDocument = images.post
			}
			if needPre && len(images.pre) > 0 {
				event.FullDocumentBeforeChange = images.pre
			}
			if len(images.post) > 0 || len(images.pre) > 0 {
				metadata["capture_images"] = "snapshot"
			}
		}
		// MongoDB 7.0 and 8.x can attach a post-image that names a moved field
		// twice. Outside a transaction the event is the document's only change
		// at its cluster time, so the stored document can be read back in its
		// place. Otherwise the attached image is kept, as it always was, and
		// marked: decoding it still yields the right values because the newer
		// occurrence comes last.
		if event.OperationType == "update" && !needPost && HasDuplicateFields(event.FullDocument) {
			metadata["capture_images"] = "attached_unverified"
			if event.txnID() == "" && !changedEarlier {
				stored, err := recoverImages(ctx, physical, raw, &event, true, false)
				if err != nil && !errors.Is(err, errSnapshotGone) {
					return nil, err
				}
				if err == nil {
					event.FullDocument = stored.post
					metadata["capture_images"] = "snapshot"
				}
			}
		}
		change := stepDoc{readBack: needPost}
		if !deleted && !needPost {
			change.post = event.FullDocument
		}
		step.record(key, change)
		entry := &wal.Entry{
			ProjectID:  branch.ProjectID,
			BranchID:   branch.ID,
			Operation:  wal.OpPut,
			Collection: event.NS.Collection,
			DocumentID: wal.DocumentIDString(event.DocumentKey.ID),
			PostImage:  event.FullDocument,
			PreImage:   event.FullDocumentBeforeChange,
			TxnID:      event.txnID(),
			Actor:      "ingest",
			Metadata:   metadata,
		}
		if deleted {
			entry.Operation = wal.OpDelete
			entry.PostImage = nil
		}
		return entry, nil

	case "drop", "dropDatabase", "rename":
		// A view has no collection UUID; every collection has one. Dropping a
		// view loses no documents.
		if event.OperationType == "drop" && raw.Lookup("collectionUUID").Type == 0 {
			return nil, nil
		}
		// Collection-level DDL carries no document images; representing it
		// would need dedicated WAL operations, which do not exist. Loud,
		// not silent:
		return nil, &CaptureError{Message: fmt.Sprintf("%s on %s is not captured; branch history is incomplete", event.OperationType, event.NS.Collection)}
	case "create":
		// A time-series collection is a view on its system.buckets.*
		// collection, where the measurements are. Any other view only shows
		// documents that are captured in the collection they belong to.
		if on, ok := event.OperationDescription.Lookup("viewOn").StringValueOK(); ok {
			if strings.HasPrefix(on, "system.buckets.") {
				return nil, timeSeriesError(event.NS.Collection)
			}
			return nil, nil
		}
		if err := s.ensurePrePostImages(ctx, physical, event.NS.Collection); err != nil {
			return nil, imageSetupError(err)
		}
		return nil, nil

	case "createIndexes", "dropIndexes":
		return nil, s.recordIndexEvent(ctx, branch, &event)

	case "invalidate":
		return nil, &CaptureError{Message: "change stream invalidated (physical database dropped?)"}

	default:
		return nil, nil
	}
}

// ensurePrePostImages enables exact images on collections the
// application created directly (checkout-created ones already have it).
func (s *Service) ensurePrePostImages(ctx context.Context, physical *mongo.Database, collection string) error {
	key := physical.Name() + "/" + collection
	s.seenMu.Lock()
	if s.seen[key] {
		s.seenMu.Unlock()
		return nil
	}
	s.seenMu.Unlock()
	if err := checkout.EnablePrePostImages(ctx, physical, collection); err != nil {
		return err
	}
	s.seenMu.Lock()
	s.seen[key] = true
	s.seenMu.Unlock()
	return nil
}

func timeSeriesError(collection string) error {
	return &CaptureError{Message: fmt.Sprintf("time-series collection %s is not supported in a branch: change streams do not report its measurements; branch history is incomplete", collection)}
}

func imageSetupError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if mongo.IsNetworkError(err) || mongo.IsTimeout(err) {
		return err
	}
	var command mongo.CommandError
	if errors.As(err, &command) {
		switch command.Name {
		case "BackgroundOperationInProgressForNamespace", "BackgroundOperationInProgressForDatabase", "ConflictingOperationInProgress", "LockBusy", "InterruptedDueToReplStateChange", "NotWritablePrimary", "PrimarySteppedDown", "InterruptedAtShutdown", "ShutdownInProgress":
			return err
		}
	}
	return &CaptureError{Message: err.Error()}
}

// flush atomically appends a batch, advances the head and checkpoints the
// resume token. It
// runs on its own context: durability of already-received events must not
// depend on whether the caller is being canceled at that instant.
func (s *Service) flush(branch *wal.Branch, batch []*wal.Entry, token bson.Raw, acknowledgements ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var head int64
	// This timestamp samples checkpoint submission. It does not include commit
	// retries and is not a live queue-lag measurement or a durability SLA.
	capturedAt := time.Now()
	var eventAt time.Time
	for _, entry := range batch {
		if wall, ok := entry.Metadata["capture_wall_time"].(time.Time); ok && wall.After(eventAt) {
			eventAt = wall
		}
	}
	lagMS := int64(0)
	if !eventAt.IsZero() && capturedAt.After(eventAt) {
		lagMS = capturedAt.Sub(eventAt).Milliseconds()
	}
	_, err := s.wal.WithTransaction(ctx, func(sc mongo.SessionContext) (interface{}, error) {
		if len(batch) > 0 {
			lsns, err := s.wal.AppendBatchContext(sc, batch)
			if err != nil {
				return nil, fmt.Errorf("failed to append ingested entries: %w", err)
			}
			head = lsns[len(lsns)-1]
			if err := s.branches.CompareAndSetHead(sc, branch.ID, branch.HeadLSN, head); err != nil {
				return nil, err
			}
		} else {
			// A second process must not rewind a newer checkpoint with an
			// idle-stream token. Fence every checkpoint against the head read
			// with this stream's starting position, even for an empty batch.
			if err := s.branches.CheckpointHead(sc, branch.ID, branch.HeadLSN); err != nil {
				return nil, err
			}
		}
		if len(token) > 0 {
			fields := bson.M{"resume_token": token, "updated_at": capturedAt, "capture_status.last_captured_at": capturedAt, "capture_status.head_lsn": branch.HeadLSN}
			if len(batch) > 0 {
				fields["capture_status.head_lsn"] = head
			}
			if !eventAt.IsZero() {
				fields["capture_status.last_event_at"] = eventAt
				fields["capture_status.last_event_lag_ms"] = lagMS
			}
			_, err := s.state.UpdateOne(sc, bson.M{"_id": branch.ID},
				bson.M{"$set": fields}, options.Update().SetUpsert(true))
			if err != nil {
				return nil, fmt.Errorf("failed to persist resume token: %w", err)
			}
		}
		for _, marker := range acknowledgements {
			_, err := s.client.Database(branch.PhysicalDB).Collection(barrierCollection).UpdateOne(sc,
				bson.M{"_id": marker}, bson.M{"$set": bson.M{"captured": true}})
			if err != nil {
				return nil, fmt.Errorf("failed to acknowledge capture barrier: %w", err)
			}
		}
		return nil, nil
	})
	if err != nil {
		return err
	}
	if len(token) > 0 {
		s.mu.Lock()
		status := s.statuses[branch.ID]
		status.LastCapturedAt = capturedAt
		status.HeadLSN = branch.HeadLSN
		if len(batch) > 0 {
			status.HeadLSN = head
		}
		if !eventAt.IsZero() {
			status.LastEventAt = eventAt
			status.LastEventLagMS = lagMS
		}
		s.statuses[branch.ID] = status
		s.mu.Unlock()
	}
	if len(batch) > 0 {
		branch.HeadLSN = head
		if s.autoSnapshot != nil {
			for range batch {
				copy := *branch
				s.autoSnapshot.MaybeSnapshot(&copy)
			}
		}
	}
	return nil
}

func (s *Service) loadResumeState(ctx context.Context, branchID string) (bson.Raw, *primitive.Timestamp, string, error) {
	var doc struct {
		ResumeToken bson.Raw             `bson:"resume_token"`
		StartAt     *primitive.Timestamp `bson:"start_at"`
		Actor       string               `bson:"actor"`
	}
	err := s.state.FindOne(ctx, bson.M{"_id": branchID}).Decode(&doc)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, nil, "", nil
		}
		return nil, nil, "", fmt.Errorf("failed to load resume token: %w", err)
	}
	return doc.ResumeToken, doc.StartAt, doc.Actor, nil
}

// PersistedActor returns the branch's capture label if one has been set.
func (s *Service) PersistedActor(ctx context.Context, branchID string) (actor string, found bool, err error) {
	_, _, actor, err = s.loadResumeState(ctx, branchID)
	return actor, actor != "", err
}

// ClearResumeState drops the persisted token (used when a branch is
// re-checked out from scratch, which invalidates the old stream position).
func (s *Service) ClearResumeState(ctx context.Context, branchID string) error {
	_, err := s.state.DeleteOne(ctx, bson.M{"_id": branchID})
	if err == nil {
		s.mu.Lock()
		delete(s.statuses, branchID)
		s.mu.Unlock()
		s.seenMu.Lock()
		prefix := checkout.PhysicalDBName(branchID) + "/"
		for key := range s.seen {
			if strings.HasPrefix(key, prefix) {
				delete(s.seen, key)
			}
		}
		s.seenMu.Unlock()
	}
	return err
}
