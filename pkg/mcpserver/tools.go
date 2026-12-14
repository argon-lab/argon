package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/argon-lab/argon/v2/internal/wal"
	"github.com/argon-lab/argon/v2/pkg/walcli"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// toolHandler executes one tool call and returns the text result.
type toolHandler func(ctx context.Context, s *Server, args map[string]interface{}) (string, error)

var toolHandlers = map[string]toolHandler{
	"argon_sandbox_create":    toolSandboxCreate,
	"argon_sandbox_discard":   toolSandboxDiscard,
	"argon_sandbox_keep":      toolSandboxKeep,
	"argon_sandbox_extend":    toolSandboxExtend,
	"argon_project_list":      toolProjectList,
	"argon_time_travel_query": toolTimeTravelQuery,
	"argon_history":           toolHistory,
	"argon_branch_list":       toolBranchList,
	"argon_connect":           toolConnect,
	"argon_diff":              toolDiff,
	"argon_merge_preview":     toolMergePreview,
	"argon_merge_apply":       toolMergeApply,
	"argon_undo":              toolUndo,
	"argon_snapshot_create":   toolSnapshotCreate,
	"argon_pin_create":        toolPinCreate,
	"argon_pin_list":          toolPinList,
	"argon_pin_sandbox":       toolPinSandbox,
}

// traits describes how a tool behaves, for clients deciding what needs a
// person's approval. The protocol calls these annotations and treats them
// as hints; here they also define what a read-only server offers.
type traits struct {
	title       string
	readOnly    bool // inspects state only
	destructive bool // can discard or overwrite data that is not trivially recreated
	idempotent  bool // repeating the call with the same arguments changes nothing further
}

var toolTraits = map[string]traits{
	"argon_project_list":      {title: "List projects", readOnly: true, idempotent: true},
	"argon_time_travel_query": {title: "Read a collection as it was at an earlier LSN", readOnly: true, idempotent: true},
	"argon_history":           {title: "List a branch's recent history entries", readOnly: true, idempotent: true},
	"argon_branch_list":       {title: "List branches", readOnly: true, idempotent: true},
	"argon_diff":              {title: "Diff a branch against its parent", readOnly: true, idempotent: true},
	"argon_pin_list":          {title: "List dataset pins", readOnly: true, idempotent: true},
	"argon_sandbox_create":    {title: "Create a sandbox"},
	"argon_pin_sandbox":       {title: "Create a sandbox from a pin"},
	"argon_connect":           {title: "Check out a branch and get its connection string", idempotent: true},
	"argon_sandbox_keep":      {title: "Keep a sandbox", idempotent: true},
	// Not idempotent: the expiry is counted from the time of each call.
	"argon_sandbox_extend":  {title: "Extend a sandbox"},
	"argon_snapshot_create": {title: "Snapshot a branch", idempotent: true},
	"argon_pin_create":      {title: "Pin a branch state"},
	"argon_merge_preview":   {title: "Prepare a merge plan"},
	"argon_merge_apply":     {title: "Apply a merge plan", destructive: true},
	"argon_undo":            {title: "Undo a range of history or a merge", destructive: true},
	"argon_sandbox_discard": {title: "Discard a sandbox", destructive: true, idempotent: true},
}

// offeredTools is the tools/list payload: every tool this instance offers,
// with its title and behaviour annotations.
func (s *Server) offeredTools() []map[string]interface{} {
	offered := make([]map[string]interface{}, 0, len(toolHandlers))
	for _, descriptor := range toolDescriptors() {
		name, _ := descriptor["name"].(string)
		if !s.offers(name) {
			continue
		}
		t := toolTraits[name]
		descriptor["title"] = t.title
		descriptor["annotations"] = map[string]interface{}{
			"title":           t.title,
			"readOnlyHint":    t.readOnly,
			"destructiveHint": t.destructive,
			"idempotentHint":  t.idempotent,
			// Every tool acts on this Argon deployment and nothing else.
			"openWorldHint": false,
		}
		offered = append(offered, descriptor)
	}
	return offered
}

// schema builds the JSON schema for a tool's arguments.
func schema(required []string, props map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func str(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": desc}
}

func num(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "number", "description": desc}
}

func boolean(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "boolean", "description": desc}
}

// toolDescriptors lists the tools for tools/list.
func toolDescriptors() []map[string]interface{} {
	return []map[string]interface{}{
		{
			"name": "argon_sandbox_create",
			"description": "Fork an isolated, disposable copy of a MongoDB branch and get a connection string. " +
				"Work against it with any MongoDB driver; every write is captured as versioned history. " +
				"Merge the result back, undo it, or let the TTL reclaim it.",
			"inputSchema": schema([]string{"project"}, map[string]interface{}{
				"project":     str("Project name"),
				"from":        str("Parent branch to fork (default: main)"),
				"name":        str("Sandbox name (default: generated)"),
				"credential":  boolean("Issue a MongoDB credential with read/write access only to this sandbox (default: false)"),
				"ttl_minutes": num("Minutes until the sandbox is reclaimed (default: 60)"),
				"actor":       str("Label for all native writes on this branch/run; not individual writer identity"),
			}),
		},
		{
			"name":        "argon_sandbox_discard",
			"description": "Delete a sandbox immediately and reclaim its storage. Unmerged changes are lost.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project": str("Project name"),
				"branch":  str("Sandbox branch name"),
			}),
		},
		{
			"name":        "argon_sandbox_keep",
			"description": "Remove a sandbox's TTL, keeping it as a permanent branch.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project": str("Project name"),
				"branch":  str("Sandbox branch name"),
			}),
		},
		{
			"name":        "argon_sandbox_extend",
			"description": "Push a sandbox's expiry to ttl_minutes from now. Use it when your work needs more time; merge or discard the sandbox when done.",
			"inputSchema": schema([]string{"project", "branch", "ttl_minutes"}, map[string]interface{}{
				"project":     str("Project name"),
				"branch":      str("Sandbox name"),
				"ttl_minutes": num("Minutes from now until the sandbox expires"),
			}),
		},
		{
			"name":        "argon_project_list",
			"description": "List the projects, as the REST API does, and return them as JSON. Every other tool needs a project name; take it from here.",
			"inputSchema": schema(nil, map[string]interface{}{}),
		},
		{
			"name": "argon_time_travel_query",
			"description": "Read a collection on a branch as it was at an earlier LSN (default: the branch head), " +
				"as GET /api/v1/projects/:project/branches/:branch/time-travel/query does. Documents come back as " +
				"relaxed Extended JSON, ordered by _id. Use it to see what a document looked like before a change.",
			"inputSchema": schema([]string{"project", "collection"}, map[string]interface{}{
				"project":    str("Project name"),
				"branch":     str("Branch to read (default: main)"),
				"collection": str("Collection to read"),
				"lsn":        num("LSN to read at (default: the branch head)"),
				"skip":       num("Documents to skip (default 0)"),
				"limit":      num("Most documents to return (default 50, at most 500)"),
			}),
		},
		{
			"name": "argon_history",
			"description": "List a branch's recent history entries, newest first, as GET /api/v1/projects/:project/branches/:branch/entries does: " +
				"each entry includes, among other fields, lsn, actor, collection, operation, document_id and timestamp. Use it to find the LSNs argon_undo needs.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project":    str("Project name"),
				"branch":     str("Branch name"),
				"limit":      num("Most entries to return (default 50; larger values are capped at 500)"),
				"from_lsn":   num("Only entries at or after this LSN"),
				"to_lsn":     num("Only entries at or before this LSN"),
				"actor":      str("Only entries written by this actor"),
				"collection": str("Only entries for this collection"),
			}),
		},
		{
			"name":        "argon_branch_list",
			"description": "List a project's branches with their heads, checkout state and TTLs.",
			"inputSchema": schema([]string{"project"}, map[string]interface{}{
				"project": str("Project name"),
			}),
		},
		{
			"name": "argon_connect",
			"description": "Get a MongoDB connection string for a branch, checking it out if needed. " +
				"Writes through that connection become versioned history.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project": str("Project name"),
				"branch":  str("Branch name"),
				"actor":   str("Label for all native writes on this branch/run; cannot change while capture is running"),
			}),
		},
		{
			"name":        "argon_diff",
			"description": "Show what merging a branch into its parent would change: adopted documents and conflicts.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project": str("Project name"),
				"branch":  str("Branch to compare against its parent"),
			}),
		},
		{
			"name":        "argon_merge_preview",
			"description": "Compute and persist a reviewable merge plan (a data pull request). Returns the plan ID.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project": str("Project name"),
				"branch":  str("Branch to merge into its parent"),
			}),
		},
		{
			"name":        "argon_merge_apply",
			"description": "Apply a pending merge plan. Conflicted plans need a strategy: theirs (take the branch) or ours (keep the target).",
			"inputSchema": schema([]string{"plan_id"}, map[string]interface{}{
				"plan_id":  str("Plan ID from argon_merge_preview"),
				"strategy": str("Conflict resolution: theirs or ours"),
			}),
		},
		{
			"name": "argon_undo",
			"description": "Revert a range of a branch's history: every touched document returns to its state " +
				"before the range. Optionally restricted to one actor's writes. Get LSNs from argon_history. Or pass merge_plan_id " +
				"(the plan ID from argon_merge_preview, as passed to argon_merge_apply) to revert exactly the changes " +
				"that merge made on the branch it was applied to. " +
				"Use dry_run to preview.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project":       str("Project name"),
				"branch":        str("Branch name"),
				"from_lsn":      num("Start of the range to revert (required unless merge_plan_id is given)"),
				"to_lsn":        num("End of the range (default: branch head)"),
				"actor":         str("Only revert writes by this actor"),
				"merge_plan_id": str("ID of an applied merge plan (from argon_merge_preview): revert the changes it made on the branch it was applied to; cannot be combined with from_lsn, to_lsn or actor"),
				"dry_run":       boolean("Preview without applying"),
			}),
		},
		{
			"name": "argon_pin_create",
			"description": "Pin a branch state under a name: a named, immutable dataset reference that " +
				"survives garbage collection and resets forever. Pin an eval dataset once, then fork " +
				"sandboxes from the pin for every run and get identical input state.",
			"inputSchema": schema([]string{"project", "name"}, map[string]interface{}{
				"project": str("Project name"),
				"branch":  str("Branch to pin (default: main)"),
				"name":    str("Pin name, unique per project"),
				"lsn":     num("LSN to pin (default: current head)"),
				"note":    str("Free-form note"),
			}),
		},
		{
			"name":        "argon_pin_list",
			"description": "List a project's pins (name, branch, LSN, note).",
			"inputSchema": schema([]string{"project"}, map[string]interface{}{
				"project": str("Project name"),
			}),
		},
		{
			"name": "argon_pin_sandbox",
			"description": "Fork a TTL sandbox from a pin and get a connection string. The sandbox starts " +
				"at exactly the pinned state — the reproducible-eval workflow.",
			"inputSchema": schema([]string{"project", "pin"}, map[string]interface{}{
				"project":     str("Project name"),
				"pin":         str("Pin name"),
				"name":        str("Sandbox name (default: <pin>-run-<random>)"),
				"ttl_minutes": num("Sandbox TTL in minutes (default: 60)"),
				"actor":       str("Label for all native writes on this branch/run"),
			}),
		},
		{
			"name":        "argon_snapshot_create",
			"description": "Snapshot a branch at its current head so reads replay only the delta above it.",
			"inputSchema": schema([]string{"project", "branch"}, map[string]interface{}{
				"project": str("Project name"),
				"branch":  str("Branch name"),
			}),
		},
	}
}

// --- argument helpers ---

func argString(args map[string]interface{}, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func argNumber(args map[string]interface{}, key string) (float64, bool) {
	v, ok := args[key].(float64)
	return v, ok
}

func argBool(args map[string]interface{}, key string) bool {
	v, _ := args[key].(bool)
	return v
}

func (s *Server) resolveBranchID(project, branch string) (projectID, branchID string, err error) {
	p, err := s.services.Projects.GetProjectByName(project)
	if err != nil {
		return "", "", fmt.Errorf("project %q not found", project)
	}
	if branch == "" {
		branch = "main"
	}
	b, err := s.services.Branches.GetBranch(p.ID, branch)
	if err != nil {
		return "", "", fmt.Errorf("branch %q not found in project %q", branch, project)
	}
	return p.ID, b.ID, nil
}

// --- tool implementations ---

func parseOptionalTTLMinutes(args map[string]interface{}) (time.Duration, error) {
	raw, present := args["ttl_minutes"]
	if !present || raw == nil {
		return time.Hour, nil
	}
	minutes, ok := argNumber(args, "ttl_minutes")
	if !ok || minutes <= 0 {
		return 0, fmt.Errorf("ttl_minutes must be a positive number")
	}
	ttl := time.Duration(minutes * float64(time.Minute))
	if ttl <= 0 {
		return 0, fmt.Errorf("ttl_minutes must be a positive number")
	}
	return ttl, nil
}

func toolSandboxCreate(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	ttl, err := parseOptionalTTLMinutes(args)
	if err != nil {
		return "", err
	}
	credential, ok := args["credential"].(bool)
	if _, present := args["credential"]; present && !ok {
		return "", fmt.Errorf("credential must be a boolean")
	}
	project := argString(args, "project")
	projectID, parentID, err := s.resolveBranchID(project, argString(args, "from"))
	if err != nil {
		return "", err
	}

	if err := s.services.SyncBranch(ctx, parentID); err != nil {
		return "", err
	}
	info, uri, err := s.services.CreateSandbox(ctx, projectID, parentID, argString(args, "name"), ttl, credential)
	if err != nil {
		return "", fmt.Errorf("sandbox creation failed: %w", err)
	}
	if err := s.startIngester(info.BranchID, argString(args, "actor")); err != nil {
		return "", s.services.SandboxCaptureFailure(info, err)
	}

	reply := fmt.Sprintf(
		"Sandbox %q created (forked from %s at LSN %d).\n"+
			"Connection string: %s\n"+
			"Expires: %s\n"+
			"Writes through this connection are captured as versioned history. "+
			"Merge back with argon_merge_preview/apply, revert with argon_undo, or discard with argon_sandbox_discard.",
		info.BranchName, info.ForkedFrom, info.ForkLSN,
		uri,
		info.ExpiresAt.Format(time.RFC3339),
	)
	for _, note := range info.IndexNotes {
		reply += "\nNote: " + note
	}
	return reply, nil
}

func toolSandboxDiscard(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	if err := s.services.Sandbox.Discard(ctx, branchID); err != nil {
		return "", fmt.Errorf("discard failed: %w", err)
	}
	return "Sandbox discarded; storage reclaimed.", nil
}

func toolSandboxKeep(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	if err := s.services.Sandbox.Keep(ctx, branchID); err != nil {
		return "", err
	}
	return "TTL removed; the branch is permanent now.", nil
}

// maxExtendMinutes bounds one extension to a year, well inside what a
// time.Duration holds.
const maxExtendMinutes = 365 * 24 * 60

func toolSandboxExtend(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	minutes, ok := argNumber(args, "ttl_minutes")
	if !ok || minutes <= 0 {
		return "", fmt.Errorf("ttl_minutes must be a positive number")
	}
	if minutes > maxExtendMinutes {
		return "", fmt.Errorf("ttl_minutes is too large: at most %d (a year); to keep a sandbox for good, use argon_sandbox_keep", maxExtendMinutes)
	}
	branch := argString(args, "branch")
	if branch == "" {
		return "", fmt.Errorf("branch is required")
	}
	_, branchID, err := s.resolveBranchID(argString(args, "project"), branch)
	if err != nil {
		return "", err
	}
	expires, err := s.services.Sandbox.Extend(ctx, branchID, time.Duration(minutes*float64(time.Minute)))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Sandbox %q now expires at %s.", branch, expires.UTC().Format(time.RFC3339)), nil
}

// toolProjectList returns the same project objects as GET /api/v1/projects.
func toolProjectList(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	projects, err := s.services.Projects.ListProjectsContext(ctx)
	if err != nil {
		return "", err
	}
	if projects == nil {
		projects = []*wal.Project{}
	}
	out, err := json.Marshal(map[string]interface{}{"projects": projects})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// optionalInt reads an optional whole-number argument. Absent and null both
// mean the default; anything else that is not a whole number is refused.
func optionalInt(args map[string]interface{}, key string, def int64) (int64, error) {
	v, present := args[key]
	if !present || v == nil {
		return def, nil
	}
	n, ok := v.(float64)
	if !ok || n != math.Trunc(n) || math.Abs(n) > 1<<53 {
		return 0, fmt.Errorf("invalid %s %v", key, v)
	}
	return int64(n), nil
}

// toolTimeTravelQuery reads a collection at an LSN through the services
// behind GET .../time-travel/query, so results and errors match REST. It
// returns documents as relaxed Extended JSON so ObjectIds and dates survive.
func toolTimeTravelQuery(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	collection := argString(args, "collection")
	if collection == "" {
		return "", fmt.Errorf("collection is required")
	}
	project := argString(args, "project")
	p, err := s.services.Projects.GetProjectByName(project)
	if err != nil {
		return "", fmt.Errorf("project %q not found", project)
	}
	name := argString(args, "branch")
	if name == "" {
		name = "main"
	}
	found, err := s.services.Branches.GetBranch(p.ID, name)
	if err != nil {
		return "", fmt.Errorf("branch %q not found", name)
	}
	// The same capture barrier argon_diff uses, so the head includes a live
	// sandbox's recent writes.
	if err := s.services.SyncBranch(ctx, found.ID); err != nil {
		return "", err
	}
	branch, err := s.services.Branches.GetBranchByID(found.ID)
	if err != nil {
		return "", err
	}
	lsn, err := optionalInt(args, "lsn", branch.HeadLSN)
	if err != nil {
		return "", err
	}
	// REST parses lsn, materializes, then parses skip and limit, so the
	// first error reported for several bad inputs is the same.
	docsByID, err := s.services.TimeTravel.MaterializeAtLSN(branch, collection, lsn)
	if err != nil {
		return "", err
	}
	skip, err := optionalInt(args, "skip", 0)
	if err != nil {
		return "", err
	}
	limit, err := optionalInt(args, "limit", 50)
	if err != nil {
		return "", err
	}
	page, total := s.services.TimeTravel.PageDocuments(docsByID, skip, limit)
	documents := make([]json.RawMessage, 0, len(page))
	for _, doc := range page {
		raw, err := sortedExtJSON(doc)
		if err != nil {
			return "", err
		}
		documents = append(documents, raw)
	}
	out, err := json.Marshal(map[string]interface{}{
		"lsn": lsn, "collection": collection, "total": total, "documents": documents,
	})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// sortedExtJSON renders a document as relaxed Extended JSON with its keys in
// sorted order at every level. bson.M marshals in random order, so the text is
// decoded into maps (numbers kept as written, so an int64 above 2^53 keeps
// every digit) and encoded again; encoding/json sorts map keys, as REST does.
func sortedExtJSON(doc interface{}) (json.RawMessage, error) {
	raw, err := bson.MarshalExtJSON(doc, false, false)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// toolHistory lists a branch's history entries through the service behind
// GET .../entries, so both surfaces return the same rows.
func toolHistory(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	for _, key := range []string{"project", "branch", "actor", "collection"} {
		if v, present := args[key]; present && v != nil {
			if _, ok := v.(string); !ok {
				return "", fmt.Errorf("%s must be a string", key)
			}
		}
	}
	q := walcli.HistoryQuery{Actor: argString(args, "actor"), Collection: argString(args, "collection")}
	var err error
	if q.FromLSN, err = optionalInt(args, "from_lsn", 0); err != nil {
		return "", err
	}
	if q.ToLSN, err = optionalInt(args, "to_lsn", 0); err != nil {
		return "", err
	}
	if q.Limit, err = optionalInt(args, "limit", 50); err != nil {
		return "", err
	}
	if q.Limit < 1 {
		return "", fmt.Errorf("limit must be at least 1")
	}
	if q.FromLSN < 0 || q.ToLSN < 0 {
		return "", fmt.Errorf("from_lsn and to_lsn must not be negative")
	}
	if q.FromLSN > 0 && q.ToLSN > 0 && q.FromLSN > q.ToLSN {
		return "", fmt.Errorf("from_lsn must not be greater than to_lsn")
	}
	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	// The same capture barrier argon_diff uses, so a live sandbox's recent
	// writes are listed.
	if err := s.services.SyncBranch(ctx, branchID); err != nil {
		return "", err
	}
	q.BranchID = branchID
	entries, hasMore, err := s.services.ListHistory(q)
	if err != nil {
		return "", err
	}
	if entries == nil {
		entries = []*wal.Entry{}
	}
	out, err := json.Marshal(map[string]interface{}{"entries": entries, "has_more": hasMore})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func toolBranchList(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	project, err := s.services.Projects.GetProjectByName(argString(args, "project"))
	if err != nil {
		return "", fmt.Errorf("project %q not found", argString(args, "project"))
	}
	branches, err := s.services.Branches.ListBranches(project.ID)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	for _, b := range branches {
		fmt.Fprintf(&sb, "%s: head LSN %d", b.Name, b.HeadLSN)
		if b.IsLive() {
			fmt.Fprintf(&sb, ", checked out as %s", b.PhysicalDB)
		}
		if b.ExpiresAt != nil {
			fmt.Fprintf(&sb, ", expires %s", b.ExpiresAt.Format(time.RFC3339))
		}
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

func toolConnect(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	branch, err := s.services.Branches.GetBranchByID(branchID)
	if err != nil {
		return "", err
	}
	if branch.SandboxUsername != "" {
		return "", walcli.ErrSandboxURIOnce
	}
	if !branch.IsLive() {
		info, err := s.services.Checkout.Checkout(ctx, branchID)
		if err != nil {
			return "", fmt.Errorf("checkout failed: %w", err)
		}
		branch.PhysicalDB = info.PhysicalDB
	}
	if err := s.startIngester(branchID, argString(args, "actor")); err != nil {
		return "", err
	}
	return fmt.Sprintf("Connection string: %s\nWrites through this connection are captured as versioned history.",
		s.services.BranchConnectionString(branch.PhysicalDB)), nil
}

func formatPlanSummary(sb *strings.Builder, changes, conflicts int) {
	fmt.Fprintf(sb, "%d change(s), %d conflict(s)\n", changes, conflicts)
}

func toolDiff(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	if err := s.services.SyncBranch(ctx, branchID); err != nil {
		return "", err
	}
	plan, err := s.services.Merge.Compute(branchID)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Merging %s into %s would:\n", plan.SourceBranch, plan.TargetBranch)
	for _, c := range plan.Changes {
		action := "put"
		if c.Delete {
			action = "delete"
		}
		fmt.Fprintf(&sb, "  %s %s/%s\n", action, c.Collection, c.DocumentID)
	}
	for _, c := range plan.Conflicts {
		fmt.Fprintf(&sb, "  CONFLICT %s/%s (both sides changed since the fork)\n", c.Collection, c.DocumentID)
	}
	formatPlanSummary(&sb, len(plan.Changes), len(plan.Conflicts))
	return sb.String(), nil
}

func toolMergePreview(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	if err := s.services.SyncBranch(ctx, branchID); err != nil {
		return "", err
	}
	plan, err := s.services.Merge.Preview(ctx, branchID)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Merge plan %s (%s into %s): ", plan.ID.Hex(), plan.SourceBranch, plan.TargetBranch)
	formatPlanSummary(&sb, len(plan.Changes), len(plan.Conflicts))
	if plan.FollowedDatabase != "" {
		sb.WriteString(walcli.WriteBackReviewAdvice(argString(args, "project")))
	} else if len(plan.Conflicts) > 0 {
		sb.WriteString("Apply with argon_merge_apply and strategy theirs or ours.")
	} else {
		sb.WriteString("Apply with argon_merge_apply.")
	}
	return sb.String(), nil
}

func toolMergeApply(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	planID, err := primitive.ObjectIDFromHex(argString(args, "plan_id"))
	if err != nil {
		return "", fmt.Errorf("invalid plan_id")
	}
	plan, err := s.services.Merge.GetPlan(ctx, planID)
	if err != nil {
		return "", err
	}
	if err := s.services.SyncBranch(ctx, plan.SourceBranchID); err != nil {
		return "", err
	}
	result, err := s.services.Merge.Apply(ctx, planID, argString(args, "strategy"))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Merged: %d change(s) applied, %d conflict(s) resolved.", result.Applied, result.ConflictsResolved), nil
}

// undoLSN reads an optional LSN argument. Like REST's int64 fields it accepts
// only whole numbers, so a wrongly typed value is refused rather than read as
// 0; a JSON null counts as not given.
func undoLSN(args map[string]interface{}, key string) (int64, error) {
	v, present := args[key]
	if !present || v == nil {
		return 0, nil
	}
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || f < -(1<<53) || f > 1<<53 {
		return 0, fmt.Errorf("%s must be a whole number", key)
	}
	return int64(f), nil
}

func toolUndo(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	// Check every argument's type before anything is planned or applied: a
	// malformed value must fail the call, not be read as absent.
	for _, key := range []string{"project", "branch", "actor", "merge_plan_id"} {
		if v, present := args[key]; present && v != nil {
			if _, ok := v.(string); !ok {
				return "", fmt.Errorf("%s must be a string", key)
			}
		}
	}
	if v, present := args["dry_run"]; present && v != nil {
		if _, ok := v.(bool); !ok {
			return "", fmt.Errorf("dry_run must be a boolean")
		}
	}
	fromLSN, err := undoLSN(args, "from_lsn")
	if err != nil {
		return "", err
	}
	toLSN, err := undoLSN(args, "to_lsn")
	if err != nil {
		return "", err
	}
	actor := argString(args, "actor")
	if v, present := args["merge_plan_id"]; present && v != nil && argString(args, "merge_plan_id") == "" {
		return "", fmt.Errorf("merge_plan_id must not be empty")
	}

	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}

	var plan *walcli.UndoPlan
	if mergePlanID := argString(args, "merge_plan_id"); mergePlanID != "" {
		if fromLSN != 0 || toLSN != 0 || actor != "" {
			return "", fmt.Errorf("merge_plan_id selects the merge's own changes; it cannot be combined with from_lsn, to_lsn or actor")
		}
		_, plan, err = s.services.BuildMergeUndoPlan(ctx, mergePlanID, branchID)
	} else {
		if fromLSN <= 0 {
			return "", fmt.Errorf("from_lsn (or merge_plan_id) is required")
		}
		plan, err = s.services.BuildUndoPlan(branchID, fromLSN, toLSN, actor)
	}
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Undo [%d, %d]: %d document(s) to revert, %d conflict(s), %d unrecoverable.\n",
		plan.FromLSN, plan.ToLSN, len(plan.Compensations), len(plan.Conflicts), len(plan.Unrecoverable))

	if argBool(args, "dry_run") {
		sb.WriteString("Dry run: nothing applied.")
		return sb.String(), nil
	}

	restored, deleted, err := s.services.ApplyUndoPlan(ctx, branchID, plan)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&sb, "Done: %d restored, %d deleted.", restored, deleted)
	return sb.String(), nil
}

func toolSnapshotCreate(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	_, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	if err := s.services.SyncBranch(ctx, branchID); err != nil {
		return "", err
	}
	branch, err := s.services.Branches.GetBranchByID(branchID)
	if err != nil {
		return "", err
	}
	snaps, err := s.services.Snapshots.CreateSnapshot(ctx, branchID, branch.HeadLSN)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Snapshotted %d collection(s) at LSN %d.", len(snaps), branch.HeadLSN), nil
}

func toolPinCreate(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	projectID, branchID, err := s.resolveBranchID(argString(args, "project"), argString(args, "branch"))
	if err != nil {
		return "", err
	}
	if err := s.services.SyncBranch(ctx, branchID); err != nil {
		return "", err
	}
	var lsn int64
	if v, ok := argNumber(args, "lsn"); ok {
		lsn = int64(v)
	}
	pin, err := s.services.Pins.Create(projectID, branchID, argString(args, "name"), lsn, argString(args, "note"))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"Pinned branch %q at LSN %d as %q. This state survives GC and resets until the pin is deleted; "+
			"fork reproducible sandboxes from it with argon_pin_sandbox.",
		pin.BranchName, pin.LSN, pin.Name), nil
}

func toolPinList(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	project, err := s.services.Projects.GetProjectByName(argString(args, "project"))
	if err != nil {
		return "", fmt.Errorf("project %q not found", argString(args, "project"))
	}
	pins, err := s.services.Pins.List(project.ID)
	if err != nil {
		return "", err
	}
	if len(pins) == 0 {
		return "No pins.", nil
	}
	var sb strings.Builder
	for _, p := range pins {
		fmt.Fprintf(&sb, "%s: branch %s at LSN %d (created %s)", p.Name, p.BranchName, p.LSN,
			p.CreatedAt.Format(time.RFC3339))
		if p.Note != "" {
			fmt.Fprintf(&sb, " — %s", p.Note)
		}
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

func toolPinSandbox(ctx context.Context, s *Server, args map[string]interface{}) (string, error) {
	ttl, err := parseOptionalTTLMinutes(args)
	if err != nil {
		return "", err
	}
	project, err := s.services.Projects.GetProjectByName(argString(args, "project"))
	if err != nil {
		return "", fmt.Errorf("project %q not found", argString(args, "project"))
	}
	pin, err := s.services.Pins.Get(project.ID, argString(args, "pin"))
	if err != nil {
		return "", err
	}
	name := argString(args, "name")
	if name == "" {
		name = fmt.Sprintf("%s-run-%s", strings.ReplaceAll(pin.Name, "/", "-"), primitive.NewObjectID().Hex()[18:])
	}
	branch, err := s.services.Restore.CreateBranchFromPin(project.ID, pin.BranchID, name, pin.LSN)
	if err != nil {
		return "", err
	}
	info, err := s.services.Sandbox.Adopt(ctx, branch.ID, ttl)
	if err != nil {
		return "", err
	}
	if err := s.startIngester(info.BranchID, argString(args, "actor")); err != nil {
		return "", err
	}
	reply := fmt.Sprintf(
		"Sandbox %q forked from pin %q (LSN %d).\n"+
			"Connection string: %s\n"+
			"Expires: %s\n"+
			"The sandbox starts at exactly the pinned state; writes are captured as versioned history.",
		info.BranchName, pin.Name, pin.LSN,
		s.services.BranchConnectionString(info.PhysicalDB),
		info.ExpiresAt.Format(time.RFC3339),
	)
	for _, note := range info.IndexNotes {
		reply += "\nNote: " + note
	}
	return reply, nil
}
