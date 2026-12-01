package api

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Actions workflow definitions, served by the embedded engine through the
// real router. The default bodies carry url and badge_url so the drop rule has
// something to drop, and html_url so the kept field is exercised.

const (
	workflowsListTarget  = "/repos/org1/repo1/actions/workflows"
	workflowSingleTarget = workflowsListTarget + "/161335"
	workflowSingleByFile = workflowsListTarget + "/ci.yml"
	workflowsAllowedURLs = "html_url"
)

// trimmedWorkflow is the answer the route must serve: url and badge_url gone,
// html_url kept.
func trimmedWorkflow() map[string]any {
	return map[string]any{
		"id": 161335, "node_id": "MDg6V29ya2Zsb3cxNjEzMzU=", "name": "CI",
		"path": ".github/workflows/ci.yml", "state": "active",
		"created_at": "2026-01-01T10:00:00.000-08:00",
		"updated_at": "2026-01-02T10:00:00.000-08:00",
		"html_url":   "https://github.com/org1/repo1/blob/main/.github/workflows/ci.yml",
	}
}

func workflowObject() map[string]any {
	o := trimmedWorkflow()
	o["url"] = "https://api.github.com/repos/org1/repo1/actions/workflows/161335"
	o["badge_url"] = "https://github.com/org1/repo1/workflows/CI/badge.svg"
	return o
}

func defaultWorkflowsUpstream(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/actions/workflows") {
		writeGitHubJSON(w, map[string]any{
			"total_count": 1, "workflows": []any{workflowObject()},
		})
		return
	}
	writeGitHubJSON(w, workflowObject())
}

func TestEngineWorkflow_MissThenHit(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	w1 := do(t, router, authedReq("GET", workflowSingleTarget, nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assertNoURLKeys(t, w1.Body.Bytes(), workflowsAllowedURLs)
	assert.JSONEq(t, mustJSONString(trimmedWorkflow()), w1.Body.String())

	w2 := do(t, router, authedReq("GET", workflowSingleTarget, nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader))
	assert.Equal(t, w1.Body.String(), w2.Body.String(), "hit and miss must be byte-identical")
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.workflowsHits), "a hit must not call upstream")
}

func TestEngineWorkflowsList_MissThenHit(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	w1 := do(t, router, authedReq("GET", workflowsListTarget, nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assertNoURLKeys(t, w1.Body.Bytes(), workflowsAllowedURLs)
	assert.JSONEq(t, mustJSONString(map[string]any{
		"total_count": 1, "workflows": []any{trimmedWorkflow()},
	}), w1.Body.String())

	w2 := do(t, router, authedReq("GET", workflowsListTarget, nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader))
	assert.Equal(t, w1.Body.String(), w2.Body.String())
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.workflowsHits))
}

// The listing, each page and each id spelling are separate rows. Only the
// listing maps a file name to the numeric id.
func TestEngineWorkflows_GrainsAndSpellingsAreDistinctRows(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	for _, target := range []string{workflowsListTarget, workflowsListTarget + "?page=2", workflowSingleTarget, workflowSingleByFile} {
		require.Equal(t, "miss", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader), target)
	}
	assert.Equal(t, int32(4), atomic.LoadInt32(&u.workflowsHits))

	require.Equal(t, "hit", do(t, router, authedReq("GET", workflowSingleByFile, nil)).Header().Get(cacheHeader))
	assert.Equal(t, int32(4), atomic.LoadInt32(&u.workflowsHits))
}

// A push edits .github/workflows on any branch, so it drops both grains. A
// repository delivery drops them too.
func TestEngineWorkflows_DeliveriesDropBothGrains(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	prime := func() {
		t.Helper()
		require.Equal(t, "miss", do(t, router, authedReq("GET", workflowsListTarget, nil)).Header().Get(cacheHeader))
		require.Equal(t, "miss", do(t, router, authedReq("GET", workflowSingleTarget, nil)).Header().Get(cacheHeader))
		require.Equal(t, "hit", do(t, router, authedReq("GET", workflowSingleTarget, nil)).Header().Get(cacheHeader))
	}

	prime()
	postWebhookJSON(t, router, "push", map[string]any{
		"ref": "refs/heads/feature", "before": shaBase, "after": shaTip,
		"repository": tagsRepo(1), "commits": []any{},
	})
	prime()

	postWebhookJSON(t, router, "repository", map[string]any{"action": "edited", "repository": tagsRepo(2)})
	prime()

	assert.Equal(t, int32(6), atomic.LoadInt32(&u.workflowsHits))
}

// An empty listing is the valid, cacheable "this repo has no workflows".
func TestEngineWorkflowsList_EmptyIsCacheable(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.workflows = func(w http.ResponseWriter, _ *http.Request) {
		writeGitHubJSON(w, map[string]any{"total_count": 0, "workflows": []any{}})
	}

	w1 := do(t, router, authedReq("GET", workflowsListTarget, nil))
	require.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assert.JSONEq(t, `{"total_count":0,"workflows":[]}`, w1.Body.String())

	assert.Equal(t, "hit", do(t, router, authedReq("GET", workflowsListTarget, nil)).Header().Get(cacheHeader))
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.workflowsHits))
}

// A shape the engine refuses carries its passthrough header. A path the spec
// does not match reaches the proxy with no cache header. Each forwards every
// time.
func TestEngineWorkflows_UnmodeledShapesPassThrough(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	for _, tc := range []struct{ target, header string }{
		{workflowsListTarget + "?created=today", "passthrough"},
		{workflowsListTarget + "?page=11", "passthrough"},
		{workflowsListTarget + "?per_page=101", "passthrough"},
		{workflowSingleTarget + "?per_page=1", "passthrough"},
		{workflowsListTarget + "/" + strings.Repeat("a", 256), ""},
		{workflowsListTarget + "/ci%01.yml", ""},
		{workflowSingleTarget + "/runs", ""},
	} {
		for range 2 {
			w := do(t, router, authedReq("GET", tc.target, nil))
			require.Equal(t, http.StatusOK, w.Code, tc.target)
			assert.Equal(t, tc.header, w.Header().Get(cacheHeader), "%s must forward", tc.target)
		}
	}

	req := authedReq("GET", workflowsListTarget, nil)
	req.Header.Set("Accept", "application/vnd.github.raw")
	assert.Equal(t, "passthrough", do(t, router, req).Header().Get(cacheHeader))
	assert.Equal(t, int32(15), atomic.LoadInt32(&u.workflowsHits), "every unmodeled shape forwards to GitHub uncached")
}

// The gh CLI's graduated preview media types do not change the body, so the
// route serves them from the cache like the default Accept.
func TestEngineWorkflow_GHCLIAcceptIsCached(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	for i, want := range []string{"miss", "hit"} {
		req := authedReq("GET", workflowSingleTarget, nil)
		req.Header.Set("Accept", ghCLIAccept)
		w := do(t, router, req)
		require.Equal(t, http.StatusOK, w.Code, "request %d", i)
		assert.Equal(t, want, w.Header().Get(cacheHeader), "request %d", i)
	}
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.workflowsHits))
}

// A deleted workflow is relayed and not stored, so the next read still reaches
// GitHub rather than replaying a hole.
func TestEngineWorkflow_NotFoundIsNeverStored(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.workflows = absentReadmeUpstream

	for i := 1; i <= 2; i++ {
		w := do(t, router, authedReq("GET", workflowSingleTarget, nil))
		require.Equal(t, http.StatusNotFound, w.Code)
		assert.NotEqual(t, "hit", w.Header().Get(cacheHeader))
		assert.Equal(t, int32(i), atomic.LoadInt32(&u.workflowsHits))
	}
}
