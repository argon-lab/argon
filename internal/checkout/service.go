// Package checkout materializes branches into real MongoDB databases —
// "mongod as compute". A checked-out branch gets a physical database that
// applications connect to with any unmodified MongoDB driver: queries,
// indexes, aggregation and transactions are executed by mongod itself
// itself. The WAL remains the versioned source of truth; while a branch is
// live, its WAL is fed from the database's change stream (see the ingest
// package), and walwriter refuses it.
package checkout

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	branchwal "github.com/argon-lab/argon/v2/internal/branch/wal"
	"github.com/argon-lab/argon/v2/internal/dberr"
	"github.com/argon-lab/argon/v2/internal/indexspec"
	"github.com/argon-lab/argon/v2/internal/materializer"
	"github.com/argon-lab/argon/v2/internal/wal"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// insertBatchSize bounds bulk-insert batches during materialization.
const insertBatchSize = 1000

// Service checks branches out into physical databases and back.
type Service struct {
	client        *mongo.Client
	ingestState   *mongo.Collection
	branches      *branchwal.BranchService
	materializer  *materializer.Service
	mu            sync.Mutex
	beforeRelease func(context.Context, string) error
	beforeDiscard func(context.Context, string) error
	dropGuard     func(context.Context, string) error
	duringLoad    func(context.Context, string) func(context.Context)
	indexes       *indexspec.Store
}

// SetIndexStore makes checkouts build each collection's recorded secondary
// indexes after loading its documents.
func (s *Service) SetIndexStore(store *indexspec.Store) { s.indexes = store }

// requireOwn is the check behind every drop, made before anything else is
// done on the way to one.
func requireOwn(branch *wal.Branch, name string) error {
	if name != PhysicalDBName(branch.ID) {
		return fmt.Errorf("refusing to drop %q: it is not the database Argon created for branch %s (%s)", name, branch.Name, PhysicalDBName(branch.ID))
	}
	if name == branch.Follows {
		return fmt.Errorf("refusing to drop %q: branch %s follows that database", name, branch.Name)
	}
	return nil
}

// SetDuringLoad installs a function that is called with the parent's ID
// before a branch's documents are copied into its physical database, and whose
// result is called once the copy is done. The copy goes through the oplog of
// the whole deployment, so every change stream that is not being read while it
// runs has that much more to scan when it is next opened. The caller uses this
// to keep the parent's capture position moving alongside the copy: a diff or a
// merge preview of the new branch drains the parent first.
func (s *Service) SetDuringLoad(fn func(ctx context.Context, parentID string) (done func(context.Context))) {
	s.duringLoad = fn
}

// SetDropGuard installs a check that every database drop must pass, after
// the service's own. It is how followed source databases stay out of reach.
func (s *Service) SetDropGuard(fn func(context.Context, string) error) { s.dropGuard = fn }

// dropPhysical is the only place this service drops a database. The name
// must be the one checkout itself derives for this branch, whatever the
// branch record claims: a record that names any other database (a followed
// source, an application database) is refused and nothing is dropped.
func (s *Service) dropPhysical(ctx context.Context, branch *wal.Branch, name string) error {
	if err := requireOwn(branch, name); err != nil {
		return err
	}
	if s.dropGuard != nil {
		if err := s.dropGuard(ctx, name); err != nil {
			return err
		}
	}
	return s.client.Database(name).Drop(ctx)
}

// SetBeforeRelease installs the capture drain used before removing a live database.
func (s *Service) SetBeforeRelease(fn func(context.Context, string) error) { s.beforeRelease = fn }
func (s *Service) SetBeforeDiscard(fn func(context.Context, string) error) { s.beforeDiscard = fn }

// NewService creates a checkout service. The client must be the same
// deployment that holds the Argon metadata: physical branch databases live
// alongside it.
func NewService(client *mongo.Client, metaDB *mongo.Database, branches *branchwal.BranchService, mat *materializer.Service) *Service {
	return &Service{
		client: client,
		// Same collection the ingest package owns; written here only to
		// clear stale stream positions (importing ingest would cycle).
		ingestState:  metaDB.Collection("wal_ingest_state"),
		branches:     branches,
		materializer: mat,
	}
}

// PhysicalDBName is the database a branch materializes into. Branch IDs
// are globally unique, so the project doesn't need to appear; the fixed
// prefix keeps Argon-owned databases recognizable and clear of user names.
func PhysicalDBName(branchID string) string {
	return wal.PhysicalDBName(branchID)
}

// Info describes a completed checkout.
type Info struct {
	BranchID        string
	SandboxUsername string `json:"-"`
	PhysicalDB      string
	LSN             int64
	// AlreadyLive is set when the branch was checked out before, so nothing
	// was built and the counts and notes below are unset.
	AlreadyLive bool
	Collections int
	Documents   int64
	// Indexes counts the secondary indexes built. IndexNotes names those
	// built without their TTL expiry and those that could not be built.
	Indexes    int
	IndexNotes []string
}

// Checkout materializes the branch's state at its current head into its
// physical database and marks the branch live. Re-running on an already
// live branch returns the same database without overwriting direct writes.
func (s *Service) Checkout(ctx context.Context, branchID string) (*Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	branch, err := s.branches.GetBranchByID(branchID)
	if err != nil {
		return nil, fmt.Errorf("branch %s not found: %w", branchID, err)
	}
	if branch.IsFollower() {
		return nil, fmt.Errorf("branch %s follows the external database %q and cannot be checked out: connect to that database to read it, or fork a sandbox to write", branch.Name, branch.Follows)
	}
	if branch.SandboxRevoking {
		return nil, fmt.Errorf("sandbox %q is being discarded", branch.Name)
	}
	// A connection request must never rebuild a database with pending writes.
	if branch.IsLive() {
		// The caller connects and writes to whatever is returned here, so it
		// is the database Argon created for the branch or nothing.
		own, err := branch.OwnDatabase()
		if err != nil {
			return nil, err
		}
		return &Info{BranchID: branch.ID, SandboxUsername: branch.SandboxUsername, PhysicalDB: own, LSN: branch.HeadLSN, AlreadyLive: true}, nil
	}

	collections, err := s.materializer.CollectionsAtLSN(branch, branch.HeadLSN)
	if err != nil {
		return nil, fmt.Errorf("failed to materialize branch: %w", err)
	}
	if s.indexes != nil {
		// A collection that never had a document has no history. Its record in
		// the index store is all there is.
		recorded, err := s.indexes.Collections(ctx, branch, s.branches.GetBranchByID)
		if err != nil {
			return nil, err
		}
		for _, name := range recorded {
			if !slices.Contains(collections, name) {
				collections = append(collections, name)
			}
		}
	}

	dbName := PhysicalDBName(branch.ID)

	// Idempotent refresh: rebuild from the WAL state. The old change-stream
	// position points into the dropped database and must not be resumed.
	if err := s.dropPhysical(ctx, branch, dbName); err != nil {
		return nil, fmt.Errorf("failed to reset physical database: %w", err)
	}
	info, err := s.fill(ctx, branch, dbName, collections)
	if err != nil {
		return nil, s.removeUnfinished(branch, dbName, explainAtlasRestriction(err))
	}
	return info, nil
}

// explainAtlasRestriction says what to do when MongoDB Atlas refuses a
// checkout on a tier limit. Atlas's own message, kept in the error, carries
// the usage; the tier itself cannot be read from the database, so the limits
// are named as those of the free tier.
func explainAtlasRestriction(err error) error {
	if !dberr.AtlasRestriction(err) {
		return err
	}
	return fmt.Errorf("%w. MongoDB Atlas refused the checkout, which on a free or Flex cluster is a tier limit (the free M0 allows 100 databases, 500 collections and 0.5 GB of data in total). Each checkout copies the branch into a new database: free space with argon sandbox discard or by releasing branches you no longer need, or use a dedicated tier (M10 and up)", err)
}

// removeUnfinished drops the database a failed checkout had started to fill,
// so that no database is left that no branch record points at. It runs on a
// context of its own, because the usual reason for the failure is that the
// caller's context was cancelled. A branch that is live after all (another
// process checked it out first) keeps its database.
func (s *Service) removeUnfinished(branch *wal.Branch, dbName string, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if current, err := s.branches.GetBranchByID(branch.ID); err == nil && current.IsLive() {
		return cause
	}
	err := s.dropPhysical(ctx, branch, dbName)
	if err == nil {
		_, err = s.ingestState.DeleteOne(ctx, bson.M{"_id": branch.ID})
	}
	if err != nil {
		return fmt.Errorf("%w; the partly filled database %s could not be removed (%v): drop it by hand while branch %s is not checked out", cause, dbName, err, branch.Name)
	}
	return cause
}

// fill loads a branch's state into its emptied physical database, persists
// the capture boundary and marks the branch live.
func (s *Service) fill(ctx context.Context, branch *wal.Branch, dbName string, collections []string) (*Info, error) {
	physical := s.client.Database(dbName)
	if _, err := s.ingestState.DeleteOne(ctx, bson.M{"_id": branch.ID}); err != nil {
		return nil, fmt.Errorf("failed to clear ingest state: %w", err)
	}

	if s.duringLoad != nil && branch.ParentID != "" {
		if done := s.duringLoad(ctx, branch.ParentID); done != nil {
			defer done(ctx)
		}
	}

	info := &Info{BranchID: branch.ID, SandboxUsername: branch.SandboxUsername, PhysicalDB: dbName, LSN: branch.HeadLSN}
	// Materialize and load one collection at a time. Every collection is
	// read at the same head LSN, so the database is the same consistent
	// state as before; peak memory is the largest collection instead of
	// the whole branch.
	for _, collection := range collections {
		docs, err := s.materializer.EditCollectionAtLSN(branch, collection, branch.HeadLSN)
		if err != nil {
			return nil, fmt.Errorf("failed to materialize collection %s: %w", collection, err)
		}
		count, err := s.loadCollection(ctx, physical, collection, docs)
		if err != nil {
			return nil, fmt.Errorf("collection %s: %w", collection, err)
		}
		info.Collections++
		info.Documents += count
		if err := s.buildIndexes(ctx, branch, physical.Collection(collection), info); err != nil {
			return nil, err
		}
	}
	// Persist a stream boundary before making the URI available. A first watch
	// can now recover writes that arrived between checkout and stream startup.
	// The boundary is read from hello, not ping: Atlas free clusters answer
	// ping with {ok: 1} alone, while hello carries operationTime on every
	// replica set.
	startAt, err := ReadCaptureBoundary(ctx, physical)
	if err != nil {
		return nil, err
	}
	if _, err := s.ingestState.UpdateOne(ctx, bson.M{"_id": branch.ID},
		bson.M{"$set": bson.M{"start_at": startAt}}, options.Update().SetUpsert(true)); err != nil {
		return nil, fmt.Errorf("failed to persist capture boundary: %w", err)
	}

	if err := s.branches.CompareAndSetCheckout(ctx, branch, dbName, branch.HeadLSN); err != nil {
		return nil, fmt.Errorf("failed to mark branch live: %w", err)
	}
	return info, nil
}

// buildIndexes creates the secondary indexes recorded for a collection of the
// branch, after its documents are loaded and before the capture boundary is
// read, so the builds are not captured as changes.
func (s *Service) buildIndexes(ctx context.Context, branch *wal.Branch, coll *mongo.Collection, info *Info) error {
	if s.indexes == nil {
		return nil
	}
	specs, _, err := s.indexes.Resolve(ctx, branch, coll.Name(), s.branches.GetBranchByID)
	if err != nil {
		return err
	}
	built, notes, err := indexspec.Build(ctx, coll, specs)
	if err != nil {
		return fmt.Errorf("collection %s: %w", coll.Name(), err)
	}
	info.Indexes += built
	info.IndexNotes = append(info.IndexNotes, notes...)
	return nil
}

// ErrNoCaptureBoundary means a hello reply carried no operationTime, so no
// change-stream start position can be taken from it.
var ErrNoCaptureBoundary = errors.New("hello returned no operationTime")

// ReadCaptureBoundary runs hello against db and returns the point from which
// writes to db are captured. Checkout stores it before handing out a URI, and
// doctor runs the same call so that both agree on what a deployment must
// provide.
func ReadCaptureBoundary(ctx context.Context, db *mongo.Database) (primitive.Timestamp, error) {
	var reply bson.Raw
	if err := db.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&reply); err != nil {
		return primitive.Timestamp{}, fmt.Errorf("failed to establish capture boundary: %w", err)
	}
	return boundaryFromReply(reply)
}

func boundaryFromReply(reply bson.Raw) (primitive.Timestamp, error) {
	startAt, ok := captureBoundary(reply)
	if !ok {
		return primitive.Timestamp{}, fmt.Errorf("MongoDB replica set with change streams is required (%w)", ErrNoCaptureBoundary)
	}
	return startAt, nil
}

// captureBoundary returns the first cluster time after a command reply's
// operationTime. A change stream opened with startAtOperationTime includes
// that instant, so the boundary is one increment later and the checkout's own
// writes stay out of the capture. ok is false when the reply has no
// operationTime, which is the case for a standalone server.
func captureBoundary(reply bson.Raw) (primitive.Timestamp, bool) {
	t, inc, ok := reply.Lookup("operationTime").TimestampOK()
	if !ok {
		return primitive.Timestamp{}, false
	}
	inc++
	if inc == 0 {
		t++
	}
	return primitive.Timestamp{T: t, I: inc}, true
}

// loadCollection bulk-inserts one collection's state and prepares it for
// change-stream capture.
func (s *Service) loadCollection(ctx context.Context, physical *mongo.Database, collection string, docs map[string]bson.Raw) (int64, error) {
	// Exact images are required; unsupported deployments fail before a URI
	// is returned rather than silently producing inaccurate history.
	if err := EnablePrePostImages(ctx, physical, collection); err != nil {
		return 0, err
	}
	if len(docs) == 0 {
		return 0, nil
	}

	coll := physical.Collection(collection)
	batch := make([]interface{}, 0, insertBatchSize)
	var total int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if _, err := coll.InsertMany(ctx, batch, options.InsertMany().SetOrdered(false)); err != nil {
			return fmt.Errorf("failed to load documents: %w", err)
		}
		total += int64(len(batch))
		batch = batch[:0]
		return nil
	}

	for _, doc := range docs {
		batch = append(batch, doc)
		if len(batch) >= insertBatchSize {
			if err := flush(); err != nil {
				return total, err
			}
		}
	}
	if err := flush(); err != nil {
		return total, err
	}
	return total, nil
}

// EnablePrePostImages turns on change-stream pre/post images for a
// collection, creating it if needed. Unsupported servers and permission
// failures are returned to the caller.
func EnablePrePostImages(ctx context.Context, physical *mongo.Database, collection string) error {
	err := physical.RunCommand(ctx, bson.D{
		{Key: "create", Value: collection},
		{Key: "changeStreamPreAndPostImages", Value: bson.M{"enabled": true}},
	}).Err()
	if err == nil {
		return nil
	}
	// Collection may already exist: collMod instead.
	modErr := physical.RunCommand(ctx, bson.D{
		{Key: "collMod", Value: collection},
		{Key: "changeStreamPreAndPostImages", Value: bson.M{"enabled": true}},
	}).Err()
	if modErr == nil {
		return nil
	}
	return fmt.Errorf("exact change-stream images are required for %s: %w", collection, modErr)
}

// Release drops the physical database and returns the branch to
// metadata-only state. The WAL keeps everything; a later checkout rebuilds
// the database. Un-ingested direct writes are lost — drain the ingester
// first.
func (s *Service) Release(ctx context.Context, branchID string) error {
	_, err := s.ReleaseChecked(ctx, branchID)
	return err
}

// ReleaseChecked is Release that also reports whether there was a physical
// database to drop. For a branch that is not checked out it drops nothing
// and returns false.
func (s *Service) ReleaseChecked(ctx context.Context, branchID string) (bool, error) {
	branch, err := s.branches.GetBranchByID(branchID)
	if err != nil {
		return false, fmt.Errorf("branch %s not found: %w", branchID, err)
	}
	if branch.SandboxUsername != "" {
		return false, fmt.Errorf("branch %q has a sandbox credential; use sandbox discard to revoke it and remove the database", branch.Name)
	}
	if branch.PhysicalDB != "" {
		// Before the capture drain as well: draining writes a marker into
		// the database it is told is the branch's.
		if err := requireOwn(branch, branch.PhysicalDB); err != nil {
			return false, err
		}
		if branch.IsFollower() {
			// A legacy checkout cannot be drained into a followed branch.
			// Stop its local follower without writing a physical barrier.
			if s.beforeDiscard != nil {
				if err := s.beforeDiscard(ctx, branchID); err != nil {
					return false, fmt.Errorf("could not stop following; database retained: %w", err)
				}
			}
		} else if s.beforeRelease != nil {
			if err := s.beforeRelease(ctx, branchID); err != nil {
				return false, fmt.Errorf("capture drain failed; database retained: %w", err)
			}
		}
		if err := s.dropPhysical(ctx, branch, branch.PhysicalDB); err != nil {
			return false, fmt.Errorf("failed to drop physical database: %w", err)
		}
	}
	if err := s.branches.SetCheckoutState(branch.ID, "", "", 0); err != nil {
		return false, err
	}
	return branch.PhysicalDB != "", nil
}

// Discard removes a physical database whose entire branch history is being
// explicitly deleted. Unlike Release, it does not require recoverable history.
// The caller must check pins/children before invoking it.
func (s *Service) Discard(ctx context.Context, branchID string) error {
	return s.discard(ctx, branchID, nil, true, false)
}

// DiscardExpired rechecks a credential sandbox's expiry at revocation.
func (s *Service) DiscardExpired(ctx context.Context, branchID string, before time.Time) error {
	return s.discard(ctx, branchID, &before, true, false)
}

// ReclaimExpired releases an expired sandbox's database and revokes its
// credential, and keeps the branch record, which its children read through.
// It rechecks the expiry at revocation, as DiscardExpired does.
func (s *Service) ReclaimExpired(ctx context.Context, branchID string, before time.Time) error {
	return s.discard(ctx, branchID, &before, true, true)
}

// DiscardFailedSandbox accepts the issue outcome from IssueSandboxCredential.
// An engine definitively denied createUser may also lack dropUser.
func (s *Service) DiscardFailedSandbox(ctx context.Context, branchID string, userMayExist bool) error {
	return s.discard(ctx, branchID, nil, userMayExist, false)
}

// keepBranch is for a branch that stays because others were forked from it:
// it tolerates children but still refuses a pinned branch; the database and
// the credential still go.
func (s *Service) discard(ctx context.Context, branchID string, expiredBefore *time.Time, userMayExist, keepBranch bool) error {
	branch, err := s.branches.GetBranchByIDContext(ctx, branchID)
	if err != nil {
		return err
	}
	if branch.SandboxUsername != "" {
		if err := s.branches.BeginSandboxRevocation(ctx, branch, expiredBefore); err != nil {
			return err
		}
		if userMayExist {
			if err := s.revokeSandboxUser(ctx, branch); err != nil {
				return err
			}
		}
		check := s.branches.RequireDeletable
		if keepBranch {
			check = s.branches.RequireReclaimable
		}
		if err := check(branch.ID); err != nil {
			return err
		}
	}
	if s.beforeDiscard != nil {
		if err := s.beforeDiscard(ctx, branchID); err != nil {
			return err
		}
	}
	// Reload after stopping capture. A checkout may also have finished
	// while we acquired the revocation fence.
	branch, err = s.branches.GetBranchByIDContext(ctx, branchID)
	if err != nil {
		return err
	}
	if branch.PhysicalDB != "" {
		if err := requireOwn(branch, branch.PhysicalDB); err != nil {
			return err
		}
		if err := s.dropPhysical(ctx, branch, branch.PhysicalDB); err != nil {
			return err
		}
	}
	return s.branches.SetCheckoutState(branch.ID, "", "", 0)
}

// ConnectionString renders the URI applications use to reach a checked-out
// branch, based on the deployment URI Argon itself uses.
func ConnectionString(baseURI, physicalDB string) string {
	if baseURI == "" {
		baseURI = "mongodb://localhost:27017"
	}
	// Insert the database into the URI: mongodb://host[:port][/db][?opts]
	// Keep it simple and robust for the common forms.
	base := baseURI
	var query string
	if i := indexByte(base, '?'); i >= 0 {
		query = base[i:]
		base = base[:i]
	}
	authDatabase := "admin"
	// Strip a trailing default database path if present.
	if i := indexByteAfterScheme(base, '/'); i >= 0 {
		if name := base[i+1:]; name != "" {
			if decoded, err := url.PathUnescape(name); err == nil {
				authDatabase = decoded
			}
		}
		base = base[:i]
	}
	// Changing the default database must not silently change SCRAM's auth
	// database for authenticated deployments.
	if indexByteAfterScheme(base, '@') >= 0 {
		if values, err := url.ParseQuery(strings.TrimPrefix(query, "?")); err == nil && values.Get("authSource") == "" {
			values.Set("authSource", authDatabase)
			query = "?" + values.Encode()
		}
	}
	return base + "/" + physicalDB + query
}

func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

// indexByteAfterScheme finds the first occurrence of c after "://".
func indexByteAfterScheme(s string, c byte) int {
	start := 0
	for i := 0; i+2 < len(s); i++ {
		if s[i] == ':' && s[i+1] == '/' && s[i+2] == '/' {
			start = i + 3
			break
		}
	}
	for i := start; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}
