package workspace

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

const (
	testRepo   = "https://github.com/org/repo.git"
	testCommit = "0123456789abcdef0123456789abcdef01234567"
	testRoot   = "repo-" + testCommit + "/"
)

func TestGitResolvesAndPinsArchive(t *testing.T) {
	data := remoteGzip(t, remoteTar(t,
		&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": testCommit}},
		&tar.Header{Name: testRoot, Typeflag: tar.TypeDir},
		&tar.Header{Name: testRoot + "README", Mode: 0644, Size: 4},
		&tar.Header{Name: testRoot + "src/.env", Size: 3},
		&tar.Header{Name: testRoot + ".git/hooks/post-checkout", Mode: 0755, Size: 3},
	))
	for _, ref := range []string{"", "feature/branch", "refs/heads/main", "v1.2.3", "refs/tags/v1", strings.ToUpper(testCommit)} {
		t.Run(ref, func(t *testing.T) {
			var requests []string
			client := fixtureClient(func(r *http.Request) (*http.Response, error) {
				requests = append(requests, r.URL.String())
				if r.URL.Host == "api.github.com" {
					return fixtureResponse(http.StatusOK, fmt.Sprintf(`{"sha":%q}`, testCommit)), nil
				}
				return fixtureResponse(http.StatusOK, string(data)), nil
			})
			var dst bytes.Buffer
			commit, err := githubSource(t.Context(), client, testRepo, ref, &dst)
			require.NoError(t, err)
			require.Equal(t, testCommit, commit)
			var want []string
			if !strings.EqualFold(ref, testCommit) {
				if ref == "" {
					ref = "HEAD"
				}
				want = append(want, "https://api.github.com/repos/org/repo/commits/"+url.PathEscape(ref))
			}
			require.Equal(t, append(want, "https://codeload.github.com/org/repo/tar.gz/"+testCommit), requests)
			tr := tar.NewReader(&dst)
			h, err := tr.Next()
			require.NoError(t, err)
			require.Equal(t, "README", h.Name)
			_, err = tr.Next()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestGitRejectsUnsupportedSources(t *testing.T) {
	for _, raw := range []string{
		"git@github.com:org/repo", "file:///tmp/repo", "https://git.example.com/org/repo",
		"https://github.com.evil.example/org/repo", "http://github.com/org/repo",
		"https://token@github.com/org/repo", testRepo + "?secret=token", testRepo + "#main",
		"https://github.com/org/%2e%2e", "https://github.com/org/../repo", "https://github.com/org/..",
	} {
		_, err := Git(t.Context(), raw, "", io.Discard)
		require.Error(t, err, raw)
		require.NotContains(t, err.Error(), "token")
	}
	for _, ref := range []string{"../main", "bad ref", "x.lock", ".hidden", "a//b", "HEAD~1", "refs/heads/main?x"} {
		_, err := Git(t.Context(), testRepo, ref, io.Discard)
		require.ErrorContains(t, err, "invalid Git reference", ref)
	}
	_, err := githubSource(t.Context(), archiveClient([]byte(`{"sha":"../bad"}`)), testRepo, "main", io.Discard)
	require.ErrorContains(t, err, "invalid GitHub commit")
}

func TestGitRejectsMismatchedArchives(t *testing.T) {
	root := &tar.Header{Name: testRoot, Typeflag: tar.TypeDir}
	for _, entries := range [][]*tar.Header{
		{},
		{{Name: "repo-main/", Typeflag: tar.TypeDir}},
		{root, {Name: "other/README"}},
		{root, {Name: testRoot + "../escape"}},
		{{Name: "global", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "other"}}, root},
	} {
		var dst bytes.Buffer
		commit, err := githubSource(t.Context(), archiveClient(remoteTar(t, entries...)), testRepo, testCommit, &dst)
		require.Error(t, err)
		require.Empty(t, commit)
		require.Zero(t, dst.Len())
	}
}

func TestGitRejectsRedirectAndReadFailure(t *testing.T) {
	for _, ref := range []string{"main", testCommit} {
		calls := 0
		client := fixtureClient(func(*http.Request) (*http.Response, error) {
			calls++
			resp := fixtureResponse(http.StatusMovedPermanently, "")
			resp.Header.Set("Location", "https://other.example.com/repo")
			return resp, nil
		})
		_, err := githubSource(t.Context(), client, testRepo, ref, io.Discard)
		require.ErrorContains(t, err, "301")
		require.Equal(t, 1, calls)
	}
	client := fixtureClient(func(*http.Request) (*http.Response, error) {
		resp := fixtureResponse(http.StatusOK, "")
		resp.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
		return resp, nil
	})
	_, err := githubSource(t.Context(), client, testRepo, "main", io.Discard)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}
