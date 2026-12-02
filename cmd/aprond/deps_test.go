package main

import (
	"flag"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/deps.txt with the packages aprond imports now")

// TestDependencies keeps the list of packages the aprond binary is built
// from in testdata/deps.txt, so that a change which brings in a new
// dependency shows it in review: the packages of other modules, and the
// standard library's packages other than internal and vendored ones, and
// runtime/cgo, which depends on CGO_ENABLED. The module's own packages are
// left out. Run
//
//	go test ./cmd/aprond -run Dependencies -update
//
// to rewrite the list after such a change. The test also fails when the
// binary imports a testing package: package testing, or one whose name
// ends in "test" (httptest, aprondtest, ...), the standard library's
// internal ones aside.
func TestDependencies(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command to list the dependencies with")
	}
	out, err := exec.Command(gobin, "list", "-deps", "-f", "{{.ImportPath}} {{.Standard}}", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	const module = "github.com/apron-chat/apron-server-go"
	var deps []string
	for line := range strings.Lines(strings.TrimSpace(string(out))) {
		path, standard, _ := strings.Cut(strings.TrimSpace(line), " ")
		internal := standard == "true" && (strings.HasPrefix(path, "internal/") || strings.Contains(path, "/internal/") ||
			strings.HasPrefix(path, "vendor/"))
		name := path[strings.LastIndex(path, "/")+1:]
		if path == "testing" || strings.HasPrefix(path, "testing/") || (strings.HasSuffix(name, "test") && !internal) {
			t.Errorf("aprond imports %s, a package for tests", path)
		}
		// runtime/cgo comes with how the binary is built (CGO_ENABLED),
		// not with what it imports: a static build leaves it out.
		if internal || path == "runtime/cgo" || path == module || strings.HasPrefix(path, module+"/") {
			continue
		}
		deps = append(deps, path)
	}
	slices.Sort(deps)
	got := strings.Join(deps, "\n") + "\n"
	const golden = "testdata/deps.txt"
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got == string(want) {
		return
	}
	have := strings.Fields(string(want))
	for _, path := range deps {
		if !slices.Contains(have, path) {
			t.Errorf("aprond now imports %s", path)
		}
	}
	for _, path := range have {
		if !slices.Contains(deps, path) {
			t.Errorf("aprond no longer imports %s", path)
		}
	}
	t.Errorf("the dependencies are not those in %s; run go test ./cmd/aprond -run Dependencies -update if the change is meant", golden)
}
