package github

import (
	"context"
	"io"
	"net/http"
	"os"

	"github.com/creativeprojects/go-selfupdate"
	"github.com/google/go-github/v93/github"
)

// go-github defaults to the previous API version. Override it only for this
// client, leaving unrelated HTTP traffic and redirected asset URLs alone.
type apiTransport struct{ base http.RoundTripper }

func (t apiTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := req.Clone(req.Context())
	next.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	return t.base.RoundTrip(next)
}

func newAPIClient(baseURL, token string) (*github.Client, error) {
	opts := []github.ClientOptionsFunc{github.WithTransport(apiTransport{http.DefaultTransport})}
	if baseURL != "" {
		opts = append(opts, github.WithURLs(&baseURL, nil))
	}
	if token != "" {
		opts = append(opts, github.WithAuthToken(token))
	}
	return github.NewClient(opts...)
}

// go-selfupdate's built-in GitHub source doesn't accept a custom client.
// Bind a source to one repository so asset IDs are always fetched from it.
type releaseSource struct {
	client *github.Client
	slug   selfupdate.RepositorySlug
}

func (s releaseSource) ListReleases(ctx context.Context, repository selfupdate.Repository) ([]selfupdate.SourceRelease, error) {
	owner, repo, err := repository.GetSlug()
	if err != nil {
		return nil, err
	}
	if selfupdate.NewRepositorySlug(owner, repo) != s.slug {
		return nil, selfupdate.ErrInvalidSlug
	}
	releases, resp, err := s.client.Repositories.ListReleases(ctx, owner, repo, nil)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	out := make([]selfupdate.SourceRelease, len(releases))
	for i, release := range releases {
		out[i] = selfupdate.NewGitHubRelease(release)
	}
	return out, nil
}

func (s releaseSource) DownloadReleaseAsset(ctx context.Context, _ *selfupdate.Release, id int64) (io.ReadCloser, error) {
	owner, repo, err := s.slug.GetSlug()
	if err != nil {
		return nil, err
	}
	body, _, err := s.client.Repositories.DownloadReleaseAsset(ctx, owner, repo, id, http.DefaultClient)
	return body, err
}

// NewReleaseSource configures the switcher's updates. The separate public
// NaiveProxy lookup never needs the switcher's optional access token.
func NewReleaseSource(slug selfupdate.RepositorySlug) (selfupdate.Source, error) {
	client, err := newAPIClient("", os.Getenv("GITHUB_TOKEN"))
	if err != nil {
		return nil, err
	}
	return releaseSource{client: client, slug: slug}, nil
}
