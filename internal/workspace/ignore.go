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
type ignoreRules struct {
	parent     *ignoreRules
	count      int
	names      map[string]ignoreMatch
	extensions map[string]ignoreMatch
	patterns   []ignoreRule
}

type ignoreMatch struct {
	order   int
	include bool
}

type ignoreRule struct {
	ignoreMatch
	parts    []string
	depth    int
	anchored bool
	dirOnly  bool
}

const (
	maxIgnoreBytes = 1 << 20
	maxIgnoreRules = 10000
)

func readIgnore(dir *os.Root, depth int, rules *ignoreRules) (*ignoreRules, error) {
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

func parseIgnore(data string, depth int, parent *ignoreRules) (*ignoreRules, error) {
	rules := &ignoreRules{parent: parent}
	if parent != nil {
		rules.count = parent.count
	}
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
		if rules.count == maxIgnoreRules || len(line) > 4096 || strings.ContainsRune(line, 0) {
			return nil, errors.New("invalid or excessive .gitignore rules")
		}
		rules.count++
		r.order = rules.count
		// Index only unanchored basenames and single extensions. Escapes,
		// directory constraints and compound globs keep path.Match semantics.
		if !r.dirOnly && !strings.ContainsAny(line, `/\?[`) {
			if !strings.Contains(line, "*") {
				if rules.names == nil {
					rules.names = make(map[string]ignoreMatch)
				}
				rules.names[line] = r.ignoreMatch
				continue
			}
			if strings.HasPrefix(line, "*.") && !strings.ContainsAny(line[2:], ".*") {
				if rules.extensions == nil {
					rules.extensions = make(map[string]ignoreMatch)
				}
				rules.extensions[line[1:]] = r.ignoreMatch
				continue
			}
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
		rules.patterns = append(rules.patterns, r)
	}
	return rules, nil
}

func ignored(rules *ignoreRules, name string, dir bool) bool {
	base := name[strings.LastIndexByte(name, '/')+1:]
	var parts []string
	for ; rules != nil; rules = rules.parent {
		// The last matching rule wins. Only later globs can override an
		// indexed hit, and child rules always take priority over parents.
		last := rules.names[base]
		if ext := rules.extensions[path.Ext(base)]; ext.order > last.order {
			last = ext
		}
		for i := len(rules.patterns) - 1; i >= 0; i-- {
			r := &rules.patterns[i]
			if r.order < last.order {
				break
			}
			if r.dirOnly && !dir {
				continue
			}
			target := []string{base}
			if r.anchored {
				if parts == nil {
					parts = strings.Split(name, "/")
				}
				target = parts[r.depth:]
			}
			if matchParts(r.parts, target) {
				return !r.include
			}
		}
		if last.order != 0 {
			return !last.include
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
