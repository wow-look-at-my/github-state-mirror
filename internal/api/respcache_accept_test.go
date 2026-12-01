package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// ghCLIAccept is the Accept the gh CLI sends on every request.
const ghCLIAccept = "application/vnd.github.merge-info-preview+json, application/vnd.github.nebula-preview"

func TestAcceptsDefaultJSON_Previews(t *testing.T) {
	for accept, want := range map[string]bool{
		"":          true,
		ghCLIAccept: true,
		"application/vnd.github.merge-info-preview":    true,
		"application/vnd.github.nebula-preview+json":   true,
		"application/vnd.github.nebula-preview; q=1":   true,
		"application/vnd.github.squirrel-girl-preview": false,
		ghCLIAccept + ", application/vnd.github.diff":  false,
	} {
		req := authedReq("GET", "/", nil)
		req.Header.Set("Accept", accept)
		assert.Equal(t, want, acceptsDefaultJSON(req), "Accept %q", accept)
	}
}
