// Package server implements Argon's REST API — the control plane for language
// SDKs (the Python agent adapters foremost): projects, branches, sandboxes,
// checkout/connection strings, diff/merge, undo and time travel. The data
// plane stays native MongoDB — clients write to branch databases through
// their own drivers; this server supervises a change-stream ingester for
// every branch it checks out, so those writes become versioned history.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Router wraps the gin engine with ingester supervision.
type Router struct {
	*gin.Engine
	services *walcli.Services
	opts     Options
	demo     *demoState

	ingestMu    sync.Mutex
	ingest      map[string]context.CancelFunc
	sweepCancel context.CancelFunc
}

// NewRouter builds the API over the given services, configured from the
// environment (see OptionsFromEnv).
func NewRouter(services *walcli.Services) *Router {
	return NewRouterWith(services, OptionsFromEnv())
}

// NewRouterWith builds the API over the given services with explicit
// options — for embedding and tests, where the environment must not decide.
func NewRouterWith(services *walcli.Services, opts Options) *Router {
	if os.Getenv("GIN_MODE") == "" {
		gin.SetMode(gin.ReleaseMode)
	}
	if opts.Version == "" {
		opts.Version = Version
	}
	// ValidateListenAddress reports an invalid base path to the operator;
	// one that reaches here anyway is not written into the page.
	if base, err := NormalizeBasePath(opts.BasePath); err == nil {
		opts.BasePath = base
	} else {
		log.Printf("console: ignoring base path: %v", err)
		opts.BasePath = ""
	}
	if opts.DemoMode {
		if opts.DemoTTL <= 0 {
			opts.DemoTTL = 60 * time.Minute
		}
		if opts.DemoWriteLimit <= 0 {
			opts.DemoWriteLimit = 60
		}
		if opts.DemoMaxProjects <= 0 {
			opts.DemoMaxProjects = 200
		}
	}
	r := &Router{
		Engine:   gin.New(),
		services: services,
		opts:     opts,
		ingest:   make(map[string]context.CancelFunc),
	}
	// Forwarding headers are client-controlled unless a known proxy wrote
	// them. Trusting them by default would let any caller pick the address
	// the demo rate limiter keys on.
	if err := r.SetTrustedProxies(trustedProxyList(opts.TrustedProxies)); err != nil {
		log.Printf("api: ignoring invalid trusted proxy list %q: %v", opts.TrustedProxies, err)
		_ = r.SetTrustedProxies(nil)
	}
	r.Use(gin.Recovery())
	if opts.enforcesHost() {
		r.Use(hostGuard(opts.AllowedHosts))
	}
	r.Use(corsMiddleware(opts.CORSOrigins))
	if opts.Token != "" {
		r.Use(authMiddleware(opts.Token))
	}
	if opts.ReadOnly {
		r.Use(readOnlyMiddleware())
	}
	if opts.DemoMode {
		r.demo = &demoState{windows: make(map[string]*writeWindow)}
		r.Use(r.demoGuard())
	}

	r.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	v1 := r.Group("/api/v1")
	{
		v1.GET("/meta", r.meta)
		v1.POST("/events", r.recordEvent)
		v1.GET("/status/ingesters", r.ingesterStatus)

		if opts.DemoMode {
			v1.POST("/demo/session", r.demoSession)
			v1.POST("/demo/scenario", r.demoScenario)
		}

		v1.GET("/projects", r.listProjects)
		v1.POST("/projects", r.createProject)
		v1.DELETE("/projects/:project", r.deleteProject)
		// A client turns /projects/p/branches/.. into /projects/p/ before it
		// sends the request. Without this route the router would redirect that
		// to the one above and delete the project. Names created before ".."
		// was refused can still exist.
		v1.DELETE("/projects/:project/", func(c *gin.Context) {
			abortErr(c, http.StatusNotFound, errors.New(`not found; delete a branch, sandbox or pin named ".." with the argon CLI`))
		})

		v1.GET("/projects/:project/branches", r.listBranches)
		v1.POST("/projects/:project/branches", r.createBranch)
		v1.GET("/projects/:project/branches/:branch", r.getBranch)
		v1.DELETE("/projects/:project/branches/:branch", r.deleteBranch)

		v1.POST("/projects/:project/branches/:branch/checkout", r.checkoutBranch)
		v1.POST("/projects/:project/branches/:branch/release", r.releaseBranch)

		v1.POST("/projects/:project/sandboxes", r.createSandbox)
		v1.GET("/projects/:project/sandboxes", r.listSandboxes)
		v1.DELETE("/projects/:project/sandboxes/:branch", r.discardSandbox)
		v1.POST("/projects/:project/sandboxes/:branch/extend", r.extendSandbox)
		v1.POST("/projects/:project/sandboxes/:branch/keep", r.keepSandbox)

		v1.GET("/projects/:project/branches/:branch/diff", r.diffBranch)
		v1.POST("/projects/:project/branches/:branch/merge-preview", r.mergePreview)
		v1.GET("/merge-plans", r.listMergePlans)
		v1.GET("/merge-plans/:id", r.getMergePlan)
		v1.POST("/merge-plans/:id/apply", r.mergeApply)

		v1.GET("/projects/:project/pins", r.listPins)
		v1.POST("/projects/:project/pins", r.createPin)
		v1.DELETE("/projects/:project/pins/:name", r.deletePin)
		v1.POST("/projects/:project/pins/:name/branches", r.branchFromPin)
		v1.POST("/projects/:project/pins/:name/sandboxes", r.sandboxFromPin)

		v1.POST("/projects/:project/branches/:branch/undo", r.undoRange)
		v1.GET("/projects/:project/branches/:branch/entries", r.listEntries)
		v1.GET("/projects/:project/branches/:branch/time-travel", r.timeTravelInfo)
		v1.GET("/projects/:project/branches/:branch/time-travel/query", r.timeTravelQuery)
		v1.GET("/projects/:project/branches/:branch/snapshots", r.listSnapshots)
		v1.POST("/projects/:project/branches/:branch/snapshots", r.createSnapshot)
	}
	r.mountUI()
	r.superviseLiveBranches()
	sweepCtx, sweepCancel := context.WithCancel(context.Background())
	r.sweepCancel = sweepCancel
	if !opts.ReadOnly && !opts.DemoMode {
		go services.RunSandboxSweeper(sweepCtx)
	}
	if opts.DemoMode {
		r.startDemoSweeper()
	}
	return r
}

// superviseLiveBranches re-attaches an ingester to every branch that was
// checked out when a previous process exited — supervision is in-memory,
// so a restart would otherwise leave live branches capturing nothing.
// Ingestion resumes from the persisted resume token, so writes made while
// unsupervised are caught up (at-least-once), not lost.
func (r *Router) superviseLiveBranches() {
	projects, err := r.services.Projects.ListProjects()
	if err != nil {
		log.Printf("api: cannot list projects to re-attach ingesters: %v", err)
		return
	}
	for _, p := range projects {
		branches, err := r.services.Branches.ListBranches(p.ID)
		if err != nil {
			log.Printf("api: cannot list branches for project %s: %v", p.Name, err)
			continue
		}
		for _, b := range branches {
			if b.IsLive() {
				if err := r.startIngester(b.ID); err != nil {
					log.Printf("api: capture for %s unavailable: %v", b.ID, err)
				}
			}
		}
	}
}

// Shutdown stops every supervised ingester and the demo sweeper, then waits
// for automatic snapshots. Stop/drain HTTP requests before calling it.
func (r *Router) Shutdown() {
	if r.sweepCancel != nil {
		r.sweepCancel()
	}
	if r.demo != nil && r.demo.cancel != nil {
		r.demo.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.services.Ingest.Shutdown(ctx); err != nil {
		log.Printf("api: capture shutdown: %v", err)
	}
	snapshotCtx, snapshotCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer snapshotCancel()
	if err := r.services.WaitAuto(snapshotCtx); err != nil {
		log.Printf("api: snapshot shutdown: %v", err)
		// Cancellation interrupts cooperative storage I/O; give its independent
		// deferred publication-lock cleanup a short grace before process exit.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		if cleanupErr := r.services.WaitAuto(cleanupCtx); cleanupErr != nil {
			log.Printf("api: snapshot cleanup still incomplete: %v", cleanupErr)
		}
	}

}

func (r *Router) startIngester(branchID string, actors ...string) error {
	actor := ""
	if len(actors) > 0 {
		actor = actors[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.services.StartCapture(ctx, branchID, actor); err != nil {
		return err
	}
	r.ingestMu.Lock()
	r.ingest[branchID] = func() { _ = r.stopIngester(branchID) }
	r.ingestMu.Unlock()
	return nil
}

func (r *Router) stopIngester(branchID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.services.Ingest.Stop(ctx, branchID); err != nil {
		return err
	}
	r.ingestMu.Lock()
	defer r.ingestMu.Unlock()
	delete(r.ingest, branchID)
	return nil
}

// --- helpers ---

// sandboxCreateStatus classifies a failed sandbox creation: a taken name is a
// conflict, a deployment that cannot issue credentials is a request this
// server cannot fulfil as asked, and anything else is a server error.
func sandboxCreateStatus(err error) int {
	switch {
	case isInvalidName(err):
		return http.StatusBadRequest
	case errors.Is(err, walcli.ErrBranchExists):
		return http.StatusConflict
	case errors.Is(err, walcli.ErrCredentialUnavailable):
		return http.StatusUnprocessableEntity
	default:
		return http.StatusInternalServerError
	}
}

// isInvalidName reports a create refused for its name: blank, containing '/',
// or "." or "..". This router could never route back to such a resource.
func isInvalidName(err error) bool {
	return errors.Is(err, walcli.ErrBranchNameEmpty) ||
		errors.Is(err, walcli.ErrBranchNameSlash) ||
		errors.Is(err, walcli.ErrBranchNameDot) ||
		errors.Is(err, walcli.ErrProjectNameEmpty) ||
		errors.Is(err, walcli.ErrProjectNameSlash) ||
		errors.Is(err, walcli.ErrProjectNameDot) ||
		errors.Is(err, walcli.ErrPinNameEmpty) ||
		errors.Is(err, walcli.ErrPinNameSlash) ||
		errors.Is(err, walcli.ErrPinNameDot)
}

func abortErr(c *gin.Context, status int, err error) {
	c.JSON(status, gin.H{"error": err.Error()})
}

func (r *Router) resolve(c *gin.Context) (projectID, branchID string, ok bool) {
	project, err := r.services.Projects.GetProjectByName(c.Param("project"))
	if err != nil {
		abortErr(c, http.StatusNotFound, fmt.Errorf("project %q not found", c.Param("project")))
		return "", "", false
	}
	branchName := c.Param("branch")
	if branchName == "" {
		return project.ID, "", true
	}
	branch, err := r.services.Branches.GetBranch(project.ID, branchName)
	if err != nil {
		abortErr(c, http.StatusNotFound, fmt.Errorf("branch %q not found", branchName))
		return "", "", false
	}
	return project.ID, branch.ID, true
}

// --- projects ---

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (r *Router) listProjects(c *gin.Context) {
	projects, err := r.services.Projects.ListProjects()
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"projects": nonNilSlice(projects)})
}

func (r *Router) createProject(c *gin.Context) {
	var body struct {
		Name string `json:"name" binding:"required"`
	}
	if err := bindJSON(c, &body); err != nil {
		abortBindErr(c, err, &body)
		return
	}
	project, err := r.services.Projects.CreateProject(body.Name)
	if err != nil {
		status := http.StatusConflict
		if isInvalidName(err) {
			status = http.StatusBadRequest
		}
		abortErr(c, status, err)
		return
	}
	c.JSON(http.StatusCreated, project)
}

func (r *Router) deleteProject(c *gin.Context) {
	if r.opts.DemoMode {
		abortErr(c, http.StatusForbidden, errors.New("the demo reclaims projects after the session expires"))
		return
	}
	project, err := r.services.Projects.GetProjectByName(c.Param("project"))
	if err == nil {
		err = r.services.Projects.DeleteProject(project.ID)
	}
	switch {
	case err == nil:
		c.Status(http.StatusNoContent)
	case errors.Is(err, walcli.ErrProjectNotFound):
		abortErr(c, http.StatusNotFound, err)
	case errors.Is(err, walcli.ErrProjectDeleteBlocked):
		abortErr(c, http.StatusConflict, err)
	default:
		abortErr(c, http.StatusInternalServerError, err)
	}
}

// --- branches ---

func (r *Router) listBranches(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	branches, err := r.services.Branches.ListBranches(projectID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"branches": nonNilSlice(branches)})
}

func (r *Router) createBranch(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name" binding:"required"`
		From string `json:"from"`
	}
	if err := bindJSON(c, &body); err != nil {
		abortBindErr(c, err, &body)
		return
	}
	if body.From == "" {
		body.From = "main"
	}
	parent, err := r.services.Branches.GetBranch(projectID, body.From)
	if err != nil {
		abortErr(c, http.StatusNotFound, fmt.Errorf("parent branch %q not found", body.From))
		return
	}
	// The fork point is the parent's durable WAL head. A native write may
	// already be acknowledged while capture is behind, so drain before
	// CreateBranch reloads and fixes that head for the child's lifetime.
	if err := r.services.SyncBranch(c.Request.Context(), parent.ID); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	branch, err := r.services.Branches.CreateBranch(projectID, body.Name, parent.ID)
	if err != nil {
		status := http.StatusConflict
		if isInvalidName(err) {
			status = http.StatusBadRequest
		}
		abortErr(c, status, err)
		return
	}
	c.JSON(http.StatusCreated, branch)
}

func (r *Router) getBranch(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	branch, err := r.services.Branches.GetBranchByID(branchID)
	if err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	resp := gin.H{"branch": branch}
	if branch.IsLive() && !r.opts.DemoMode {
		if err := r.startIngester(branchID); err != nil {
			abortErr(c, http.StatusServiceUnavailable, err)
			return
		}
		if branch.SandboxUsername == "" {
			resp["connection_string"] = r.services.BranchConnectionString(branch.PhysicalDB)
		}
	}
	c.JSON(http.StatusOK, resp)
}

func (r *Router) deleteBranch(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	if err := r.services.Sandbox.DeleteBranch(c.Request.Context(), branchID); err != nil {
		abortErr(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

// --- checkout / connection strings ---

func (r *Router) checkoutBranch(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	var capture struct {
		Actor string `json:"actor"`
	}
	if err := bindJSON(c, &capture); err != nil && err != io.EOF {
		abortBindErr(c, err, &capture)
		return
	}
	info, err := r.services.Checkout.Checkout(c.Request.Context(), branchID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	if info.SandboxUsername != "" {
		abortErr(c, http.StatusConflict, walcli.ErrSandboxURIOnce)
		return
	}
	if err := r.startIngester(branchID, capture.Actor); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	response := gin.H{
		"connection_string": r.services.BranchConnectionString(info.PhysicalDB),
		"physical_db":       info.PhysicalDB,
		"lsn":               info.LSN,
	}
	if info.AlreadyLive {
		response["already_checked_out"] = true
	} else {
		response["collections"] = info.Collections
		response["documents"] = info.Documents
		response["indexes"] = info.Indexes
		response["index_notes"] = nonNilSlice(info.IndexNotes)
	}
	c.JSON(http.StatusOK, response)
}

func (r *Router) releaseBranch(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	released, err := r.services.Checkout.ReleaseChecked(c.Request.Context(), branchID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	if !released {
		c.JSON(http.StatusOK, gin.H{"released": false, "message": fmt.Sprintf("branch %s is not checked out; nothing to release", c.Param("branch"))})
		return
	}
	c.JSON(http.StatusOK, gin.H{"released": true})
}

// --- sandboxes ---

func parseOptionalTTLMinutes(v *float64) (time.Duration, error) {
	if v == nil {
		return 0, nil
	}
	return walcli.TTLFromMinutes(*v)
}

func (r *Router) createSandbox(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	var body struct {
		From       string          `json:"from"`
		Name       string          `json:"name"`
		TTLMinutes *float64        `json:"ttl_minutes"`
		Actor      string          `json:"actor"`
		Credential json.RawMessage `json:"credential"`
	}
	if err := bindJSON(c, &body); err != nil && err != io.EOF {
		abortBindErr(c, err, &body)
		return
	}
	ttl, err := parseOptionalTTLMinutes(body.TTLMinutes)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	// Treat only an omitted field or explicit false as opting out. A malformed
	// value must never select the engine's connection string.
	var credential bool
	switch string(body.Credential) {
	case "", "false":
	case "true":
		credential = true
	default:
		abortErr(c, http.StatusBadRequest, fmt.Errorf("credential must be a boolean"))
		return
	}
	from := body.From
	if from == "" {
		from = "main"
	}
	parent, err := r.services.Branches.GetBranch(projectID, from)
	if err != nil {
		abortErr(c, http.StatusNotFound, fmt.Errorf("parent branch %q not found", from))
		return
	}
	if err := r.services.SyncBranch(c.Request.Context(), parent.ID); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	info, uri, err := r.services.CreateSandbox(c.Request.Context(), projectID, parent.ID, body.Name, ttl, credential)
	if err != nil {
		abortErr(c, sandboxCreateStatus(err), err)
		return
	}
	if err := r.startIngester(info.BranchID, body.Actor); err != nil {
		abortErr(c, http.StatusServiceUnavailable, r.services.SandboxCaptureFailure(info, err))
		return
	}
	if credential {
		c.Header("Cache-Control", "no-store")
	}
	c.JSON(http.StatusCreated, gin.H{
		"branch":            info.BranchName,
		"connection_string": uri,
		"expires_at":        info.ExpiresAt,
		"forked_from":       info.ForkedFrom,
		"fork_lsn":          info.ForkLSN,
		"indexes":           info.Indexes,
		"index_notes":       nonNilSlice(info.IndexNotes),
	})
}

// --- pins ---

func (r *Router) listPins(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	pins, err := r.services.Pins.List(projectID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"pins": nonNilSlice(pins)})
}

func (r *Router) createPin(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	var body struct {
		Branch string `json:"branch"`
		Name   string `json:"name" binding:"required"`
		LSN    *int64 `json:"lsn"`
		Note   string `json:"note"`
	}
	if err := bindJSON(c, &body); err != nil {
		abortBindErr(c, err, &body)
		return
	}
	branchName := body.Branch
	if branchName == "" {
		branchName = "main"
	}
	branch, err := r.services.Branches.GetBranch(projectID, branchName)
	if err != nil {
		abortErr(c, http.StatusNotFound, fmt.Errorf("branch %q not found", branchName))
		return
	}
	if err := r.services.SyncBranch(c.Request.Context(), branch.ID); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	if body.LSN == nil {
		// Read again: the sync above may have moved the head.
		branch, err = r.services.Branches.GetBranchByID(branch.ID)
		if err != nil {
			abortErr(c, http.StatusInternalServerError, err)
			return
		}
		body.LSN = &branch.HeadLSN
	}
	pin, err := r.services.Pins.Create(projectID, branch.ID, body.Name, *body.LSN, body.Note)
	if err != nil {
		status := http.StatusConflict
		if isInvalidName(err) {
			status = http.StatusBadRequest
		}
		abortErr(c, status, err)
		return
	}
	c.JSON(http.StatusCreated, pin)
}

func (r *Router) deletePin(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	if err := r.services.Pins.Delete(projectID, c.Param("name")); err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

func (r *Router) branchFromPin(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name" binding:"required"`
	}
	if err := bindJSON(c, &body); err != nil {
		abortBindErr(c, err, &body)
		return
	}
	pin, err := r.services.Pins.Get(projectID, c.Param("name"))
	if err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	branch, err := r.services.Restore.CreateBranchFromPin(projectID, pin.BranchID, body.Name, pin.LSN)
	if err != nil {
		status := http.StatusConflict
		if isInvalidName(err) {
			status = http.StatusBadRequest
		}
		abortErr(c, status, err)
		return
	}
	c.JSON(http.StatusCreated, branch)
}

func (r *Router) sandboxFromPin(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	var body struct {
		Name       string   `json:"name"`
		TTLMinutes *float64 `json:"ttl_minutes"`
		Actor      string   `json:"actor"`
	}
	if err := bindJSON(c, &body); err != nil && err != io.EOF {
		abortBindErr(c, err, &body)
		return
	}
	ttl, err := parseOptionalTTLMinutes(body.TTLMinutes)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	pin, err := r.services.Pins.Get(projectID, c.Param("name"))
	if err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	name := body.Name
	if name == "" {
		suffix := make([]byte, 4)
		if _, err := rand.Read(suffix); err != nil {
			abortErr(c, http.StatusInternalServerError, err)
			return
		}
		name = strings.ReplaceAll(pin.Name, "/", "-") + "-run-" + hex.EncodeToString(suffix)
	}
	branch, err := r.services.Restore.CreateBranchFromPin(projectID, pin.BranchID, name, pin.LSN)
	if err != nil {
		status := http.StatusConflict
		if isInvalidName(err) {
			status = http.StatusBadRequest
		}
		abortErr(c, status, err)
		return
	}
	info, err := r.services.Sandbox.Adopt(c.Request.Context(), branch.ID, ttl)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	if err := r.startIngester(info.BranchID, body.Actor); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"branch":            info.BranchName,
		"connection_string": r.services.BranchConnectionString(info.PhysicalDB),
		"expires_at":        info.ExpiresAt,
		"forked_from":       info.ForkedFrom,
		"fork_lsn":          info.ForkLSN,
		"indexes":           info.Indexes,
		"index_notes":       nonNilSlice(info.IndexNotes),
		"pin":               pin.Name,
	})
}

// --- diff / merge ---

func (r *Router) diffBranch(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	canonical, ok := documentJSONMode(c)
	if !ok {
		return
	}
	if err := r.services.SyncBranchAndParent(c.Request.Context(), branchID); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	plan, err := r.services.Merge.Compute(branchID)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	if canonical {
		data, err := plan.CLIJSON(false)
		if err != nil {
			abortErr(c, http.StatusInternalServerError, err)
			return
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", data)
		return
	}
	writePlanJSON(c, http.StatusOK, walcli.ViewMergePlan(plan, "", false))
}

func (r *Router) mergePreview(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	if err := r.services.SyncBranchAndParent(c.Request.Context(), branchID); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	plan, err := r.services.Merge.Preview(c.Request.Context(), branchID)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	writePlanJSON(c, http.StatusCreated, walcli.ViewMergePlan(plan, c.Param("project"), plan.FollowedDatabase != ""))
}

func (r *Router) mergeApply(c *gin.Context) {
	var body struct {
		Strategy string `json:"strategy"`
	}
	if err := bindJSON(c, &body); err != nil && err != io.EOF {
		abortBindErr(c, err, &body)
		return
	}
	if err := walcli.ValidateMergeStrategy(body.Strategy); err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	planID, err := primitive.ObjectIDFromHex(c.Param("id"))
	if err != nil {
		abortErr(c, http.StatusBadRequest, fmt.Errorf("invalid plan id"))
		return
	}
	plan, err := r.services.Merge.GetPlan(c.Request.Context(), planID)
	if err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	if err := r.services.SyncBranchAndParent(c.Request.Context(), plan.SourceBranchID); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	result, err := r.services.Merge.Apply(c.Request.Context(), planID, body.Strategy)
	if err != nil {
		abortErr(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"applied": result.Applied, "conflicts_resolved": result.ConflictsResolved})
}

// --- undo / time travel / snapshots ---

func (r *Router) undoRange(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	var body struct {
		FromLSN int64  `json:"from_lsn"`
		ToLSN   int64  `json:"to_lsn"`
		Actor   string `json:"actor"`
		DryRun  bool   `json:"dry_run"`
		// MergePlanID undoes exactly the changes that applied merge plan
		// made on this branch, instead of an LSN range.
		MergePlanID string `json:"merge_plan_id"`
	}
	if err := bindJSON(c, &body); err != nil {
		abortBindErr(c, err, &body)
		return
	}
	canonical, ok := documentJSONMode(c)
	if !ok {
		return
	}
	if canonical && !body.DryRun {
		abortErr(c, http.StatusBadRequest, fmt.Errorf("format=ejson is only supported with dry_run"))
		return
	}
	var plan *walcli.UndoPlan
	var err error
	if body.MergePlanID != "" {
		if body.FromLSN != 0 || body.ToLSN != 0 || body.Actor != "" {
			abortErr(c, http.StatusBadRequest, fmt.Errorf("merge_plan_id selects the merge's own changes; it cannot be combined with from_lsn, to_lsn or actor"))
			return
		}
		_, plan, err = r.services.BuildMergeUndoPlan(c.Request.Context(), body.MergePlanID, branchID)
		if errors.Is(err, walcli.ErrMergePlanNotFound) {
			abortErr(c, http.StatusNotFound, err)
			return
		}
	} else {
		if body.FromLSN <= 0 {
			abortErr(c, http.StatusBadRequest, fmt.Errorf("from_lsn (or merge_plan_id) is required"))
			return
		}
		plan, err = r.services.BuildUndoPlan(branchID, body.FromLSN, body.ToLSN, body.Actor)
	}
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	resp := gin.H{
		"from_lsn":      plan.FromLSN,
		"to_lsn":        plan.ToLSN,
		"compensations": len(plan.Compensations),
		"conflicts":     len(plan.Conflicts),
		"unrecoverable": len(plan.Unrecoverable),
		"dry_run":       body.DryRun,
	}
	if body.DryRun {
		view, err := walcli.RESTUndoPlan(plan, canonical)
		if err != nil {
			abortErr(c, http.StatusInternalServerError, err)
			return
		}
		resp["plan"] = view
	} else {
		restored, deleted, err := r.services.ApplyUndoPlan(c.Request.Context(), branchID, plan)
		if err != nil {
			abortErr(c, http.StatusInternalServerError, err)
			return
		}
		resp["restored"] = restored
		resp["deleted"] = deleted
	}
	c.JSON(http.StatusOK, resp)
}

func (r *Router) timeTravelInfo(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	branch, err := r.services.Branches.GetBranchByID(branchID)
	if err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	info, err := r.services.TimeTravel.GetTimeTravelInfo(branch)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	// Keep the original Go field names for clients that predate the snake_case keys.
	c.JSON(http.StatusOK, gin.H{
		"branch_id":     info.BranchID,
		"branch_name":   info.BranchName,
		"earliest_lsn":  info.EarliestLSN,
		"latest_lsn":    info.LatestLSN,
		"earliest_time": info.EarliestTime,
		"latest_time":   info.LatestTime,
		"entry_count":   info.EntryCount,
		"BranchID":      info.BranchID,
		"BranchName":    info.BranchName,
		"EarliestLSN":   info.EarliestLSN,
		"LatestLSN":     info.LatestLSN,
		"EarliestTime":  info.EarliestTime,
		"LatestTime":    info.LatestTime,
		"EntryCount":    info.EntryCount,
	})
}

func (r *Router) listSnapshots(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	snaps, err := r.services.Snapshots.ListSnapshots(c.Request.Context(), branchID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"snapshots": nonNilSlice(snaps)})
}

func (r *Router) createSnapshot(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	if err := r.services.SyncBranch(c.Request.Context(), branchID); err != nil {
		abortErr(c, http.StatusServiceUnavailable, err)
		return
	}
	branch, err := r.services.Branches.GetBranchByID(branchID)
	if err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	snaps, err := r.services.Snapshots.CreateSnapshot(c.Request.Context(), branchID, branch.HeadLSN)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"snapshots": len(snaps), "lsn": branch.HeadLSN})
}
