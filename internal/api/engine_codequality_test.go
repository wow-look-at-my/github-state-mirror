package api

import _ "embed"

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Code Quality setup route tests. The response body mirrors GitHub's
// documented `code-quality-setup` schema (OpenAPI, public preview), including
// its official example's null runner_label.

func defaultCodeQualityUpstream(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write([]byte(defaultCodeQualityUpstreamJson))
}

const codeQualityTarget = "/repos/org1/repo1/code-quality/setup"

func TestEngineCodeQualitySetup_MissAbsorbHit(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	w1 := do(t, router, authedReq("GET", codeQualityTarget, nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.codeQualityHits))
	assertNoURLKeys(t, w1.Body.Bytes())
	// Every documented field, with the nullables keyed rather than dropped.
	assert.JSONEq(t, testCachedCodeQualitySetup_MissAbsorbHitJson, w1.Body.String())

	w2 := do(t, router, authedReq("GET", codeQualityTarget, nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader))
	assert.Equal(t, w1.Body.String(), w2.Body.String(), "hit and miss must be byte-identical")
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.codeQualityHits), "a hit must not call upstream")
}

// The not-configured answer is a real, cacheable verdict — it is exactly what
// a fleet enrolment sweep is asking for.
func TestEngineCodeQualitySetup_NotConfiguredIsCacheable(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.codeQuality = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"state":"not-configured","languages":[],"runner_type":null,
			"runner_label":null,"updated_at":null,"schedule":null,"ai_findings_option":null}`))
	}

	w := do(t, router, authedReq("GET", codeQualityTarget, nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"state":"not-configured","languages":[],"runner_type":null,
		"runner_label":null,"updated_at":null,"schedule":null,"ai_findings_option":null}`, w.Body.String())
	assert.Equal(t, "hit", do(t, router, authedReq("GET", codeQualityTarget, nil)).Header().Get(cacheHeader))
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.codeQualityHits))
}

// A write is the ONLY change signal the mirror can see, so proxying must drop
// the row. Otherwise a caller reads its own stale config for the TTL. Every
// write spelling counts: a method that only proxies is a silent staleness hole.
func TestEngineCodeQualitySetup_ProxiedWriteFlushes(t *testing.T) {
	for _, method := range []string{"PATCH", "PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			router, _, _, u := respCacheStack(t)

			do(t, router, authedReq("GET", codeQualityTarget, nil))
			require.Equal(t, "hit", do(t, router, authedReq("GET", codeQualityTarget, nil)).Header().Get(cacheHeader))
			require.Equal(t, int32(1), atomic.LoadInt32(&u.codeQualityHits))

			req := authedReq(method, codeQualityTarget, strings.NewReader(`{"state":"not-configured"}`))
			wp := do(t, router, req)
			require.Less(t, wp.Code, 500)
			assert.Equal(t, "purge", wp.Header().Get(cacheHeader), "a write is proxied, never served from cache")

			assert.Equal(t, "miss", do(t, router, authedReq("GET", codeQualityTarget, nil)).Header().Get(cacheHeader),
				"a proxied write must flush the row")
		})
	}
}

// A repository event (rename/visibility/delete) flushes it repo-wide.
func TestEngineCodeQualitySetup_RepositoryEventFlushes(t *testing.T) {
	router, _, _, _ := respCacheStack(t)

	do(t, router, authedReq("GET", codeQualityTarget, nil))
	require.Equal(t, "hit", do(t, router, authedReq("GET", codeQualityTarget, nil)).Header().Get(cacheHeader))

	postWebhookJSON(t, router, "repository", map[string]any{"action": "edited", "repository": tagsRepo(1)})

	assert.Equal(t, "miss", do(t, router, authedReq("GET", codeQualityTarget, nil)).Header().Get(cacheHeader))
}

// The engine remembers it for that token for the deny window, and never
// stores it as the repository's answer.
func TestEngineCodeQualitySetup_ForbiddenIsTheCallersOwnRefusal(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.codeQuality = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Code Quality is not available for this repository"}`))
	}

	for range 2 {
		w := do(t, router, authedReq("GET", codeQualityTarget, nil))
		require.Equal(t, http.StatusForbidden, w.Code)
		assert.NotEqual(t, "hit", w.Header().Get(cacheHeader))
	}
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.codeQualityHits), "the token's refusal is remembered for the deny window")
}

func TestEngineCodeQualitySetup_NotFoundRelayedUnstored(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.codeQuality = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}

	for i := 1; i <= 2; i++ {
		w := do(t, router, authedReq("GET", codeQualityTarget, nil))
		require.Equal(t, http.StatusNotFound, w.Code)
		assert.NotEqual(t, "hit", w.Header().Get(cacheHeader))
		assert.Equal(t, int32(i), atomic.LoadInt32(&u.codeQualityHits))
	}
}

func TestEngineCodeQualitySetup_ShapeGuardsPassThrough(t *testing.T) {
	router, _, _, _ := respCacheStack(t)

	w := do(t, router, authedReq("GET", codeQualityTarget+"?x=1", nil))
	assert.Equal(t, "passthrough", w.Header().Get(cacheHeader), "the endpoint takes no parameters, so any is unmodeled")

	req := httptest.NewRequest("GET", codeQualityTarget, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Accept", "application/vnd.github.raw")
	assert.Equal(t, "passthrough", do(t, router, req).Header().Get(cacheHeader))
}

//go:embed testdata/default-code-quality-upstream.json
var defaultCodeQualityUpstreamJson string

//go:embed testdata/test-cached-code-quality-setup-miss-absorb-hit.json
var testCachedCodeQualitySetup_MissAbsorbHitJson string
