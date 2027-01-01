package importer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	branchwal "github.com/argon-lab/argon/v2/internal/branch/wal"
	"github.com/argon-lab/argon/v2/internal/dberr"
	"github.com/argon-lab/argon/v2/internal/indexspec"
	projectwal "github.com/argon-lab/argon/v2/internal/project/wal"
	"github.com/argon-lab/argon/v2/internal/source"
	"github.com/argon-lab/argon/v2/internal/wal"
)

// ImportService handles importing existing MongoDB databases into Argon WAL system
type ImportService struct {
	walService     *wal.Service
	projectService *projectwal.ProjectService
	branchService  *branchwal.BranchService
	indexes        *indexspec.Store

	// onImported runs after a successful import with the freshly loaded
	// branch. Wired to snapshot creation: an imported project starts with
	// its entire history in raw entries, so without an immediate snapshot
	// every read replays the whole import until some other write trips the
	// auto-snapshot threshold.
	onImported func(branch *wal.Branch)

	// Set by EnableOnline; an online import binds the new project to its
	// source and catches up with the changes made during the copy.
	onlineMetadata *mongo.Database
	sources        *source.Registry
	follower       Follower
}

// SetImportedHook registers a callback invoked after each successful import.
func (s *ImportService) SetImportedHook(hook func(branch *wal.Branch)) {
	s.onImported = hook
}

// ImportPreview contains information about what would be imported
type ImportPreview struct {
	DatabaseName        string           `json:"database_name"`
	Collections         []CollectionInfo `json:"collections"`
	TotalDocuments      int64            `json:"total_documents"`
	EstimatedSize       int64            `json:"estimated_size_bytes"`
	EstimatedWALEntries int64            `json:"estimated_wal_entries"`
}

// CollectionInfo contains details about a collection to be imported
type CollectionInfo struct {
	Name          string `json:"name"`
	DocumentCount int64  `json:"document_count"`
	SizeBytes     int64  `json:"size_bytes"`
	IndexCount    int    `json:"index_count"`
}

// ImportOptions configures the import process
type ImportOptions struct {
	MongoURI     string `json:"mongo_uri"`
	DatabaseName string `json:"database_name"`
	ProjectName  string `json:"project_name"`
	DryRun       bool   `json:"dry_run"`
	BatchSize    int    `json:"batch_size"`
	// SourceQuiesced confirms application writers and DDL are stopped for
	// the entire import. Ordinary cursor reads are not an online snapshot.
	SourceQuiesced bool `json:"source_quiesced"`
	// Online imports a database that keeps being written: the copy is
	// followed by the source's own changes until the project equals the
	// source at one cluster time. The project's main branch then follows
	// that database. Requires a replica-set source.
	Online bool `json:"online"`
	// EnableSourceImages turns on changeStreamPreAndPostImages for the
	// source collections before the copy. It changes how the source stores
	// writes and is never done unless set.
	EnableSourceImages bool `json:"enable_source_images"`
}

// ImportResult contains the result of an import operation
type ImportResult struct {
	ProjectID    string        `json:"project_id"`
	BranchID     string        `json:"branch_id"`
	ImportedDocs int64         `json:"imported_documents"`
	WALEntries   int64         `json:"wal_entries_created"`
	Collections  []string      `json:"imported_collections"`
	Duration     time.Duration `json:"duration"`
	StartLSN     int64         `json:"start_lsn"`
	EndLSN       int64         `json:"end_lsn"`

	// Set by an online import: main at ConsistentLSN is the source database
	// at ConsistentClusterTime. LSNs below it are states of the copy in
	// progress, not states the source was in.
	Online                bool                 `json:"online,omitempty"`
	Follows               string               `json:"follows,omitempty"`
	ConsistentLSN         int64                `json:"consistent_lsn,omitempty"`
	ConsistentClusterTime *primitive.Timestamp `json:"consistent_cluster_time,omitempty"`
	ImagesEnabled         []string             `json:"source_images_enabled,omitempty"`
	// IndexNotes names collections whose index definitions were not recorded.
	IndexNotes []string `json:"index_notes,omitempty"`
}

// SetIndexStore makes imports record each collection's secondary index
// definitions, which checkouts of the project then build.
func (s *ImportService) SetIndexStore(store *indexspec.Store) { s.indexes = store }

// recordIndexes keeps the source collection's index definitions for branch.
// A source user without listIndexes still imports: the collection's
// checkouts then have only the _id index, and the returned note says so.
func (s *ImportService) recordIndexes(ctx context.Context, collection *mongo.Collection, branch *wal.Branch) (string, error) {
	if s.indexes == nil {
		return "", nil
	}
	specs, err := indexspec.FromCollection(ctx, collection)
	if dberr.Unauthorized(err) {
		// The record without indexes still tells checkouts that it exists.
		if err := s.indexes.Set(ctx, branch.ID, collection.Name(), nil); err != nil {
			return "", err
		}
		return fmt.Sprintf("indexes of %s were not recorded: the source user lacks listIndexes, so checkouts build only the _id index", collection.Name()), nil
	}
	if err != nil {
		return "", err
	}
	return "", s.indexes.Set(ctx, branch.ID, collection.Name(), specs)
}

// NewImportService creates a new import service
func NewImportService(walService *wal.Service, projectService *projectwal.ProjectService, branchService *branchwal.BranchService) *ImportService {
	return &ImportService{
		walService:     walService,
		projectService: projectService,
		branchService:  branchService,
	}
}

// PreviewImport analyzes a MongoDB database and returns import preview information
func (s *ImportService) PreviewImport(ctx context.Context, mongoURI, databaseName string) (*ImportPreview, error) {
	return PreviewImport(ctx, mongoURI, databaseName, false)
}

// PreviewImport estimates copy size using the selected import's collection rules.
func PreviewImport(ctx context.Context, mongoURI, databaseName string, online bool) (_ *ImportPreview, err error) {
	defer func() { err = source.RedactError(err, mongoURI) }()
	// Connect to source MongoDB
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(mongoURI))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to source MongoDB: %w", err)
	}
	defer func() { _ = client.Disconnect(ctx) }()

	// Check connection
	if err := client.Ping(ctx, nil); err != nil {
		return nil, fmt.Errorf("failed to ping source MongoDB: %w", err)
	}

	db := client.Database(databaseName)

	collections, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return nil, fmt.Errorf("failed to list collections: %w", err)
	}
	skip := isSystemCollection
	if online {
		skip = source.SkipCollection
	}

	preview := &ImportPreview{
		DatabaseName: databaseName,
		Collections:  make([]CollectionInfo, 0, len(collections)),
	}

	for _, spec := range collections {
		collName := spec.Name
		if skip(collName) || spec.Type == "view" {
			continue
		}
		if online && spec.Type != "collection" {
			return nil, unsupportedCollectionType(collName, spec.Type)
		}

		collection := db.Collection(collName)

		// Get document count
		docCount, err := collection.EstimatedDocumentCount(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to count documents in collection %s: %w", collName, err)
		}

		// Get collection stats for size estimation
		var stats bson.M
		err = db.RunCommand(ctx, bson.D{
			{Key: "collStats", Value: collName},
		}).Decode(&stats)

		sizeBytes := int64(0)
		if err == nil {
			if size, ok := stats["size"].(int32); ok {
				sizeBytes = int64(size)
			} else if size, ok := stats["size"].(int64); ok {
				sizeBytes = size
			}
		}

		// Get index count
		indexes, err := collection.Indexes().List(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list indexes for collection %s: %w", collName, err)
		}

		indexCount := 0
		for indexes.Next(ctx) {
			indexCount++
		}

		collInfo := CollectionInfo{
			Name:          collName,
			DocumentCount: docCount,
			SizeBytes:     sizeBytes,
			IndexCount:    indexCount,
		}

		preview.Collections = append(preview.Collections, collInfo)
		preview.TotalDocuments += docCount
		preview.EstimatedSize += sizeBytes
	}

	// Estimate WAL entries (one per document + collection creation entries)
	preview.EstimatedWALEntries = preview.TotalDocuments + int64(len(preview.Collections))

	return preview, nil
}

// ImportDatabase imports an existing MongoDB database into Argon WAL system
func (s *ImportService) ImportDatabase(ctx context.Context, opts ImportOptions) (_ *ImportResult, err error) {
	if opts.Online {
		if err := opts.requireSourceImagesOptIn(); err != nil {
			return nil, err
		}
	}
	startTime := time.Now()
	if opts.Online && opts.DryRun {
		return DryRunOnline(ctx, opts, s.onlineMetadata)
	}

	// Validate options
	if err := validateImportOptions(opts); err != nil {
		return nil, fmt.Errorf("invalid import options: %w", err)
	}

	// Set default batch size if not specified
	if opts.BatchSize <= 0 {
		opts.BatchSize = 1000
	}
	if opts.Online {
		return s.importOnline(ctx, opts)
	}

	// Connect to source MongoDB
	sourceClient, err := mongo.Connect(ctx, options.Client().ApplyURI(opts.MongoURI))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to source MongoDB: %w", source.RedactError(err, opts.MongoURI))
	}
	defer func() { _ = sourceClient.Disconnect(ctx) }()

	if err := sourceClient.Ping(ctx, nil); err != nil {
		return nil, fmt.Errorf("failed to ping source MongoDB: %w", source.RedactError(err, opts.MongoURI))
	}

	sourceDB := sourceClient.Database(opts.DatabaseName)
	// Preserve the actionable target-name error before scanning source
	// collections or creating target metadata.
	existingProject, err := s.projectService.GetProjectByName(opts.ProjectName)
	if err == nil && existingProject != nil {
		return nil, fmt.Errorf("project '%s' already exists", opts.ProjectName)
	}
	// Check collection types and read permissions before reserving a target
	// project. Views/time-series options cannot be reproduced by this importer.
	collectionNames, err := importCollections(ctx, sourceDB, isSystemCollection)
	if err != nil {
		return nil, err
	}

	// Create new project if not in dry run mode
	var project *wal.Project
	var branch *wal.Branch
	if !opts.DryRun {
		project, err = s.projectService.BeginImport(ctx, opts.ProjectName)
		if err != nil {
			return nil, fmt.Errorf("failed to create project: %w", err)
		}
		defer func() {
			if err == nil {
				return
			}
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if cleanupErr := s.projectService.AbortImport(cleanup, project.ID); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup incomplete for %q; stop this importer, then run argon import cleanup --project %q --yes: %w", opts.ProjectName, opts.ProjectName, cleanupErr))
			}
		}()

		// Get the default main branch
		branch, err = s.branchService.GetBranch(project.ID, "main")
		if err != nil {
			return nil, fmt.Errorf("failed to get main branch: %w", err)
		}
	}

	result := &ImportResult{
		Collections: make([]string, 0),
		Duration:    0,
	}

	if !opts.DryRun {
		result.ProjectID = project.ID
		result.BranchID = branch.ID
		result.StartLSN = s.walService.GetCurrentLSN(project.ID)
	}

	// Import each collection
	for _, collName := range collectionNames {
		// Skip system collections
		if isSystemCollection(collName) {
			continue
		}

		if opts.DryRun {
			// In dry run, just count documents
			collection := sourceDB.Collection(collName)
			count, err := collection.EstimatedDocumentCount(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to count documents in collection %s: %w", collName, err)
			}
			result.ImportedDocs += count
			result.Collections = append(result.Collections, collName)
		} else {
			// Actually import the collection
			imported, walEntries, err := s.importCollection(ctx, sourceDB, collName, branch, opts.BatchSize)
			if err != nil {
				return nil, fmt.Errorf("failed to import collection %s: %w", collName, err)
			}
			result.ImportedDocs += imported
			result.WALEntries += walEntries
			result.Collections = append(result.Collections, collName)
			note, err := s.recordIndexes(ctx, sourceDB.Collection(collName), branch)
			if err != nil {
				return nil, err
			}
			if note != "" {
				result.IndexNotes = append(result.IndexNotes, note)
			}
		}
	}

	if !opts.DryRun {
		result.EndLSN = s.walService.GetCurrentLSN(project.ID)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.projectService.CompleteImport(ctx, project.ID); err != nil {
			return nil, fmt.Errorf("failed to publish imported project: %w", err)
		}
		if s.onImported != nil {
			branch, err := s.branchService.GetBranchByID(branch.ID)
			if err == nil {
				s.onImported(branch)
			}
		}
	}

	result.Duration = time.Since(startTime)
	return result, nil
}

func importCollections(ctx context.Context, db *mongo.Database, skip func(string) bool, viewsAllowed ...bool) ([]string, error) {
	cursor, err := db.ListCollections(ctx, bson.D{})
	if err != nil {
		return nil, fmt.Errorf("source collection preflight: %w", err)
	}
	defer func() { _ = cursor.Close(ctx) }()
	var names []string
	for cursor.Next(ctx) {
		var spec struct {
			Name string `bson:"name"`
			Type string `bson:"type"`
		}
		if err := cursor.Decode(&spec); err != nil {
			return nil, err
		}
		if skip(spec.Name) {
			continue
		}
		if spec.Type == "view" && len(viewsAllowed) > 0 && viewsAllowed[0] {
			// A view holds no documents of its own.
			continue
		}
		if spec.Type != "collection" {
			return nil, unsupportedCollectionType(spec.Name, spec.Type)
		}
		// Limit-one verifies source read permission without copying data yet.
		if err := db.Collection(spec.Name).FindOne(ctx, bson.D{}).Err(); err != nil && err != mongo.ErrNoDocuments {
			return nil, fmt.Errorf("source collection %q is not readable: %w", spec.Name, err)
		}
		names = append(names, spec.Name)
	}
	if err := cursor.Err(); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("source database %q has no importable collections; check its name and permissions", db.Name())
	}
	sort.Strings(names)
	return names, nil
}

func unsupportedCollectionType(name, collectionType string) error {
	return fmt.Errorf("source collection %q has unsupported type %q; import ordinary collections only", name, collectionType)
}

// importCollection imports a single collection into the WAL system.
// Imports write put entries directly (one batched append per batch of
// documents) instead of going through walwriter: the target project is
// freshly created, so its per-document pre-image lookups would be pure
// overhead.
func (s *ImportService) importCollection(ctx context.Context, sourceDB *mongo.Database, collectionName string, branch *wal.Branch, batchSize int) (int64, int64, error) {
	collection := sourceDB.Collection(collectionName)

	// Create a cursor to read all documents
	cursor, err := collection.Find(ctx, bson.D{})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to create cursor for collection %s: %w", collectionName, err)
	}
	defer func() { _ = cursor.Close(ctx) }()

	var importedCount int64
	var walEntriesCount int64
	entries := make([]*wal.Entry, 0, batchSize)

	// Process documents in batches
	for cursor.Next(ctx) {
		if err := ctx.Err(); err != nil {
			return importedCount, walEntriesCount, err
		}
		// Every later read decodes the document, so refuse one that cannot be
		// decoded now instead of publishing a project that cannot be read.
		var decoded bson.M
		if err := wal.UnmarshalDocument(cursor.Current, &decoded); err != nil {
			return importedCount, walEntriesCount, fmt.Errorf("failed to decode document: %w", err)
		}

		entry, err := importEntry(branch, collectionName, cursor.Current)
		if err != nil {
			return importedCount, walEntriesCount, err
		}
		entries = append(entries, entry)

		// Process batch when it's full
		if len(entries) >= batchSize {
			if err := s.appendImportBatch(branch, entries); err != nil {
				return importedCount, walEntriesCount, fmt.Errorf("failed to process batch: %w", err)
			}
			importedCount += int64(len(entries))
			walEntriesCount += int64(len(entries))
			entries = entries[:0] // Reset batch
		}
	}

	// Process remaining documents
	if len(entries) > 0 {
		if err := s.appendImportBatch(branch, entries); err != nil {
			return importedCount, walEntriesCount, fmt.Errorf("failed to process final batch: %w", err)
		}
		importedCount += int64(len(entries))
		walEntriesCount += int64(len(entries))
	}

	if err := cursor.Err(); err != nil {
		return importedCount, walEntriesCount, fmt.Errorf("cursor error: %w", err)
	}

	return importedCount, walEntriesCount, nil
}

// importEntry builds the put entry for one document of the source. It stores
// the bytes the source returned. Encoding a decoded document again would lose
// the order of its fields, which is part of the value of an embedded document
// and so of an embedded _id.
func importEntry(branch *wal.Branch, collectionName string, document bson.Raw) (*wal.Entry, error) {
	id, err := wal.DocumentIDFromImage(document)
	if err != nil {
		return nil, fmt.Errorf("invalid _id on imported document in %s: %w", collectionName, err)
	}
	return &wal.Entry{
		ProjectID:  branch.ProjectID,
		BranchID:   branch.ID,
		Operation:  wal.OpPut,
		Collection: collectionName,
		DocumentID: wal.DocumentIDString(id),
		// The cursor's document is valid only until its next step, and the
		// entry waits for its batch.
		PostImage: append(bson.Raw(nil), document...),
		Actor:     "importer",
	}, nil
}

// appendImportBatch appends one batch of entries and advances the branch head.
func (s *ImportService) appendImportBatch(branch *wal.Branch, entries []*wal.Entry) error {
	lsns, err := s.walService.AppendBatch(entries)
	if err != nil {
		return err
	}
	last := lsns[len(lsns)-1]
	if err := s.branchService.UpdateBranchHead(branch.ID, last); err != nil {
		return fmt.Errorf("failed to update branch head: %w", err)
	}
	if last > branch.HeadLSN {
		branch.HeadLSN = last
	}
	return nil
}

// validateImportOptions validates the provided import options
func validateImportOptions(opts ImportOptions) error {
	if opts.MongoURI == "" {
		return fmt.Errorf("mongo_uri is required")
	}
	if opts.DatabaseName == "" {
		return fmt.Errorf("database_name is required")
	}
	if opts.ProjectName == "" {
		return fmt.Errorf("project_name is required")
	}
	if opts.Online && opts.SourceQuiesced {
		return fmt.Errorf("choose one of online and source_quiesced: an online import copies a database that is being written, a quiesced one requires its writers to be stopped")
	}
	if opts.EnableSourceImages && !opts.Online {
		return fmt.Errorf("enable_source_images applies to an online import only")
	}
	if !opts.DryRun && !opts.SourceQuiesced && !opts.Online {
		return fmt.Errorf("the source is being copied with ordinary reads: either import online (CLI: --online; needs a replica-set source), or pause source writes and DDL for the entire import and set source_quiesced (CLI: --source-quiesced)")
	}
	return nil
}

// isSystemCollection returns true if the collection name represents a system collection
//
// This is the quiesced import's rule and is wider than MongoDB's own: only
// system.* is reserved inside a user database. It is kept as it was for
// that path. The online import uses source.SkipCollection, which skips
// system.* alone, because a followed project claims to equal its source.
func isSystemCollection(name string) bool {
	for _, prefix := range []string{"system.", "admin.", "local.", "config.", "argon_wal."} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
