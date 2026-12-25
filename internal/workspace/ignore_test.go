package workspace

import (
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
	} {
		rules, err := parseIgnore(tc.input, 0, nil)
		require.NoError(t, err)
		require.Equal(t, tc.want, ignored(rules, tc.name, tc.dir), "%q against %q", tc.input, tc.name)
	}
}

func TestIgnoreRejectsInvalidOrExcessiveRules(t *testing.T) {
	for _, text := range []string{"[", "a\x00b", strings.Repeat("x\n", maxIgnoreRules+1), strings.Repeat("/", 4098)} {
		_, err := parseIgnore(text, 0, nil)
		require.Error(t, err)
	}
}
