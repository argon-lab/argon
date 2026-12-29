// The console read surface and cross-cutting server options. These
// endpoints exist for the web console (and any read-heavy client): they
// expose what the CLI can already show — history, state at an LSN,
// persisted merge plans, the sandbox lifecycle — without adding semantics.

package server

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/argon-lab/argon/v2/pkg/version"
	"github.com/argon-lab/argon/v2/pkg/walcli"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Version shares the embedded release metadata with the CLI. Release builds
// override github.com/argon-lab/argon/v2/pkg/version.Build via -ldflags.
var Version = version.String()

// Options are the cross-cutting server settings. The zero value is an open
// local control plane: same origin, no token, writes allowed.
type Options struct {
	// CORSOrigins is a comma-separated allowlist of browser origins;
	// empty permits same-origin requests; "*" explicitly allows any origin.
	CORSOrigins string
	// Token, when set, requires "Authorization: Bearer <token>" on every
	// endpoint except /health and /api/v1/meta.
	Token string
	// ReadOnly rejects every non-GET request. The web console uses it to
	// serve a look-but-don't-touch instance.
	ReadOnly bool
	// Version is reported by /api/v1/meta.
	Version string
	// AllowedHosts is a comma-separated list of extra hostnames (without
	// port) accepted in the Host header. Loopback names are always
	// accepted; "*" accepts any host. An unauthenticated local control
	// plane rejects every other Host, which is what stops a web page from
	// reaching it through DNS rebinding. Set it when a tunnel or reverse
	// proxy presents the console under another name.
	AllowedHosts string
	// TrustedProxies is a comma-separated list of proxy IPs or CIDR ranges
	// whose X-Forwarded-For header is believed when deriving a client
	// address. Empty trusts none: the client address is the TCP peer.
	TrustedProxies string

	// DemoMode turns the server into an anonymous hosted playground:
	// one ephemeral seeded project per visitor, scoped and rate-limited
	// (see demo.go). The remaining Demo* fields tune it.
	DemoMode        bool
	DemoTTL         time.Duration
	DemoWriteLimit  int // writes per session per minute
	DemoMaxProjects int // concurrent demo projects

	// BasePath is the path prefix a reverse proxy serves the console under,
	// e.g. "/p/acme" (see NormalizeBasePath); empty serves it at the root.
	BasePath string
}

// OptionsFromEnv reads the server options from the environment:
// ARGON_CORS_ORIGINS, ARGON_API_TOKEN, ARGON_READ_ONLY, ARGON_ALLOWED_HOSTS,
// ARGON_TRUSTED_PROXIES, ARGON_DEMO_MODE, ARGON_DEMO_TTL_MINUTES and
// ARGON_CONSOLE_BASE_PATH (an invalid base path is left for
// ValidateListenAddress to report).
func OptionsFromEnv() Options {
	envBool := func(name string) bool {
		switch strings.ToLower(os.Getenv(name)) {
		case "1", "true", "yes":
			return true
		}
		return false
	}
	ttl := 60 * time.Minute
	if v := os.Getenv("ARGON_DEMO_TTL_MINUTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ttl = time.Duration(n) * time.Minute
		}
	}
	return Options{
		CORSOrigins:    os.Getenv("ARGON_CORS_ORIGINS"),
		Token:          os.Getenv("ARGON_API_TOKEN"),
		ReadOnly:       envBool("ARGON_READ_ONLY"),
		Version:        Version,
		AllowedHosts:   os.Getenv("ARGON_ALLOWED_HOSTS"),
		TrustedProxies: os.Getenv("ARGON_TRUSTED_PROXIES"),
		DemoMode:       envBool("ARGON_DEMO_MODE"),
		DemoTTL:        ttl,
		BasePath:       os.Getenv("ARGON_CONSOLE_BASE_PATH"),
	}
}

// --- middleware ---

// enforcesHost reports whether requests must name an accepted Host. A
// control plane with no token and no demo scoping relies on being reachable
// only from this machine; a browser can be tricked into reaching it under an
// attacker's hostname (DNS rebinding), so the hostname is checked. Token and
// demo deployments authenticate or scope every request already and are
// served under arbitrary public names, so they opt in by listing hosts.
func (o Options) enforcesHost() bool {
	return (o.Token == "" && !o.DemoMode) || strings.TrimSpace(o.AllowedHosts) != ""
}

// hostGuard rejects requests whose Host header is neither a loopback name
// nor explicitly allowed. /health stays open for probes.
func hostGuard(allowed string) gin.HandlerFunc {
	allowAny := false
	extra := make(map[string]bool)
	for _, name := range strings.Split(allowed, ",") {
		name = normalizeHostname(name)
		if name == "*" {
			allowAny = true
		}
		if name != "" {
			extra[name] = true
		}
	}
	return func(c *gin.Context) {
		if allowAny || c.Request.URL.Path == "/health" || hostAllowed(c.Request.Host, extra) {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error": fmt.Sprintf("host %q is not allowed for this control plane; open it as localhost or 127.0.0.1, or list the hostname in ARGON_ALLOWED_HOSTS", c.Request.Host),
		})
	}
}

// hostAllowed accepts loopback names and addresses (with any port) plus the
// configured extras.
func hostAllowed(hostport string, extra map[string]bool) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = normalizeHostname(host)
	if host == "" {
		return false
	}
	// Browsers resolve localhost and its subdomains to loopback themselves,
	// so these names cannot be rebound to a remote address.
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return extra[host]
}

func normalizeHostname(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	return strings.TrimSuffix(name, ".")
}

// trustedProxyList parses Options.TrustedProxies. An empty option yields a
// nil list, which makes gin ignore forwarding headers entirely.
func trustedProxyList(option string) []string {
	var proxies []string
	for _, proxy := range strings.Split(option, ",") {
		if proxy = strings.TrimSpace(proxy); proxy != "" {
			proxies = append(proxies, proxy)
		}
	}
	return proxies
}

func corsMiddleware(origins string) gin.HandlerFunc {
	allowAll := origins == "*"
	allowed := make(map[string]bool)
	for _, o := range strings.Split(origins, ",") {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = true
		}
	}
	return func(c *gin.Context) {
		if origin := c.GetHeader("Origin"); origin != "" {
			u, err := url.Parse(origin)
			sameOrigin := err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && u.Host == c.Request.Host && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
			if !allowAll && !allowed[origin] && !sameOrigin {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "origin is not allowed"})
				return
			}
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
			c.Header("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Content-Type, Authorization")
			c.Header("Access-Control-Max-Age", "600")
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}

// ValidateListenAddress prevents accidentally exposing an unauthenticated
// control plane. Anonymous demo is deliberately limited to its HTTP sandbox.
func ValidateListenAddress(addr string, opts Options) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	ip := net.ParseIP(host)
	local := host == "localhost" || (ip != nil && ip.IsLoopback())
	if !local && opts.Token == "" && !opts.DemoMode {
		return fmt.Errorf("public API binding requires ARGON_API_TOKEN (or explicit ARGON_DEMO_MODE); use 127.0.0.1 for local access")
	}
	if _, err := NormalizeBasePath(opts.BasePath); err != nil {
		return err
	}
	return nil
}

func authMiddleware(token string) gin.HandlerFunc {
	want := []byte("Bearer " + token)
	return func(c *gin.Context) {
		// Only the API is guarded: /health stays open for probes, static
		// console assets are public (the data behind them is not), and
		// /meta lets a client discover it must present a token.
		p := c.Request.URL.Path
		if !strings.HasPrefix(p, "/api/") || p == "/api/v1/meta" {
			c.Next()
			return
		}
		if subtle.ConstantTimeCompare([]byte(c.GetHeader("Authorization")), want) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid bearer token"})
			return
		}
		c.Next()
	}
}

func readOnlyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead:
			c.Next()
		default:
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "server is read-only"})
		}
	}
}

// --- helpers ---

func intQuery(c *gin.Context, name string, def int64) (int64, error) {
	v := c.Query(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q", name, v)
	}
	return n, nil
}

// --- meta / status ---

func (r *Router) meta(c *gin.Context) {
	resp := gin.H{
		"version":            r.opts.Version,
		"read_only":          r.opts.ReadOnly,
		"native_connections": !r.opts.DemoMode,
		"actor_scope":        "branch",
		"ddl_capture":        false,
	}
	if r.opts.DemoMode {
		resp["demo"] = true
		resp["demo_ttl_minutes"] = int(r.opts.DemoTTL / time.Minute)
	}
	c.JSON(http.StatusOK, resp)
}

func (r *Router) ingesterStatus(c *gin.Context) {
	statuses := r.services.Ingest.Statuses()
	ids := make([]string, 0, len(statuses))
	for _, status := range statuses {
		if status.State == "running" {
			ids = append(ids, status.BranchID)
		}
	}
	sort.Strings(ids)
	c.JSON(http.StatusOK, gin.H{"ingesters": ids, "count": len(ids), "capture": statuses})
}

// --- history ---

func (r *Router) listEntries(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	filter := bson.M{"branch_id": branchID}
	lsnRange := bson.M{}
	fromLSN, err := intQuery(c, "from_lsn", 0)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	if fromLSN > 0 {
		lsnRange["$gte"] = fromLSN
	}
	toLSN, err := intQuery(c, "to_lsn", 0)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	if toLSN > 0 {
		lsnRange["$lte"] = toLSN
	}
	if len(lsnRange) > 0 {
		filter["lsn"] = lsnRange
	}
	if actor := c.Query("actor"); actor != "" {
		filter["actor"] = actor
	}
	if collection := c.Query("collection"); collection != "" {
		filter["collection"] = collection
	}

	limit, err := intQuery(c, "limit", 50)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	if limit < 1 || limit > 500 {
		limit = 500
	}
	order := -1 // newest first: the timeline reads backwards
	if c.Query("order") == "asc" {
		order = 1
	}

	// One extra row answers "is there another page" without a count.
	opts := options.Find().
		SetSort(bson.D{{Key: "lsn", Value: order}}).
		SetLimit(limit + 1)
	entries, err := r.services.WAL.GetEntries(filter, opts)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	hasMore := false
	if int64(len(entries)) > limit {
		hasMore = true
		entries = entries[:limit]
	}
	c.JSON(http.StatusOK, gin.H{"entries": nonNilSlice(entries), "has_more": hasMore})
}

// documentJSONMode opts only document reads into a different wire format.
func documentJSONMode(c *gin.Context) (canonical, ok bool) {
	switch c.Query("format") {
	case "", "json":
		return false, true
	case "ejson":
		return true, true
	default:
		abortErr(c, http.StatusBadRequest, fmt.Errorf("invalid format: use json or ejson"))
		return false, false
	}
}

// --- time travel reads ---

func (r *Router) timeTravelQuery(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	canonical, ok := documentJSONMode(c)
	if !ok {
		return
	}
	branch, err := r.services.Branches.GetBranchByID(branchID)
	if err != nil {
		abortErr(c, http.StatusNotFound, err)
		return
	}
	lsn, err := intQuery(c, "lsn", branch.HeadLSN)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}

	collection := c.Query("collection")
	if collection == "" {
		// No collection: a summary of the branch at that LSN.
		state, err := r.services.TimeTravel.GetBranchStateAtLSN(branch, lsn)
		if err != nil {
			abortErr(c, http.StatusBadRequest, err)
			return
		}
		counts := make(map[string]int, len(state))
		for name, docs := range state {
			counts[name] = len(docs)
		}
		c.JSON(http.StatusOK, gin.H{"lsn": lsn, "collections": counts})
		return
	}

	docsByID, err := r.services.TimeTravel.MaterializeAtLSN(branch, collection, lsn)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	skip, err := intQuery(c, "skip", 0)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	limit, err := intQuery(c, "limit", 50)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	documents, total, err := r.services.TimeTravel.PageDocuments(docsByID, skip, limit)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	response := gin.H{"lsn": lsn, "collection": collection, "total": total}
	if !canonical {
		for i, doc := range documents {
			documents[i] = walcli.PlainDocument(doc)
		}
		response["documents"] = documents
		c.JSON(http.StatusOK, response)
		return
	}
	encoded := make([]json.RawMessage, 0, len(documents))
	var paths []string
	for i, doc := range documents {
		value, markers, err := walcli.CanonicalDocumentJSON(doc, "documents", strconv.Itoa(i))
		if err != nil {
			abortErr(c, http.StatusInternalServerError, err)
			return
		}
		encoded = append(encoded, value)
		paths = append(paths, markers...)
	}
	response["documents"] = encoded
	if len(paths) > 0 {
		response["literal_dollar_paths"] = paths
	}
	// Marshal before committing the status so errors cannot produce an empty 200.
	data, err := json.Marshal(response)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, fmt.Errorf("encode time travel response: %w", err))
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", data)
}

// --- merge plans (read side) ---

func writePlanJSON(c *gin.Context, status int, view any) {
	data, err := json.Marshal(view)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, fmt.Errorf("cannot encode merge plan for REST (%w). Inspect it with argon merge list --output json -p <project>", err))
		return
	}
	c.Data(status, "application/json; charset=utf-8", data)
}

func (r *Router) listMergePlans(c *gin.Context) {
	name := c.Query("project")
	if name == "" {
		abortErr(c, http.StatusBadRequest, fmt.Errorf("project query parameter is required"))
		return
	}
	project, err := r.services.Projects.GetProjectByName(name)
	if err != nil {
		abortErr(c, http.StatusNotFound, fmt.Errorf("project %q not found", name))
		return
	}
	plans, err := r.services.Merge.ListPlans(c.Request.Context(), project.ID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	followed, err := r.services.FollowedMergeTargets(c.Request.Context(), project.ID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	views := make([]walcli.MergePlanView, 0, len(plans))
	for _, plan := range plans {
		views = append(views, walcli.ViewMergePlan(plan, name, followed[plan.TargetBranchID] != ""))
	}
	writePlanJSON(c, http.StatusOK, gin.H{"plans": views})
}

func (r *Router) getMergePlan(c *gin.Context) {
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
	followed, err := r.services.FollowedMergeTargets(c.Request.Context(), plan.ProjectID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	project := ""
	if followed[plan.TargetBranchID] != "" {
		p, err := r.services.Projects.GetProject(plan.ProjectID)
		if err == nil {
			project = p.Name
		}
	}
	writePlanJSON(c, http.StatusOK, walcli.ViewMergePlan(plan, project, followed[plan.TargetBranchID] != ""))
}

// --- sandbox lifecycle (beyond create) ---

func (r *Router) listSandboxes(c *gin.Context) {
	projectID, _, ok := r.resolve(c)
	if !ok {
		return
	}
	boxes, err := r.services.Sandbox.ListSandboxes(c.Request.Context(), projectID)
	if err != nil {
		abortErr(c, http.StatusInternalServerError, err)
		return
	}
	items := make([]gin.H, 0, len(boxes))
	for _, b := range boxes {
		item := gin.H{"branch": b}
		if own, err := b.OwnDatabase(); b.IsLive() && !r.opts.DemoMode && err == nil {
			// A sandbox whose capture cannot run stays in the list, so that it
			// can be seen and discarded, but without a connection string:
			// writes to it would not be captured.
			if err := r.startIngester(b.ID); err != nil {
				item["capture_error"] = err.Error()
			} else if b.SandboxUsername == "" {
				item["connection_string"] = r.services.BranchConnectionString(own)
			}
		}
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"sandboxes": items})
}

func (r *Router) discardSandbox(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	if err := r.services.Sandbox.Discard(c.Request.Context(), branchID); err != nil {
		abortErr(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"discarded": true})
}

func (r *Router) extendSandbox(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	var body struct {
		TTLMinutes float64 `json:"ttl_minutes" binding:"required"`
	}
	if err := bindJSON(c, &body); err != nil {
		abortBindErr(c, err, &body)
		return
	}
	ttl, err := walcli.TTLFromMinutes(body.TTLMinutes)
	if err != nil {
		abortErr(c, http.StatusBadRequest, err)
		return
	}
	expires, err := r.services.Sandbox.Extend(c.Request.Context(), branchID, ttl)
	if err != nil {
		abortErr(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"expires_at": expires})
}

func (r *Router) keepSandbox(c *gin.Context) {
	_, branchID, ok := r.resolve(c)
	if !ok {
		return
	}
	if err := r.services.Sandbox.Keep(c.Request.Context(), branchID); err != nil {
		abortErr(c, http.StatusConflict, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"kept": true})
}
