package workspace

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProtectedPaths(t *testing.T) {
	for _, name := range []string{
		".env", ".env.example", ".ENVlocal", ".git", ".git/HEAD", ".git. /config",
		".opensbx/runtimes/db", "api.key", ".api.key-random", ".ssh/config", "id_ed25519",
		"id_rsa", ".aws/config", ".kube/config", ".azure/token", ".docker/config.json",
		".config/gcloud/active_config", ".config/gh/hosts.yml", ".netrc", ".npmrc", ".pypirc",
		".git-credentials", ".gnupg/key", "credentials.json", "secrets/local", "cert.PEM",
		"private.key", "keystore.p12", "cert.pfx", ".cargo/credentials.toml", ".secrets.json",
		"node_modules/dependency", ".yarn/cache/archive", "vendor/lib", "venv/bin",
		".venv", "__pycache__/module.pyc", ".pnpm-store/package",
	} {
		require.True(t, Protected(name), name)
		require.True(t, Protected("src/"+strings.ToUpper(name)), name)
	}
	for _, name := range []string{
		".gitignore", ".github/workflows/test.yml", ".gitattributes", ".gitmodules",
		"src/env.go", "src/credentials.go", "env.example", "package-lock.json",
		"src/vendor.go", "venv.py", "yarn.lock", "cache/index", "README.md",
	} {
		require.False(t, Protected(name), name)
	}
}

func TestIgnoreRules(t *testing.T) {
	for _, tc := range []struct {
		input, name string
		dir, want   bool
	}{
		{"\n# docs\n   \n!\n", "docs", false, false},
		{"#notes\n\\#notes\n", "#notes", false, true},
		{`\!notes`, "!notes", false, true},
		{"file   \r\n", "file", false, true},
		{`file\ `, "file ", false, true},
		{"build/", "sub/build", false, false},
		{"build/", "sub/build", true, true},
		{"/build/", "sub/build", true, false},
		{"/build/", "build", true, true},
		{"build/**", "build", true, false},
		{"build/**", "build/sub/out", false, true},
		{"build/*", "build/sub/out", false, false},
		{"**/tmp/*.log", "tmp/a.log", false, true},
		{"**/tmp/*.log", "tmp/tmp/a.log", false, true},
		{"**/tmp/*.log", "tmp/tmp/a.md", false, false},
		{"a/**/b/**/c", "a/b/c", false, true},
		{"a/**/b/**/c", "a/x/b/y/z/c", false, true},
		{"a/**/b/**/c", "a/x/b/y/z/d", false, false},
		{"*\n!*/\n!**/*.go", "foo/bar", true, false},
		{"*\n!*/\n!**/*.go", "foo/bar.ts", false, true},
		{"*\n!*/\n!**/*.go", "foo/bar.go", false, false},
		{"[!a-c]?.txt", "t1.txt", false, true},
		{"[!a-c]?.txt", "a1.txt", false, false},
		{"*.txt\n!public.txt\n*.txt", "public.txt", false, true},
		{"*.txt\n!public.txt", "a/public.txt", false, false},
		{"p*.txt\n!*.txt", "a/public.txt", false, false},
		{"*.txt\n!p*.txt", "a/public.txt", false, false},
		{"*.txt\n!*.txt\npublic.txt", "a/public.txt", false, true},
		{"public.txt\n!public.txt/", "a/public.txt", false, true},
		{"public.txt\n!public.txt/", "a/public.txt", true, false},
		{"*.txt\n!a/*.txt", "a/public.txt", false, false},
		{"*.txt", ".txt", false, true},
		{"*.tar.gz", "a/b.tar.gz", false, true},
		{"*.tar.gz", "a/b.gz", false, false},
		{`*.t\*t`, "a/b.t*t", false, true},
	} {
		rules, err := parseIgnore(tc.input, 0, nil)
		require.NoError(t, err)
		require.Equal(t, tc.want, ignored(rules, tc.name, tc.dir), "%q against %q", tc.input, tc.name)
	}
}

func TestNestedIgnoreIndexesAreScopedAndCountEveryRule(t *testing.T) {
	parent, err := parseIgnore(strings.Repeat("*.log\n", maxIgnoreRules-2), 0, nil)
	require.NoError(t, err)
	child, err := parseIgnore("!app.log\n/app.*", 1, parent)
	require.NoError(t, err)
	require.True(t, ignored(child, "a/app.log", false))
	require.False(t, ignored(child, "a/src/app.log", false))
	require.True(t, ignored(parent, "b/app.log", false))
	_, err = parseIgnore("*.go", 2, child)
	require.ErrorContains(t, err, "excessive")
}

func BenchmarkIgnoreRules(b *testing.B) {
	names := make([]string, 9000)
	for i := range names {
		names[i] = fmt.Sprintf("file%d.go", i)
	}
	for _, count := range []int{0, 100, 1000} {
		var text strings.Builder
		for i := range count {
			fmt.Fprintf(&text, "*.test%d\n", i)
		}
		rules, err := parseIgnore(text.String(), 0, nil)
		require.NoError(b, err)
		b.Run(fmt.Sprintf("rules=%d", count), func(b *testing.B) {
			for b.Loop() {
				for _, name := range names {
					if ignored(rules, name, false) {
						b.Fatal(name)
					}
				}
			}
		})
	}
}

func TestIgnoreRejectsInvalidOrExcessiveRules(t *testing.T) {
	for _, text := range []string{"[", "a\x00b", strings.Repeat("x\n", maxIgnoreRules+1), strings.Repeat("/", 4098)} {
		_, err := parseIgnore(text, 0, nil)
		require.Error(t, err)
	}
}
