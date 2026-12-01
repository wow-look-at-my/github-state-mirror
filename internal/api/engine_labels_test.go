package api

import _ "embed"

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The single label, served by the embedded engine. The default body is GitHub's documented `label`
// schema with its url field present, so the drop rule has something to drop.

func defaultLabelUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	writeGitHubJSON(w, map[string]any{
		"id": 208045946, "node_id": "MDU6TGFiZWwyMDgwNDU5NDY=",
		"url":  "https://api.github.com/repos/org1/repo1/labels/" + name,
		"name": name, "color": "f29513", "default": true,
		"description": "Something isn't working",
	})
}

const labelTarget = "/repos/org1/repo1/labels/auto-pr-merge"

func labelEvent(action, name string) map[string]any {
	return map[string]any{
		"action":     action,
		"label":      map[string]any{"name": name, "color": "f29513"},
		"repository": tagsRepo(1),
	}
}

func TestEngineLabel_MissAbsorbHit(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	w1 := do(t, router, authedReq("GET", labelTarget, nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.labelHits))
	assertNoURLKeys(t, w1.Body.Bytes())
	assert.JSONEq(t, testCachedLabel_MissAbsorbHitJson, w1.Body.String())

	w2 := do(t, router, authedReq("GET", labelTarget, nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader))
	assert.Equal(t, w1.Body.String(), w2.Body.String(), "hit and miss must be byte-identical")
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.labelHits), "a hit must not call upstream")
}

// A null description keeps its key: a consumer branches on null vs a string,
// and dropping the field would make the indistinguishable.
func TestEngineLabel_NullDescriptionKeepsItsKey(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.label = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"id":1,"node_id":"L_1","url":"https://api.github.com/l",
			"name":"auto-pr-merge","color":"ededed","default":false,"description":null}`))
	}

	w := do(t, router, authedReq("GET", labelTarget, nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"id":1,"node_id":"L_1","name":"auto-pr-merge",
		"color":"ededed","default":false,"description":null}`, w.Body.String())
	assert.Contains(t, w.Body.String(), `"description":null`)
}

// Every `label` delivery flushes the repo's labels, whatever the action: an
// edit can RENAME (names in delivery). Each requested spelling of a name is
// its own row. The flush is unconditional and repo-wide rather than trying
// to match the name the payload happens to carry.
func TestEngineLabel_EveryLabelEventFlushes(t *testing.T) {
	for _, action := range []string{"created", "edited", "deleted"} {
		t.Run(action, func(t *testing.T) {
			router, _, _, u := respCacheStack(t)

			require.Equal(t, "miss", do(t, router, authedReq("GET", labelTarget, nil)).Header().Get(cacheHeader))
			require.Equal(t, "hit", do(t, router, authedReq("GET", labelTarget, nil)).Header().Get(cacheHeader))

			// A different label name on purpose: the flush grain is the repo.
			postWebhookJSON(t, router, "label", labelEvent(action, "some-other-label"))

			w := do(t, router, authedReq("GET", labelTarget, nil))
			assert.Equal(t, "miss", w.Header().Get(cacheHeader), "a label delivery must flush the repo's labels")
			assert.Equal(t, int32(2), atomic.LoadInt32(&u.labelHits))
		})
	}
}

// A repository event (rename/delete/visibility) flushes repo-wide like every
// other cached route.
func TestEngineLabel_RepositoryEventFlushes(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	require.Equal(t, "miss", do(t, router, authedReq("GET", labelTarget, nil)).Header().Get(cacheHeader))
	postWebhookJSON(t, router, "repository", map[string]any{"action": "privatized", "repository": tagsRepo(2)})

	assert.Equal(t, "miss", do(t, router, authedReq("GET", labelTarget, nil)).Header().Get(cacheHeader))
	assert.Equal(t, int32(2), atomic.LoadInt32(&u.labelHits))
}

// A write through the mirror drops the repo's labels once GitHub accepts it.
// A caller never reads back its own stale label before the delivery lands.
// Every case of a name is a row, so the drop covers the whole repo.
func TestEngineLabel_WriteDropsTheRepositorysLabels(t *testing.T) {
	for _, method := range []string{"PATCH", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			router, _, _, _ := respCacheStack(t)

			for _, target := range []string{labelTarget, "/repos/org1/repo1/labels/Auto-PR-Merge"} {
				require.Equal(t, "miss", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
				require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
			}

			wr := do(t, router, authedReq(method, labelTarget, strings.NewReader(`{"color":"000000"}`)))
			require.Less(t, wr.Code, 300)
			assert.Equal(t, "purge", wr.Header().Get(cacheHeader), "a write is forwarded, never rebuilt")

			for _, target := range []string{labelTarget, "/repos/org1/repo1/labels/Auto-PR-Merge"} {
				w := do(t, router, authedReq("GET", target, nil))
				assert.Equal(t, "miss", w.Header().Get(cacheHeader), "%s must drop %s", method, target)
			}
		})
	}
}

// A shape the engine refuses carries its passthrough header. A path no route
// declares reaches the proxy with no cache header.
func TestEngineLabel_ShapeGuardsPassThrough(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	// A query parameter (the endpoint takes none).
	w := do(t, router, authedReq("GET", labelTarget+"?per_page=1", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "passthrough", w.Header().Get(cacheHeader))

	// A non-default Accept.
	req := authedReq("GET", labelTarget, nil)
	req.Header.Set("Accept", "application/vnd.github.raw")
	w = do(t, router, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "passthrough", w.Header().Get(cacheHeader))

	assert.Equal(t, int32(2), atomic.LoadInt32(&u.labelHits), "both must have reached GitHub")

	// The labels LIST is a different shape and is not claimed by this route.
	wl := do(t, router, authedReq("GET", "/repos/org1/repo1/labels", nil))
	assert.Empty(t, wl.Header().Get(cacheHeader))
}

// A missing label is relayed and not stored, so a label made a moment later
// is served at once.
func TestEngineLabel_AbsentIsNeverStored(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.label = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found","documentation_url":"https://docs.github.com/rest"}`))
	}

	for i := 1; i <= 2; i++ {
		w := do(t, router, authedReq("GET", labelTarget, nil))
		require.Equal(t, http.StatusNotFound, w.Code)
		assert.NotEqual(t, "hit", w.Header().Get(cacheHeader))
		assert.Equal(t, int32(i), atomic.LoadInt32(&u.labelHits))
	}
}

// Rows key the VERBATIM requested name, so label's row can never answer
// for a different name.
func TestEngineLabel_NamesAreDistinctRows(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	first := do(t, router, authedReq("GET", labelTarget, nil))
	require.Equal(t, "miss", first.Header().Get(cacheHeader))

	second := do(t, router, authedReq("GET", "/repos/org1/repo1/labels/merge-conflict", nil))
	require.Equal(t, "miss", second.Header().Get(cacheHeader), "a different name must not hit another label's row")
	assert.Contains(t, second.Body.String(), `"name":"merge-conflict"`)
	assert.Equal(t, int32(2), atomic.LoadInt32(&u.labelHits))
}

//go:embed testdata/test-cached-label-miss-absorb-hit.json
var testCachedLabel_MissAbsorbHitJson string
