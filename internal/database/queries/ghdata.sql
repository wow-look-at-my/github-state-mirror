-- ============================================================================
-- Repos (global truth -- one row per repo)
-- ============================================================================

-- UpsertRepo writes a repo row. visibility is only overwritten when the new
-- value is known (non-empty): the GraphQL org fetch cannot carry visibility,
-- and clobbering a webhook-learned value with '' would silently close the
-- public fast path (or worse, reopen it later from a stale write).
-- name: UpsertRepo :exec
INSERT INTO repos (owner, name, name_with_owner, url, is_disabled, is_archived, visibility, pushed_at, default_branch, default_branch_status, owner_login, owner_avatar, owner_url, is_fork, parent_full_name, parent_default_branch, github_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (owner, name) DO UPDATE SET
    name_with_owner = excluded.name_with_owner,
    url = excluded.url,
    is_disabled = excluded.is_disabled,
    is_archived = excluded.is_archived,
    visibility = CASE WHEN excluded.visibility != '' THEN excluded.visibility ELSE repos.visibility END,
    pushed_at = COALESCE(excluded.pushed_at, repos.pushed_at),
    default_branch = COALESCE(excluded.default_branch, repos.default_branch),
    default_branch_status = COALESCE(excluded.default_branch_status, repos.default_branch_status),
    owner_login = COALESCE(excluded.owner_login, repos.owner_login),
    owner_avatar = COALESCE(excluded.owner_avatar, repos.owner_avatar),
    owner_url = COALESCE(excluded.owner_url, repos.owner_url),
    is_fork = COALESCE(excluded.is_fork, repos.is_fork),
    parent_full_name = COALESCE(excluded.parent_full_name, repos.parent_full_name),
    parent_default_branch = COALESCE(excluded.parent_default_branch, repos.parent_default_branch),
    github_id = COALESCE(excluded.github_id, repos.github_id);

-- name: GetRepo :one
SELECT * FROM repos WHERE owner = ? AND name = ?;

-- GetRepoInsensitive looks a repo up by URL-supplied casing. GitHub treats
-- owner/repo case-insensitively in URLs while truth rows keep GitHub's
-- canonical casing, so API-route lookups must fold case.
-- name: GetRepoInsensitive :one
SELECT * FROM repos WHERE owner = ? COLLATE NOCASE AND name = ? COLLATE NOCASE;

-- name: ListReposByOwner :many
SELECT * FROM repos WHERE owner = ? ORDER BY name;

-- ListVisibleReposByOwner returns the owner's repos revealed to one principal:
-- public repos plus repos the principal holds an unexpired grant for.
-- name: ListVisibleReposByOwner :many
SELECT * FROM repos
WHERE repos.owner = ?
  AND (
    repos.visibility = 'public'
    OR EXISTS (
      SELECT 1 FROM access_grants g
      WHERE g.principal = ? AND g.owner = repos.owner AND g.repo = repos.name AND g.expires_at > ?
    )
  )
ORDER BY repos.name;

-- name: DeleteRepo :exec
DELETE FROM repos WHERE owner = ? AND name = ?;

-- name: SetRepoVisibility :exec
UPDATE repos SET visibility = ? WHERE owner = ? AND name = ?;

-- name: SetRepoArchived :exec
UPDATE repos SET is_archived = ? WHERE owner = ? AND name = ?;

-- ============================================================================
-- Pull Requests (global truth -- one row per PR)
-- ============================================================================

-- UpsertPullRequest merges one source's view of a PR into truth, stamping
-- touched_at. Sources carry different field subsets (GraphQL org fetch, REST
-- list, REST single, webhook payload). The REST-only columns (node_id ..
-- merge_commit_sha) COALESCE against the existing row so a GraphQL-shaped
-- upsert (which cannot know them) never wipes values a REST/webhook write
-- recorded -- with two exceptions that are real state, not "unknown": body and
-- auto_merge_method overwrite whenever the source knows the REST fields at all
-- (node_id present), because a null body and a disarmed auto-merge are
-- meaningful values a COALESCE would resurrect. That conditional is expressed
-- as CASE WHEN excluded.node_id IS NULL (the GraphQL-source signature) THEN
-- keep ELSE take END. mergeable and last_commit_status COALESCE because GitHub
-- computes them asynchronously (a payload's null must not clobber a known
-- value); the explicit reset/set queries below express "GitHub is recomputing"
-- and "a direct read said so". additions/deletions COALESCE because the REST
-- LIST shape omits them (a NULL there means "not carried", never "zero").
--
-- The merge-field STALE GUARD (merge_stale_sha/merge_stale_at, stamped by
-- NullPRMergeableByBranch when a push un-resolves the row): a base/head tip
-- change ALWAYS changes the sha of a SUCCESSFUL test merge, so a
-- REST/webhook-shaped source (node_id present) re-offering the exact
-- invalidated sha is presumed a pre-push answer -- GitHub's recompute lag --
-- and must not re-resolve the row: mergeable and merge_commit_sha store NULL
-- instead, the marker stays, and the single-PR route keeps missing (each
-- miss re-triggers the recompute) until a NEW sha arrives, which clears the
-- marker. TWO exemptions overrule the presumption. (1) The push-tip PROOF
-- (merge_stale_ref/merge_stale_after: the pushed branch and its post-push
-- tip): a source whose reported tip for that branch (excluded.base_ref_oid /
-- excluded.head_ref_oid, matched by ref name) equals the push's after sha
-- provably post-dates the push, so its answer is NOT pre-push -- it is
-- accepted, and the marker cleared, even when it re-offers the remembered
-- sha. That heals the wrong-mark race (a fresh post-push answer absorbed
-- BEFORE the late push delivery landed, which then stamped the fresh sha
-- stale) on the very next fetch. (2) The DIRTY-RETAINED exemption: a
-- conflicted PR gets NO new test merge -- GitHub retains the last-good sha
-- and re-offers it with mergeable:false (base.sha frozen at the last clean
-- evaluation, so the tip proof cannot fire) -- so a CONFLICTING same-sha
-- source is accepted once the marker is at least 30 seconds old
-- (merge_stale_at at or before touched_at minus 30 seconds -- keep in sync
-- with ghdata.MergeStaleConflictingWindow; the window covers read-replica
-- lag, the only other way a CONFLICTING answer re-offers the marked sha).
-- The COALESCE(excluded.mergeable, '') in that exemption is load-bearing
-- three-valued-logic hygiene: a bare NULL = 'CONFLICTING' is NULL, and
-- NOT (NULL AND <old marker>) is NULL -- which would poison the WHOLE
-- rejection predicate to NULL (falsy) and let a NULL-mergeable same-sha
-- source (the pulls-LIST absorb) store the stale sha and clear the marker;
-- coalesced, the exemption is definitely FALSE for unresolved sources and
-- the rejection stands. The marker also only rejects within its window
-- (merge_stale_at newer than touched_at minus 1 hour -- keep in sync with
-- ghdata.MergeStaleTTL): past it, a re-offered sha is accepted and the
-- marker cleared -- the OUTER backstop for a wrong mark whose answers never
-- demonstrate the tip (no usable push after, or GitHub's reported tip
-- lagging). Proof, dirty-retained exemption, or expiry, "not stale" means
-- the same thing everywhere below: the value is accepted and ALL FOUR
-- marker columns clear together.
-- A GraphQL-shaped source (node_id NULL) carries no
-- sha to vouch for its answer, so it may not set mergeable on a
-- REST-complete row whose stored sha is NULL or the invalidated one -- the
-- sync re-arm leak: resolved-looking rows with a null/stale test-merge sha.
-- (Pure GraphQL rows -- existing node_id NULL -- keep the plain COALESCE:
-- the /graphql tier serves their mergeable and they can never satisfy the
-- REST route's rest-complete gate.)
-- name: UpsertPullRequest :exec
INSERT INTO pull_requests (owner, repo, number, title, url, is_draft, state, created_at, updated_at, additions, deletions, mergeable, mergeable_state, author_login, author_avatar, author_url, head_ref_name, base_ref_name, head_ref_oid, review_request_count, last_commit_status, node_id, body, author_type, base_ref_oid, head_repo_full_name, auto_merge_method, merge_commit_sha, touched_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (owner, repo, number) DO UPDATE SET
    title = excluded.title,
    url = excluded.url,
    is_draft = excluded.is_draft,
    state = excluded.state,
    created_at = excluded.created_at,
    updated_at = excluded.updated_at,
    additions = COALESCE(excluded.additions, pull_requests.additions),
    deletions = COALESCE(excluded.deletions, pull_requests.deletions),
    mergeable = CASE
        WHEN excluded.node_id IS NOT NULL
             AND excluded.merge_commit_sha IS NOT NULL
             AND excluded.merge_commit_sha = pull_requests.merge_stale_sha
             AND pull_requests.merge_stale_at IS NOT NULL
             AND pull_requests.merge_stale_at > strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-1 hour')
             AND NOT (pull_requests.merge_stale_after IS NOT NULL AND pull_requests.merge_stale_after != ''
                      AND ((pull_requests.merge_stale_ref = excluded.base_ref_name AND pull_requests.merge_stale_after = excluded.base_ref_oid)
                           OR (pull_requests.merge_stale_ref = excluded.head_ref_name AND pull_requests.merge_stale_after = excluded.head_ref_oid)))
             AND NOT (COALESCE(excluded.mergeable, '') = 'CONFLICTING'
                      AND pull_requests.merge_stale_at <= strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-30 seconds'))
            THEN NULL
        WHEN excluded.node_id IS NULL
             AND pull_requests.node_id IS NOT NULL
             AND (pull_requests.merge_commit_sha IS NULL
                  OR pull_requests.merge_commit_sha = pull_requests.merge_stale_sha)
            THEN pull_requests.mergeable
        ELSE COALESCE(excluded.mergeable, pull_requests.mergeable)
    END,
    -- mergeable_state resolves on EXACTLY the predicate above, deliberately
    -- repeated rather than derived: SET clauses read the pre-update row, so
    -- there is no way to say "whatever mergeable just became". The two
    -- describe one computed answer and must never disagree -- a row serving
    -- mergeable NULL beside mergeable_state 'clean' is precisely the pre-push
    -- lie the stale guard exists to refuse, now wearing the other field's
    -- name. TestUpsertKeepsMergeAndStateTogether pins them together; edit
    -- both branches or neither.
    mergeable_state = CASE
        WHEN excluded.node_id IS NOT NULL
             AND excluded.merge_commit_sha IS NOT NULL
             AND excluded.merge_commit_sha = pull_requests.merge_stale_sha
             AND pull_requests.merge_stale_at IS NOT NULL
             AND pull_requests.merge_stale_at > strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-1 hour')
             AND NOT (pull_requests.merge_stale_after IS NOT NULL AND pull_requests.merge_stale_after != ''
                      AND ((pull_requests.merge_stale_ref = excluded.base_ref_name AND pull_requests.merge_stale_after = excluded.base_ref_oid)
                           OR (pull_requests.merge_stale_ref = excluded.head_ref_name AND pull_requests.merge_stale_after = excluded.head_ref_oid)))
             AND NOT (COALESCE(excluded.mergeable, '') = 'CONFLICTING'
                      AND pull_requests.merge_stale_at <= strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-30 seconds'))
            THEN NULL
        WHEN excluded.node_id IS NULL
             AND pull_requests.node_id IS NOT NULL
             AND (pull_requests.merge_commit_sha IS NULL
                  OR pull_requests.merge_commit_sha = pull_requests.merge_stale_sha)
            THEN pull_requests.mergeable_state
        ELSE COALESCE(excluded.mergeable_state, pull_requests.mergeable_state)
    END,
    author_login = COALESCE(excluded.author_login, pull_requests.author_login),
    author_avatar = COALESCE(excluded.author_avatar, pull_requests.author_avatar),
    author_url = COALESCE(excluded.author_url, pull_requests.author_url),
    head_ref_name = excluded.head_ref_name,
    base_ref_name = excluded.base_ref_name,
    head_ref_oid = excluded.head_ref_oid,
    review_request_count = COALESCE(excluded.review_request_count, pull_requests.review_request_count),
    last_commit_status = COALESCE(excluded.last_commit_status, pull_requests.last_commit_status),
    node_id = COALESCE(excluded.node_id, pull_requests.node_id),
    body = CASE WHEN excluded.node_id IS NULL THEN pull_requests.body ELSE excluded.body END,
    author_type = COALESCE(excluded.author_type, pull_requests.author_type),
    base_ref_oid = COALESCE(excluded.base_ref_oid, pull_requests.base_ref_oid),
    head_repo_full_name = COALESCE(excluded.head_repo_full_name, pull_requests.head_repo_full_name),
    auto_merge_method = CASE WHEN excluded.node_id IS NULL THEN pull_requests.auto_merge_method ELSE excluded.auto_merge_method END,
    merge_commit_sha = CASE
        WHEN excluded.node_id IS NULL THEN pull_requests.merge_commit_sha
        WHEN excluded.merge_commit_sha IS NOT NULL
             AND excluded.merge_commit_sha = pull_requests.merge_stale_sha
             AND pull_requests.merge_stale_at IS NOT NULL
             AND pull_requests.merge_stale_at > strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-1 hour')
             AND NOT (pull_requests.merge_stale_after IS NOT NULL AND pull_requests.merge_stale_after != ''
                      AND ((pull_requests.merge_stale_ref = excluded.base_ref_name AND pull_requests.merge_stale_after = excluded.base_ref_oid)
                           OR (pull_requests.merge_stale_ref = excluded.head_ref_name AND pull_requests.merge_stale_after = excluded.head_ref_oid)))
             AND NOT (COALESCE(excluded.mergeable, '') = 'CONFLICTING'
                      AND pull_requests.merge_stale_at <= strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-30 seconds'))
            THEN NULL
        ELSE excluded.merge_commit_sha
    END,
    merge_stale_sha = CASE
        WHEN excluded.node_id IS NOT NULL AND excluded.merge_commit_sha IS NOT NULL
             AND NOT (excluded.merge_commit_sha = pull_requests.merge_stale_sha
                      AND pull_requests.merge_stale_at IS NOT NULL
                      AND pull_requests.merge_stale_at > strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-1 hour')
                      AND NOT (pull_requests.merge_stale_after IS NOT NULL AND pull_requests.merge_stale_after != ''
                               AND ((pull_requests.merge_stale_ref = excluded.base_ref_name AND pull_requests.merge_stale_after = excluded.base_ref_oid)
                                    OR (pull_requests.merge_stale_ref = excluded.head_ref_name AND pull_requests.merge_stale_after = excluded.head_ref_oid)))
                      AND NOT (COALESCE(excluded.mergeable, '') = 'CONFLICTING'
                               AND pull_requests.merge_stale_at <= strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-30 seconds')))
            THEN NULL
        ELSE pull_requests.merge_stale_sha
    END,
    merge_stale_at = CASE
        WHEN excluded.node_id IS NOT NULL AND excluded.merge_commit_sha IS NOT NULL
             AND NOT (excluded.merge_commit_sha = pull_requests.merge_stale_sha
                      AND pull_requests.merge_stale_at IS NOT NULL
                      AND pull_requests.merge_stale_at > strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-1 hour')
                      AND NOT (pull_requests.merge_stale_after IS NOT NULL AND pull_requests.merge_stale_after != ''
                               AND ((pull_requests.merge_stale_ref = excluded.base_ref_name AND pull_requests.merge_stale_after = excluded.base_ref_oid)
                                    OR (pull_requests.merge_stale_ref = excluded.head_ref_name AND pull_requests.merge_stale_after = excluded.head_ref_oid)))
                      AND NOT (COALESCE(excluded.mergeable, '') = 'CONFLICTING'
                               AND pull_requests.merge_stale_at <= strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-30 seconds')))
            THEN NULL
        ELSE pull_requests.merge_stale_at
    END,
    merge_stale_ref = CASE
        WHEN excluded.node_id IS NOT NULL AND excluded.merge_commit_sha IS NOT NULL
             AND NOT (excluded.merge_commit_sha = pull_requests.merge_stale_sha
                      AND pull_requests.merge_stale_at IS NOT NULL
                      AND pull_requests.merge_stale_at > strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-1 hour')
                      AND NOT (pull_requests.merge_stale_after IS NOT NULL AND pull_requests.merge_stale_after != ''
                               AND ((pull_requests.merge_stale_ref = excluded.base_ref_name AND pull_requests.merge_stale_after = excluded.base_ref_oid)
                                    OR (pull_requests.merge_stale_ref = excluded.head_ref_name AND pull_requests.merge_stale_after = excluded.head_ref_oid)))
                      AND NOT (COALESCE(excluded.mergeable, '') = 'CONFLICTING'
                               AND pull_requests.merge_stale_at <= strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-30 seconds')))
            THEN NULL
        ELSE pull_requests.merge_stale_ref
    END,
    merge_stale_after = CASE
        WHEN excluded.node_id IS NOT NULL AND excluded.merge_commit_sha IS NOT NULL
             AND NOT (excluded.merge_commit_sha = pull_requests.merge_stale_sha
                      AND pull_requests.merge_stale_at IS NOT NULL
                      AND pull_requests.merge_stale_at > strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-1 hour')
                      AND NOT (pull_requests.merge_stale_after IS NOT NULL AND pull_requests.merge_stale_after != ''
                               AND ((pull_requests.merge_stale_ref = excluded.base_ref_name AND pull_requests.merge_stale_after = excluded.base_ref_oid)
                                    OR (pull_requests.merge_stale_ref = excluded.head_ref_name AND pull_requests.merge_stale_after = excluded.head_ref_oid)))
                      AND NOT (COALESCE(excluded.mergeable, '') = 'CONFLICTING'
                               AND pull_requests.merge_stale_at <= strftime('%Y-%m-%dT%H:%M:%SZ', excluded.touched_at, '-30 seconds')))
            THEN NULL
        ELSE pull_requests.merge_stale_after
    END,
    touched_at = excluded.touched_at;

-- SetPRMergeable overwrites a PR's stored mergeable with GitHub's freshly
-- fetched answer, INCLUDING null (recomputing). The upsert's COALESCE keeps
-- old values on null payloads; a direct REST read of the PR is authoritative
-- about "currently unresolved", so the cached single-PR route uses this after
-- absorbing to make a null answer miss again until GitHub resolves it.
-- It writes mergeable_state in the same statement, never a second one: the two
-- are facets of one computed answer, and a window where the row holds a fresh
-- mergeable beside the previous mergeable_state is a window in which the route
-- can serve them disagreeing.
-- name: SetPRMergeable :exec
UPDATE pull_requests SET mergeable = ?, mergeable_state = ?
WHERE owner = ? AND repo = ? AND number = ?;

-- NullPRMergeableByBranch un-resolves mergeable (and the test-merge sha) for
-- every open PR whose base or head is the pushed branch: GitHub recomputes
-- mergeability after either side moves (and emits NO webhook with the result),
-- so the last-known value is stale the moment the push lands. The nulled sha
-- is REMEMBERED (merge_stale_sha, stamped merge_stale_at): the pushed branch
-- provably moved, so GitHub re-offering that exact sha is a pre-push answer --
-- UpsertPullRequest's stale guard refuses to re-resolve from it. The marker
-- also records the PUSH-TIP PROOF (merge_stale_ref/merge_stale_after: the
-- pushed branch and its after tip; NULL when the caller had no usable after),
-- ALWAYS overwritten with the latest push's values -- an answer must reflect
-- the NEWEST push to be provably post-push. A second push before
-- re-resolution keeps the remembered sha (merge_commit_sha is already NULL)
-- and re-stamps the window (and the proof).
-- name: NullPRMergeableByBranch :exec
UPDATE pull_requests SET
    merge_stale_sha = COALESCE(merge_commit_sha, merge_stale_sha),
    merge_stale_at = CASE WHEN COALESCE(merge_commit_sha, merge_stale_sha) IS NOT NULL
                          THEN CAST(sqlc.arg(stale_at) AS TEXT) ELSE NULL END,
    merge_stale_ref = CASE WHEN COALESCE(merge_commit_sha, merge_stale_sha) IS NOT NULL
                           THEN CAST(sqlc.narg(stale_ref) AS TEXT) ELSE NULL END,
    merge_stale_after = CASE WHEN COALESCE(merge_commit_sha, merge_stale_sha) IS NOT NULL
                             THEN CAST(sqlc.narg(stale_after) AS TEXT) ELSE NULL END,
    mergeable = NULL,
    mergeable_state = NULL,
    merge_commit_sha = NULL
WHERE owner = sqlc.arg(owner) AND repo = sqlc.arg(repo) AND state = 'OPEN'
  AND (base_ref_name = sqlc.arg(base_ref_name) OR head_ref_name = sqlc.arg(head_ref_name));

-- NullPRMergeableForPR is the per-PR analog of NullPRMergeableByBranch, for
-- tip moves reported by the PR's OWN webhook (synchronize / base retarget):
-- a fork head emits no push webhook, so the per-branch un-resolve never runs
-- for it, and the pull_request payload -- which carries RETAINED pre-move
-- merge fields alongside the new tip -- is the only signal the tip changed.
-- Same marker semantics: the invalidated sha is remembered with the moved
-- ref and its new tip as the proof, so the upsert guard's exemptions apply
-- to this marker exactly as to a push-stamped one.
-- name: NullPRMergeableForPR :exec
UPDATE pull_requests SET
    merge_stale_sha = COALESCE(merge_commit_sha, merge_stale_sha),
    merge_stale_at = CASE WHEN COALESCE(merge_commit_sha, merge_stale_sha) IS NOT NULL
                          THEN CAST(sqlc.arg(stale_at) AS TEXT) ELSE NULL END,
    merge_stale_ref = CASE WHEN COALESCE(merge_commit_sha, merge_stale_sha) IS NOT NULL
                           THEN CAST(sqlc.narg(stale_ref) AS TEXT) ELSE NULL END,
    merge_stale_after = CASE WHEN COALESCE(merge_commit_sha, merge_stale_sha) IS NOT NULL
                             THEN CAST(sqlc.narg(stale_after) AS TEXT) ELSE NULL END,
    mergeable = NULL,
    mergeable_state = NULL,
    merge_commit_sha = NULL
WHERE owner = sqlc.arg(owner) AND repo = sqlc.arg(repo)
  AND number = sqlc.arg(number) AND state = 'OPEN';

-- NullPRMergeableByRepo is the unparseable-push fallback: the payload proved a
-- push happened but not WHICH ref moved, so conservatively un-resolve merge
-- fields on every open PR (a wrongly-nulled row just re-fetches; a
-- wrongly-kept one can serve a frozen pre-push answer). It deliberately does
-- NOT stamp merge_stale_sha: the stale-by-definition invariant holds only for
-- a branch that provably moved -- an unmoved PR's re-offered sha is VALID, and
-- marking it stale would wedge that row into missing for the whole window.
-- name: NullPRMergeableByRepo :exec
UPDATE pull_requests SET mergeable = NULL, mergeable_state = NULL, merge_commit_sha = NULL
WHERE owner = ? AND repo = ? AND state = 'OPEN';

-- NullPRMergeableStateByHeadSHA un-resolves mergeable_state ALONE for the open
-- PRs on a head sha whose CI just moved. It is the one merge field a check or
-- status event changes: unstable/blocked <-> clean is decided by check results,
-- which move no tip, so nothing else here would ever invalidate it -- and a
-- cached `blocked` outliving the run that caused it is exactly the class of
-- stale answer that stops a consumer from acting.
--
-- mergeable and merge_commit_sha are deliberately UNTOUCHED: a check result
-- cannot change whether two trees conflict, and nulling them would force the
-- whole resolve-poll to re-fetch every PR on every check event -- traffic
-- bought for an answer that did not move. No stale marker either: the guard
-- exists to refuse a re-offered PRE-PUSH test-merge sha, and no tip moved
-- here, so the sha a refetch brings back is valid.
-- name: NullPRMergeableStateByHeadSHA :exec
UPDATE pull_requests SET mergeable_state = NULL
WHERE owner = ? AND repo = ? AND head_ref_oid = ? AND state = 'OPEN';

-- SetPRAutoMergeMethod overwrites a PR's stored auto-merge method with a
-- directly fetched answer, INCLUDING null (not armed) -- the SetPRMergeable
-- idiom. The upsert only takes auto_merge_method from REST-shaped sources
-- (node_id present), so a stale armed flag left by a missed
-- auto_merge_disabled delivery can only be cleared by this explicit set (the
-- consistency check's apply mode).
-- name: SetPRAutoMergeMethod :exec
UPDATE pull_requests SET auto_merge_method = ?
WHERE owner = ? AND repo = ? AND number = ?;

-- name: GetPullRequest :one
SELECT * FROM pull_requests WHERE owner = ? AND repo = ? AND number = ?;

-- GetOpenPullRequestNoCase is the cached single-PR route's read: owner/repo
-- matched case-insensitively (rows carry GitHub's canonical casing; the
-- request URL may not), open PRs only (the cache never retains closed ones).
-- name: GetOpenPullRequestNoCase :one
SELECT * FROM pull_requests
WHERE owner = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE AND number = ? AND state = 'OPEN';

-- name: ListOpenPullRequestsByRepo :many
SELECT * FROM pull_requests
WHERE owner = ? AND repo = ? AND state = 'OPEN'
ORDER BY number;

-- ListOpenPullRequestsByRepoNoCase is the cached list route's read. Ordered
-- newest-created first to match GitHub's default list-pulls sort.
-- name: ListOpenPullRequestsByRepoNoCase :many
SELECT * FROM pull_requests
WHERE owner = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE AND state = 'OPEN'
ORDER BY created_at DESC, number DESC;

-- ListOpenPullRequestNumbersByRepo feeds the fetch-reconcile: the numbers
-- currently cached open for a repo, with when each row was last touched.
-- name: ListOpenPullRequestNumbersByRepo :many
SELECT number, touched_at FROM pull_requests
WHERE owner = ? AND repo = ? AND state = 'OPEN'
ORDER BY number;

-- name: DeletePullRequest :exec
DELETE FROM pull_requests WHERE owner = ? AND repo = ? AND number = ?;

-- name: DeletePullRequestsByRepo :exec
DELETE FROM pull_requests WHERE owner = ? AND repo = ?;

-- ============================================================================
-- PR closures (the tombstone a deleted open row leaves behind)
-- ============================================================================

-- RecordPRClosure remembers that a PR closed, and the updated_at of the view
-- that said so. A later write must beat this timestamp to re-open the PR.
-- A closure already recorded keeps the NEWER updated_at: two views of the
-- same close can disagree, and the later one is the stronger bar.
-- name: RecordPRClosure :exec
INSERT INTO pr_closures (owner, repo, number, updated_at, recorded_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (owner, repo, number) DO UPDATE SET
    updated_at  = MAX(pr_closures.updated_at, excluded.updated_at),
    recorded_at = excluded.recorded_at;

-- name: GetPRClosure :one
SELECT * FROM pr_closures WHERE owner = ? AND repo = ? AND number = ?;

-- name: DeletePRClosure :exec
DELETE FROM pr_closures WHERE owner = ? AND repo = ? AND number = ?;

-- name: PrunePRClosures :exec
DELETE FROM pr_closures WHERE recorded_at < ?;

-- ============================================================================
-- PR Labels (global truth)
-- ============================================================================

-- name: InsertPRLabel :exec
INSERT INTO pr_labels (owner, repo, pr_number, name, color)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (owner, repo, pr_number, name) DO UPDATE SET
    color = excluded.color;

-- name: DeletePRLabels :exec
DELETE FROM pr_labels WHERE owner = ? AND repo = ? AND pr_number = ?;

-- name: ListPRLabels :many
SELECT * FROM pr_labels WHERE owner = ? AND repo = ? AND pr_number = ?;

-- ListPRLabelsByRepoNoCase feeds the cached /pulls list rebuild: all of a
-- repo's PR labels in one query (grouped by pr_number in Go), owner/repo
-- matched case-insensitively like the row reads.
-- name: ListPRLabelsByRepoNoCase :many
SELECT * FROM pr_labels
WHERE owner = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE
ORDER BY pr_number, name;

-- name: ListPRLabelsNoCase :many
SELECT * FROM pr_labels
WHERE owner = ? COLLATE NOCASE AND repo = ? COLLATE NOCASE AND pr_number = ?
ORDER BY name;

-- name: DeletePRLabelsByRepo :exec
DELETE FROM pr_labels WHERE owner = ? AND repo = ?;

-- name: SetPRLabelColorByName :exec
UPDATE pr_labels SET color = ?
WHERE owner = ? AND repo = ? AND name = ?;

-- name: DeletePRLabelsByName :exec
DELETE FROM pr_labels WHERE owner = ? AND repo = ? AND name = ?;

-- ============================================================================
-- Commit Check States (CI rollup fed by webhooks; global truth)
-- ============================================================================

-- name: UpsertCommitCheck :exec
INSERT INTO commit_checks (owner, repo, sha, context, state)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (owner, repo, sha, context) DO UPDATE SET
    state = excluded.state;

-- name: ListCommitCheckStates :many
SELECT state FROM commit_checks WHERE owner = ? AND repo = ? AND sha = ?;

-- name: DeleteCommitChecksBySha :exec
DELETE FROM commit_checks WHERE owner = ? AND repo = ? AND sha = ?;

-- name: DeleteCommitChecksByRepo :exec
DELETE FROM commit_checks WHERE owner = ? AND repo = ?;

-- name: SetPRStatusByHeadSha :exec
UPDATE pull_requests SET last_commit_status = ?
WHERE owner = ? AND repo = ? AND head_ref_oid = ?;

-- name: SetRepoPushedAt :exec
UPDATE repos SET pushed_at = ?
WHERE owner = ? AND name = ?;

-- name: SetRepoDefaultBranchStatus :exec
UPDATE repos SET default_branch_status = ?
WHERE owner = ? AND name = ?;

-- ============================================================================
-- Access grants + deny verdicts (the reveal layer)
-- ============================================================================

-- name: UpsertAccessGrant :exec
INSERT INTO access_grants (principal, owner, repo, granted_at, expires_at, source)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (principal, owner, repo) DO UPDATE SET
    granted_at = excluded.granted_at,
    expires_at = excluded.expires_at,
    source = excluded.source;

-- name: GetAccessGrant :one
SELECT * FROM access_grants WHERE principal = ? AND owner = ? AND repo = ?;

-- name: DeleteAccessGrant :exec
DELETE FROM access_grants WHERE principal = ? AND owner = ? AND repo = ?;

-- DeleteListSyncGrants clears one principal's list_sync grants for an owner
-- ahead of a replace-sync. Probe-sourced grants survive (an accessible repo --
-- e.g. an archived one -- may legitimately be absent from the org list).
-- name: DeleteListSyncGrants :exec
DELETE FROM access_grants WHERE principal = ? AND owner = ? AND source = 'list_sync';

-- name: DeleteGrantsByRepo :exec
DELETE FROM access_grants WHERE owner = ? AND repo = ?;

-- ListGrantsByPrincipal returns only unexpired grants (the caller passes now):
-- the grants views report LIVE access, matching CountGrantsByPrincipal and
-- ListGrantPrincipals. Expired rows awaiting the opportunistic prune are not
-- someone's access.
-- name: ListGrantsByPrincipal :many
SELECT * FROM access_grants WHERE principal = ? AND expires_at > ? ORDER BY owner, repo;

-- name: CountGrantsByPrincipal :one
SELECT COUNT(*) FROM access_grants WHERE principal = ? AND expires_at > ?;

-- name: ListGrantPrincipals :many
SELECT principal, COUNT(*) AS grants, MAX(granted_at) AS last_granted
FROM access_grants WHERE expires_at > ?
GROUP BY principal ORDER BY principal;

-- name: DeleteExpiredGrants :exec
DELETE FROM access_grants WHERE expires_at <= ?;

-- name: UpsertDenyVerdict :exec
INSERT INTO deny_cache (principal, resource_kind, resource_key, owner, repo, status, message, denied_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (principal, resource_kind, resource_key) DO UPDATE SET
    owner = excluded.owner,
    repo = excluded.repo,
    status = excluded.status,
    message = excluded.message,
    denied_at = excluded.denied_at,
    expires_at = excluded.expires_at;

-- name: GetDenyVerdict :one
SELECT * FROM deny_cache WHERE principal = ? AND resource_kind = ? AND resource_key = ?;

-- name: DeleteDenialsByPrincipalRepo :exec
DELETE FROM deny_cache WHERE principal = ? AND owner = ? AND repo = ?;

-- name: DeleteDenialsByPrincipalOwner :exec
DELETE FROM deny_cache WHERE principal = ? AND owner = ?;

-- name: DeleteExpiredDenials :exec
DELETE FROM deny_cache WHERE expires_at <= ?;
