package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var (
	githubPath = regexp.MustCompile(`^/[a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+$`)
	gitCommit  = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
)

// Git imports GitHub's public source archive at a pinned commit. There is no
// local checkout, packfile expansion, credential helper, submodule or LFS
// client. Contents follow the provider's archive and export rules.
func Git(ctx context.Context, raw, ref string, dst io.Writer) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	return githubSource(ctx, remoteClient(), raw, ref, dst)
}

func githubSource(ctx context.Context, client *http.Client, raw, ref string, dst io.Writer) (string, error) {
	// Keep both resolution and the archive on their fixed provider endpoints.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u, err := url.Parse(raw)
	if err != nil || checkRemoteURL(u) != nil || !strings.EqualFold(u.Host, "github.com") ||
		u.RawQuery != "" || u.ForceQuery || u.RawPath != "" {
		return "", errors.New("Git workspaces require a public https://github.com/OWNER/REPO URL")
	}
	repo := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	if !githubPath.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") {
		return "", errors.New("invalid GitHub repository path")
	}
	commit := strings.ToLower(ref)
	if !gitCommit.MatchString(ref) {
		commit, err = resolveGitHubRef(ctx, client, repo, ref)
		if err != nil {
			return "", err
		}
	}
	archive := "https://codeload.github.com" + repo + "/tar.gz/" + commit
	if err := importArchive(ctx, client, archive, nil, commit, dst); err != nil {
		return "", err
	}
	return commit, nil
}

func resolveGitHubRef(ctx context.Context, client *http.Client, repo, ref string) (string, error) {
	if ref == "" {
		ref = "HEAD"
	}
	if len(ref) > 1024 || strings.ContainsAny(ref, " ~^:?*[\\") || strings.Contains(ref, "..") ||
		strings.Contains(ref, "@{") || strings.ContainsAny(ref, "\x00\r\n\t") {
		return "", errors.New("invalid Git reference")
	}
	for part := range strings.SplitSeq(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") || strings.HasSuffix(part, ".") {
			return "", errors.New("invalid Git reference")
		}
	}
	const maxMetadata = 8 << 20
	api := "https://api.github.com/repos" + repo + "/commits/" + url.PathEscape(ref)
	body, err := remoteGet(ctx, client, api, maxMetadata)
	if err != nil {
		return "", err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, maxMetadata+1))
	if err != nil {
		return "", err
	}
	var result struct{ SHA string }
	if len(data) > maxMetadata || json.Unmarshal(data, &result) != nil || !gitCommit.MatchString(result.SHA) {
		return "", errors.New("invalid GitHub commit response")
	}
	return strings.ToLower(result.SHA), nil
}
