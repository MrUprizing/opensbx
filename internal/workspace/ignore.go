package workspace

import (
	"errors"
	"io"
	"os"
	"path"
	"strings"

	"opensbx/internal/transfer"
)

// Protected reports mandatory exclusions for slash-separated relative paths,
// independent of source and of any project-controlled ignore rules.
func Protected(name string) bool {
	var parent string
	for component := range strings.SplitSeq(name, "/") {
		part := strings.ToLower(strings.TrimRight(component, ". "))
		switch part {
		case ".git", ".opensbx", ".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker", ".direnv",
			".git-credentials", ".gitconfig", ".netrc", "_netrc", ".npmrc", ".pypirc", ".yarnrc", ".yarnrc.yml",
			".htpasswd", ".pgpass", ".my.cnf", "auth.json", ".credentials", "credentials",
			"credentials.json", "credentials.yml", "credentials.yaml", "credentials.toml", "credentials.ini",
			".secrets", "secrets", "secrets.json", "secrets.yaml", "secrets.yml", "secrets.toml",
			"application_default_credentials.json", "service-account.json", "service_account.json",
			"id_rsa", "id_dsa", "id_ed25519", "id_ecdsa", "id_ecdsa_sk", "id_ed25519_sk",
			"node_modules", "bower_components", ".npm", ".pnpm", ".pnpm-store", "vendor", "venv", ".venv",
			"__pycache__", "__pypackages__", "site-packages", ".tox":
			return true
		}
		if strings.HasPrefix(part, ".env") || strings.HasPrefix(part, ".api.key-") ||
			strings.HasPrefix(part, ".credentials.") || strings.HasPrefix(part, ".secrets.") ||
			strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".pem") ||
			strings.HasSuffix(part, ".p12") || strings.HasSuffix(part, ".pfx") ||
			strings.HasSuffix(part, ".ppk") || strings.HasSuffix(part, ".jks") {
			return true
		}
		switch parent + "/" + part {
		case ".config/gcloud", ".config/gh", ".yarn/cache", ".yarn/unplugged":
			return true
		}
		parent = part
	}
	return false
}

// Each directory is tested before descent, so a negation can only restore a
// child if its parent was included. Match each rule against the current entry,
// never against an already included ancestor.
type ignoreRule struct {
	parts    []string
	depth    int
	anchored bool
	dirOnly  bool
	include  bool
}

const (
	maxIgnoreBytes = 1 << 20
	maxIgnoreRules = 10000
)

func readIgnore(dir *os.Root, depth int, rules []ignoreRule) ([]ignoreRule, error) {
	const file = ".gitignore"
	info, err := dir.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return rules, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := transfer.OpenTarSource(dir, file, info)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxIgnoreBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxIgnoreBytes || int64(len(data)) != info.Size() {
		return nil, errors.New(".gitignore exceeded size limit or changed during selection")
	}
	return parseIgnore(strings.TrimPrefix(string(data), "\ufeff"), depth, rules)
}

func parseIgnore(data string, depth int, rules []ignoreRule) ([]ignoreRule, error) {
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "#") {
			continue
		}
		for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, `\ `) {
			line = line[:len(line)-1]
		}
		var r ignoreRule
		line, r.include = strings.CutPrefix(line, "!")
		line, r.dirOnly = strings.CutSuffix(line, "/")
		if line == "" {
			continue
		}
		if len(rules) == maxIgnoreRules || len(line) > 4096 || strings.ContainsRune(line, 0) {
			return nil, errors.New("invalid or excessive .gitignore rules")
		}
		r.depth = depth
		r.anchored = strings.Contains(line, "/")
		r.parts = strings.Split(strings.TrimPrefix(line, "/"), "/")
		for i, part := range r.parts {
			// Git and path.Match use different negated character classes.
			part = strings.ReplaceAll(part, "[!", "[^")
			if _, err := path.Match(part, ""); err != nil {
				return nil, errors.New("invalid .gitignore pattern")
			}
			r.parts[i] = part
		}
		rules = append(rules, r)
	}
	return rules, nil
}

func ignored(rules []ignoreRule, name string, dir bool) bool {
	parts := strings.Split(name, "/")
	for i := len(rules) - 1; i >= 0; i-- {
		r := rules[i]
		if r.dirOnly && !dir {
			continue
		}
		target := parts[r.depth:]
		if !r.anchored {
			target = parts[len(parts)-1:]
		}
		if matchParts(r.parts, target) {
			return !r.include
		}
	}
	return false
}

// A middle ** may consume zero or more directories. A final /** matches
// descendants only. Retry from the latest ** without recursive backtracking.
func matchParts(pattern, parts []string) bool {
	i, j, star, retry := 0, 0, -1, 0
	for j < len(parts) {
		if i < len(pattern) {
			if pattern[i] == "**" {
				if i == len(pattern)-1 {
					return true
				}
				i++
				star, retry = i, j
				continue
			}
			if ok, _ := path.Match(pattern[i], parts[j]); ok {
				i++
				j++
				continue
			}
		}
		if star < 0 {
			return false
		}
		retry++
		i, j = star, retry
	}
	return i == len(pattern)
}
