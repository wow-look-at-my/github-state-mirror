package api

import _ "embed"

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wow-look-at-my/github-state-mirror/internal/ghdata"
)

// Git-ref route tests (GET /repos/{owner}/{repo}/git/ref/{ref...}); the
// shared fake upstream (respCacheUpstream) lives in respcache_test.go.

// defaultGitRefUpstream answers with a GitHub-shaped ref object full of URL
// fields, so the tests can prove the rebuild drops them.
func defaultGitRefUpstream(w http.ResponseWriter, r *http.Request) {
	ref := strings.TrimPrefix(r.URL.Path, "/repos/org1/repo1/git/ref/")
	writeGitHubJSON(w, map[string]any{
		"ref":     "refs/" + strings.TrimPrefix(ref, "refs/"),
		"node_id": "REF_kwAE",
		"url":     "https://api.github.com/repos/org1/repo1/git/refs/" + ref,
		"object": map[string]any{
			"sha": shaTip, "type": "commit",
			"url": "https://api.github.com/repos/org1/repo1/git/commits/" + shaTip,
		},
	})
}

// The core flow: fetch + absorb (miss), then serve the byte-identical stored
// doc (hit, upstream calls), with every URL field dropped.
func TestCachedGitRef_MissAbsorbHit(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"

	w1 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.gitRefHits))
	assertNoURLKeys(t, w1.Body.Bytes())
	assert.JSONEq(t, mustJSONString(map[string]any{
		"ref": "refs/heads/main", "node_id": "REF_kwAE",
		"object": map[string]any{"sha": shaTip, "type": "commit"},
	}), w1.Body.String())

	w2 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader))
	assert.Equal(t, w1.Body.String(), w2.Body.String(), "hit and miss must be byte-identical")
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.gitRefHits), "a hit must not call upstream")
}

// A branch name with slashes must survive the greedy wildcard intact — the
// whole reason this route is not a single-segment {ref} parameter.
func TestCachedGitRef_SlashedBranchName(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/claude/some/deep-branch"

	w1 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assert.Contains(t, w1.Body.String(), "refs/heads/claude/some/deep-branch")

	w2 := do(t, router, authedReq("GET", target, nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader))
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.gitRefHits))
}

// Octokit escapes the ref parameter, so the slash arrives as %2F. chi routes
// on RawPath, so the wildcard holds the escaped form.
func TestCachedGitRef_EscapedSlash(t *testing.T) {
	router, _, _, u := respCacheStack(t)

	w1 := do(t, router, authedReq("GET", "/repos/org1/repo1/git/ref/heads%2Fmain", nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))

	w2 := do(t, router, authedReq("GET", "/repos/org1/repo1/git/ref/heads/main", nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader), "both spellings name the same ref")
	assert.Equal(t, w1.Body.String(), w2.Body.String())
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.gitRefHits))
}

// A ref name the caller escaped, such as "v1#latest", is a real name to look up.
func TestCachedGitRef_EscapedHash(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/tags%2Fv1%23latest"

	w1 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	w2 := do(t, router, authedReq("GET", target, nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader))
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.gitRefHits))
}

// A push APPLIES its own tip to every spelling of the ref, at upstream cost.
func TestCachedGitRef_PushAppliesTipToEverySpelling(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	spellings := []string{
		"/repos/org1/repo1/git/ref/heads/main",
		"/repos/org1/repo1/git/ref/refs/heads/main",
	}
	fetched := map[string]string{}
	for _, target := range spellings {
		do(t, router, authedReq("GET", target, nil))
		w := do(t, router, authedReq("GET", target, nil))
		require.Equal(t, "hit", w.Header().Get(cacheHeader))
		fetched[target] = w.Body.String()
	}
	before := atomic.LoadInt32(&u.gitRefHits)

	// The fake upstream answers shaTip, so pushing shaCommit proves the served
	// sha came from the PAYLOAD and not from a refetch.
	postWebhookJSON(t, router, "push", map[string]any{
		"ref": "refs/heads/main", "after": shaCommit, "repository": fixtureRepo(),
	})

	for _, target := range spellings {
		w := do(t, router, authedReq("GET", target, nil))
		assert.Equal(t, "hit", w.Header().Get(cacheHeader), "the applied tip must serve from cache: %s", target)
		assert.Contains(t, w.Body.String(), shaCommit, "%s must serve the pushed tip", target)
		assert.NotContains(t, w.Body.String(), shaTip, "%s must not still serve the pre-push tip", target)
		// Byte-identical to the fetched answer but for the sha.
		assert.Equal(t, strings.Replace(fetched[target], shaTip, shaCommit, 1), w.Body.String(),
			"an applied tip must be byte-indistinguishable from a fetched one: %s", target)
	}
	assert.Equal(t, before, atomic.LoadInt32(&u.gitRefHits),
		"applying the payload's own tip must cost no upstream calls")
}

// A DELETION states no tip, so the row must go: invalidation where the payload cannot answer.
func TestCachedGitRef_PushDeletionFlushes(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"
	do(t, router, authedReq("GET", target, nil))
	require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	before := atomic.LoadInt32(&u.gitRefHits)

	postWebhook(t, router, "push", testCachedGitRef_PushDeletionFlushesJson)

	assert.Equal(t, "miss", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader),
		"a deletion carries no tip to apply, so the row must be dropped")
	assert.Equal(t, before+1, atomic.LoadInt32(&u.gitRefHits))
}

// GitHub sends `delete` for a vanished ref, and a push does not always come
// with it. On its own the delete must still stop the ref being served, or a
// branch that no longer exists answers. From cache for the rest of its TTL.
func TestCachedGitRef_DeleteEventFlushesWithoutAPush(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"
	do(t, router, authedReq("GET", target, nil))
	require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	before := atomic.LoadInt32(&u.gitRefHits)

	// The short ref name and ref_type are how a delete states its subject.
	postWebhookJSON(t, router, "delete", map[string]any{
		"ref": "main", "ref_type": "branch", "repository": fixtureRepo(),
	})

	assert.Equal(t, "miss", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader),
		"a delete carries no tip, so every answer naming the ref must be dropped")
	assert.Equal(t, before+1, atomic.LoadInt32(&u.gitRefHits))
}

// A tag's lifecycle must not disturb a branch of the same name: different
// refs, keyed differently.
func TestCachedGitRef_TagDeleteLeavesTheBranch(t *testing.T) {
	router, _, _, _ := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"

	do(t, router, authedReq("GET", target, nil))
	postWebhookJSON(t, router, "delete", map[string]any{
		"ref": "main", "ref_type": "tag", "repository": fixtureRepo(),
	})

	assert.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader),
		"deleting tag main must not flush branch main")
}

// A push to a DIFFERENT branch must not flush this: the whole point of
// keying per ref rather than per repo.
func TestCachedGitRef_OtherBranchPushKeepsHit(t *testing.T) {
	router, _, _, _ := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"

	do(t, router, authedReq("GET", target, nil))
	postWebhookJSON(t, router, "push", map[string]any{
		"ref": "refs/heads/other", "after": shaMid, "repository": fixtureRepo(),
	})

	w := do(t, router, authedReq("GET", target, nil))
	assert.Equal(t, "hit", w.Header().Get(cacheHeader), "an unrelated branch's push must not flush this ref")
}

// The absent-ref VERDICT is absorbed (deleted heads are re-polled
// forever) and cleared by the push that recreates the ref.
func TestCachedGitRef_AbsentVerdictCachedThenClearedByCreate(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.gitRef = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found","documentation_url":"https://docs.github.com/rest"}`))
	}
	target := "/repos/org1/repo1/git/ref/heads/gone"

	w1 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusNotFound, w1.Code)
	assert.Equal(t, "miss", w1.Header().Get(cacheHeader))
	assertNoURLKeys(t, w1.Body.Bytes(), "documentation_url")
	assert.JSONEq(t, `{"message":"Not Found","status":"404"}`, w1.Body.String())

	w2 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusNotFound, w2.Code)
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader), "the absent-ref verdict must be replayed")
	assert.Equal(t, int32(1), atomic.LoadInt32(&u.gitRefHits))

	// The branch is created: the push carrying that ref must drop the verdict.
	u.gitRef = defaultGitRefUpstream
	postWebhookJSON(t, router, "push", map[string]any{
		"ref": "refs/heads/gone", "after": shaTip, "repository": fixtureRepo(),
	})

	w3 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w3.Code, "the verdict must not outlive the ref's creation")
	assert.Equal(t, "miss", w3.Header().Get(cacheHeader))
}

// A user holds tokens, and only one can read the private repo.
func TestCachedGitRef_TokenThatCannotReadTheRepoStoresNoVerdict(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	const blindToken = "blind-token-of-the-same-user"
	u.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+blindToken {
			return false
		}
		if r.URL.Path == "/user" {
			writeGitHubJSON(w, map[string]any{"login": testUserLogin, "id": testUserID})
			return true
		}
		w.WriteHeader(http.StatusNotFound)
		writeGitHubJSON(w, map[string]any{"message": "Not Found"})
		return true
	}
	target := "/repos/org1/repo1/git/ref/heads/main"

	// The token that reads the repo earns the user's grant.
	seeing := do(t, router, authedReq("GET", "/repos/org1/repo1/git/ref/heads/other", nil))
	require.Equal(t, http.StatusOK, seeing.Code)

	blind := httptest.NewRequest("GET", target, nil)
	blind.Header.Set("Authorization", "Bearer "+blindToken)
	w1 := do(t, router, blind)
	require.Equal(t, http.StatusNotFound, w1.Code)

	w2 := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w2.Code, "the blind token's 404 must not answer for the ref")
	assert.Equal(t, "miss", w2.Header().Get(cacheHeader))

	// The row the seeing token stored is private data. The blind token never reads it.
	blindAgain := httptest.NewRequest("GET", target, nil)
	blindAgain.Header.Set("Authorization", "Bearer "+blindToken)
	w3 := do(t, router, blindAgain)
	require.Equal(t, http.StatusNotFound, w3.Code, "a grant the user earned through another token must not reveal the repo")
	assert.NotContains(t, w3.Body.String(), shaTip)
}

// A stored absent-ref verdict loses to an open pull request whose head is that
// branch: the mirror asks GitHub again instead of replaying "Not Found".
func TestCachedGitRef_AbsentVerdictContradictedByAnOpenPRHead(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.gitRef = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		writeGitHubJSON(w, map[string]any{"message": "Not Found"})
	}
	target := "/repos/org1/repo1/git/ref/heads/feature"
	require.Equal(t, http.StatusNotFound, do(t, router, authedReq("GET", target, nil)).Code)
	stored := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, "hit", stored.Header().Get(cacheHeader), "the verdict is stored")

	// A view of the open pull request arrives. Its payload names the head branch and no ref event.
	postWebhookJSON(t, router, "pull_request", map[string]any{
		"action": "edited", "number": 7, "repository": fixtureRepo(),
		"pull_request": map[string]any{
			"number": 7, "node_id": "PR_kwAE", "state": "open", "title": "t", "html_url": "u",
			"base": map[string]any{"ref": "main", "sha": shaTip, "repo": map[string]any{"name": "repo1", "owner": map[string]any{"login": "org1"}}},
			"head": map[string]any{"ref": "feature", "sha": shaMid, "repo": map[string]any{"full_name": "org1/repo1"}},
		},
	})
	u.gitRef = defaultGitRefUpstream

	w := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w.Code, "an open pull request on the branch contradicts the verdict")
	assert.Equal(t, "miss", w.Header().Get(cacheHeader))
	assert.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
}

// GitHub still answers "Not Found" after the refetch. The same view of the
// pull request then buys no second refetch.
func TestCachedGitRef_OnePRViewBuysOneRefetchOfAnAbsentVerdict(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	u.gitRef = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		writeGitHubJSON(w, map[string]any{"message": "Not Found"})
	}
	target := "/repos/org1/repo1/git/ref/heads/feature"
	openPRWithBase(t, router, 7, "main", shaTip, shaMid)
	do(t, router, authedReq("GET", target, nil))
	do(t, router, authedReq("GET", target, nil))
	before := atomic.LoadInt32(&u.gitRefHits)

	w := do(t, router, authedReq("GET", target, nil))
	assert.Equal(t, "hit", w.Header().Get(cacheHeader))
	assert.Equal(t, before, atomic.LoadInt32(&u.gitRefHits), "settled evidence must not refetch on every read")
}

// Shape guards: a partial ref, any query parameter, and a non-default Accept all pass through.
func TestCachedGitRef_ShapeGuardsPassThrough(t *testing.T) {
	router, _, _, _ := respCacheStack(t)

	for _, tc := range []struct {
		name   string
		target string
		accept string
	}{
		{"partial ref answers an array", "/repos/org1/repo1/git/ref/heads", ""},
		{"unqualified ref", "/repos/org1/repo1/git/ref/main", ""},
		{"unknown ref namespace", "/repos/org1/repo1/git/ref/pull/7/head", ""},
		{"query parameter", "/repos/org1/repo1/git/ref/heads/main?per_page=1", ""},
		{"non-default accept", "/repos/org1/repo1/git/ref/heads/main", "application/vnd.github.raw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := authedReq("GET", tc.target, nil)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			w := do(t, router, req)
			assert.Empty(t, w.Header().Get(cacheHeader), "must be forwarded, not served from the cache")
		})
	}
}

func TestGitRefCacheable(t *testing.T) {
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"heads/main", true},
		{"refs/heads/main", true},
		{"heads/claude/a/b", true},
		{"tags/v1.2.3", true},
		{"refs/tags/v1", true},
		{"heads", false},
		{"heads/", false},
		{"main", false},
		{"", false},
		{"pull/7/head", false},
		{"refs/pull/7/head", false},
	} {
		assert.Equal(t, tc.want, gitRefCacheable(tc.ref), "ref %q", tc.ref)
	}
}

// ---- stale-tip repair (docs/cache/stale-tip-repair.md) ----

// openPRWithBase delivers an OPEN PR whose base names `branch` at `baseSHA` --
// the, independently-absorbed answer about where that branch is.
func openPRWithBase(t *testing.T, router http.Handler, number int, branch, baseSHA, headSHA string) {
	t.Helper()
	postWebhookJSON(t, router, "pull_request", map[string]any{
		"action": "synchronize", "number": number, "repository": fixtureRepo(),
		"pull_request": map[string]any{
			"number": number, "node_id": "PR_kwAE", "state": "open", "title": "t", "html_url": "u",
			"base": map[string]any{"ref": branch, "sha": baseSHA, "repo": map[string]any{"name": "repo1", "owner": map[string]any{"login": "org1"}}},
			"head": map[string]any{"ref": "feature", "sha": headSHA},
		},
	})
}

// seedRefRow stores a ref answer as if fetched `ago`, avoiding a same- sleep to order evidence.
func seedRefRow(t *testing.T, store *ghdata.Store, ref, sha string, ago time.Duration) {
	t.Helper()
	doc, err := marshalTrimmed(gitRefJSON{
		Ref: "refs/" + strings.TrimPrefix(ref, "refs/"), NodeID: "REF_kwAE",
		Object: gitRefObjJSON{SHA: sha, Type: "commit"},
	})
	require.NoError(t, err)
	require.NoError(t, store.PutCachedGitRef(context.Background(), ghdata.CachedGitRef{
		Owner: "org1", Repo: "repo1", Ref: ref, Status: http.StatusOK, Doc: string(doc),
	}, time.Now().Add(-ago), gitRefCacheTTL))
}

// The mirror refetches, unprompted, a tip its own PR rows contradict rather than picking a side.
func TestCachedGitRef_ContradictingPRBaseIsRefetchedNotServed(t *testing.T) {
	router, store, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"

	// A row fetched a minute ago, from before the branch moved.
	seedRefRow(t, store, "heads/main", shaTip, time.Minute)
	require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	before := atomic.LoadInt32(&u.gitRefHits)

	// The branch moved and the push delivery never arrived -- but a PR based on
	// it did, naming the new tip.
	u.gitRef = func(w http.ResponseWriter, _ *http.Request) {
		writeGitHubJSON(w, map[string]any{
			"ref": "refs/heads/main", "node_id": "REF_kwAE",
			"object": map[string]any{"sha": shaCommit, "type": "commit"},
		})
	}
	openPRWithBase(t, router, 10, "main", shaCommit, shaMid)

	w := do(t, router, authedReq("GET", target, nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "miss", w.Header().Get(cacheHeader), "a contradicted row must not be served")
	assert.Contains(t, w.Body.String(), shaCommit)
	assert.Equal(t, before+1, atomic.LoadInt32(&u.gitRefHits))

	w2 := do(t, router, authedReq("GET", target, nil))
	assert.Equal(t, "hit", w2.Header().Get(cacheHeader), "the refetched row settles it")
	assert.Contains(t, w2.Body.String(), shaCommit)
	assert.Equal(t, before+1, atomic.LoadInt32(&u.gitRefHits))
}

// A lagging PR base.sha costs exactly refetch; re-absorbing the same lag is not new evidence.
func TestCachedGitRef_LaggingPRBaseCostsOneRefetchNotEvery(t *testing.T) {
	router, store, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"
	seedRefRow(t, store, "heads/main", shaTip, time.Minute)
	require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	before := atomic.LoadInt32(&u.gitRefHits)

	// Upstream keeps answering shaTip: the ref row was right, the PR's base.sha lags.
	openPRWithBase(t, router, 11, "main", shaMid, shaCommit)
	assert.Equal(t, "miss", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader), "the first disagreement is worth one question")
	assert.Equal(t, before+1, atomic.LoadInt32(&u.gitRefHits))

	for i := 0; i < 3; i++ {
		openPRWithBase(t, router, 11, "main", shaMid, shaCommit)
		assert.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader),
			"re-absorbing the same lagging base.sha must not re-trigger (round %d)", i)
	}
	assert.Equal(t, before+1, atomic.LoadInt32(&u.gitRefHits), "exactly one refetch for one disagreeing sha")
}

// Evidence older than the row's own fetch was already accounted for by
// fetching: a PR absorbed BEFORE the ref read cannot contradict it.
func TestCachedGitRef_PRBaseOlderThanTheRowIsNotEvidence(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"

	openPRWithBase(t, router, 12, "main", shaCommit, shaMid)
	require.Equal(t, "miss", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	before := atomic.LoadInt32(&u.gitRefHits)

	assert.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	assert.Equal(t, before, atomic.LoadInt32(&u.gitRefHits), "the row was fetched after that PR view; nothing to re-ask")
}

// A PR on a DIFFERENT branch says nothing about this ref.
func TestCachedGitRef_OtherBranchPRIsNotEvidence(t *testing.T) {
	router, store, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"
	seedRefRow(t, store, "heads/main", shaTip, time.Minute)
	require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	before := atomic.LoadInt32(&u.gitRefHits)

	openPRWithBase(t, router, 13, "release", shaCommit, shaMid)
	assert.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	assert.Equal(t, before, atomic.LoadInt32(&u.gitRefHits))
}

// A merged pull_request/closed also states the base branch's new tip.
func TestCachedGitRef_MergedPullRequestAppliesBaseTip(t *testing.T) {
	router, _, _, u := respCacheStack(t)
	target := "/repos/org1/repo1/git/ref/heads/main"
	do(t, router, authedReq("GET", target, nil))
	require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
	before := atomic.LoadInt32(&u.gitRefHits)

	postWebhookJSON(t, router, "pull_request", map[string]any{
		"action": "closed", "number": 11, "repository": fixtureRepo(),
		"pull_request": map[string]any{
			"number": 11, "state": "closed", "merged": true,
			"merged_at":        time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
			"merge_commit_sha": shaCommit,
			"base":             map[string]any{"ref": "main", "sha": shaTip, "repo": map[string]any{"name": "repo1", "owner": map[string]any{"login": "org1"}}},
			"head":             map[string]any{"ref": "feature", "sha": shaMid},
		},
	})

	w := do(t, router, authedReq("GET", target, nil))
	assert.Equal(t, "hit", w.Header().Get(cacheHeader))
	assert.Contains(t, w.Body.String(), shaCommit, "the merge commit is the base branch's new tip")
	assert.Equal(t, before, atomic.LoadInt32(&u.gitRefHits), "applying the payload must cost no upstream call")
}

// ways a pull_request delivery states NOTHING about the base tip: unmerged, or predating the row.
func TestCachedGitRef_UnmergedAndLatePullRequestsLeaveTheTip(t *testing.T) {
	for _, tc := range []struct {
		name     string
		merged   bool
		mergedAt time.Time
	}{
		{"open PR's test-merge commit", false, time.Now().Add(time.Minute)},
		{"merge older than the stored row", true, time.Now().Add(-time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _, _, u := respCacheStack(t)
			target := "/repos/org1/repo1/git/ref/heads/main"
			do(t, router, authedReq("GET", target, nil))
			require.Equal(t, "hit", do(t, router, authedReq("GET", target, nil)).Header().Get(cacheHeader))
			before := atomic.LoadInt32(&u.gitRefHits)

			state := "open"
			if tc.merged {
				state = "closed"
			}
			postWebhookJSON(t, router, "pull_request", map[string]any{
				"action": "synchronize", "number": 12, "repository": fixtureRepo(),
				"pull_request": map[string]any{
					"number": 12, "state": state, "merged": tc.merged,
					"merged_at":        tc.mergedAt.UTC().Format(time.RFC3339),
					"merge_commit_sha": shaCommit,
					"base":             map[string]any{"ref": "main", "sha": shaTip, "repo": map[string]any{"name": "repo1", "owner": map[string]any{"login": "org1"}}},
					"head":             map[string]any{"ref": "feature", "sha": shaMid},
				},
			})

			w := do(t, router, authedReq("GET", target, nil))
			assert.Equal(t, "hit", w.Header().Get(cacheHeader))
			assert.Contains(t, w.Body.String(), shaTip, "the stored tip must survive")
			assert.NotContains(t, w.Body.String(), shaCommit)
			assert.Equal(t, before, atomic.LoadInt32(&u.gitRefHits))
		})
	}
}

//go:embed testdata/test-cached-git-ref-push-deletion-flushes.json
var testCachedGitRef_PushDeletionFlushesJson string
