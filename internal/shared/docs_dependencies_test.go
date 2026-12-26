package shared

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// docs/_docs/dependencies.md is what somebody reads before deciding to run
// easywall, so it has to be the whole list and nothing that is gone. Nobody
// remembers a page when Renovate or a refactoring changes go.mod.
func TestTheDependenciesPageIsTheWholeList(t *testing.T) {
	page := repoFile(t, "docs", "_docs", "dependencies.md")

	want := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\t(\S+) v\S+`).FindAllStringSubmatch(repoFile(t, "go.mod"), -1) {
		want[m[1]] = true
	}
	var npm struct{ Dependencies, DevDependencies map[string]string }
	if err := json.Unmarshal([]byte(repoFile(t, "package.json")), &npm); err != nil {
		t.Fatal(err)
	}
	for _, deps := range []map[string]string{npm.Dependencies, npm.DevDependencies} {
		for name := range deps {
			want[name] = true
		}
	}
	depends := regexp.MustCompile(`(?m)^Depends: (.*)$`).FindStringSubmatch(repoFile(t, "debian", "control"))
	apk := regexp.MustCompile(`apk add --no-cache ([a-z0-9 -]+)`).FindStringSubmatch(repoFile(t, "Dockerfile"))
	if len(want) < 20 || depends == nil || apk == nil {
		t.Fatalf("read %d modules, Depends %v, apk %v: a source changed shape", len(want), depends, apk)
	}
	for _, name := range append(strings.Split(depends[1], ", "), strings.Fields(apk[1])...) {
		if !strings.HasPrefix(name, "${") {
			want[name] = true
		}
	}

	for name := range want {
		if !strings.Contains(page, "`"+name+"`") {
			t.Errorf("dependencies.md does not name %s", name)
		}
	}
	for _, m := range regexp.MustCompile("`((?:github\\.com|golang\\.org)/[^`]+)`").FindAllStringSubmatch(page, -1) {
		if !want[m[1]] {
			t.Errorf("dependencies.md names %s, which go.mod no longer does", m[1])
		}
	}
	if v := regexp.MustCompile(`\bv?\d+\.\d+\.\d+\b`).FindString(page); v != "" {
		t.Errorf("dependencies.md states the version %s; it promises to state none", v)
	}
}
