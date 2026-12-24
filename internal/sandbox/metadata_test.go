package sandbox

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicNameBoundaries(t *testing.T) {
	for _, name := range []string{"a", "0", "my-frontend-2", strings.Repeat("x", 63)} {
		require.NoError(t, ValidateName(name))
	}
	for _, name := range []string{"", "-a", "a-", "Abc", "é", "x_y", "nested.host", " x", "a\n", "sbx-123", strings.Repeat("x", 64)} {
		require.ErrorIs(t, ValidateName(name), ErrInvalidInput, name)
	}
}

func TestParseTagsBoundaries(t *testing.T) {
	key, value := strings.Repeat("a", 63), strings.Repeat("é", 128)
	got, err := ParseTags([]string{"app.env=dev,local=1", "build-id=", key + "=" + value})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"app.env": "dev,local=1", "build-id": "", key: value}, got)
	for _, pairs := range [][]string{{"missing"}, {"=empty"}, {"x=a", "x=b"}, {"k=\xff"}, {"k=\x1b[31m"}, {"k=a\n"}, {"-x=a"}, {key + "b=c"}, {"k=" + value + "a"}} {
		_, err := ParseTags(pairs)
		require.ErrorIs(t, err, ErrInvalidInput, pairs)
	}
	tags := map[string]string{}
	for i := range 32 {
		tags[string('A'+rune(i%26))+strings.Repeat("x", i)] = ""
	}
	require.NoError(t, ValidateTags(tags))
	tags["extra"] = "v"
	require.ErrorIs(t, ValidateTags(tags), ErrInvalidInput)
}

func FuzzSandboxMetadata(f *testing.F) {
	f.Add("app-12", "key=1,2=3")
	f.Add("sbx-123", "\n=\x00")
	f.Fuzz(func(t *testing.T, name, pair string) {
		if ValidateName(name) == nil {
			require.LessOrEqual(t, len(name), 63)
			require.NotContains(t, name, ".")
			require.Equal(t, strings.ToLower(name), name)
			require.Equal(t, name, strings.Trim(name, "-"))
		}
		tags, err := ParseTags([]string{pair})
		if err == nil {
			require.Len(t, tags, 1)
			for k, v := range tags {
				require.Equal(t, pair, k+"="+v)
			}
			_, err = ParseTags([]string{pair, pair})
			require.ErrorIs(t, err, ErrInvalidInput)
		}
	})
}
