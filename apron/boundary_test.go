package apron_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// The packages both sides use, which a client imports, import nothing of
// the server's: only the standard library, package apron, its internal
// packages, packages sharecheck and feed, the extensions under ext/, and
// the WebSocket package. The extensions are such packages too (package
// ext's convention), so that a bridge or a gateway without the engine
// imports them: remote, ext:remote, which a client reads and linked
// servers apply; and the others, which ext's package doc lists.
var clientPackages = []string{".", "./archive", "./bot", "./client", "./feed", "./ext/commandlist", "./ext/editors", "./ext/emoji", "./ext/limits", "./ext/media", "./ext/pushfilters", "./ext/remote", "./ext/settings"}

// No package a program is built with imports package testing, which
// package sharecheck tells a test binary without.
var programPackages = append([]string{"./server", "./server/commands", "./sharecheck"}, clientPackages...)

// Every package under apron/, the engine and the test helpers included,
// imports only the standard library, the packages under apron/, and the
// WebSocket package: nothing of aprond's, nor its dependencies, so that a
// program that embeds the protocol builds none of them, though they are
// one module.
var embeddedPackages = []string{"./..."}

func TestBoundary(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command to list the dependencies with")
	}
	const apron = "github.com/apron-chat/apron-server-go/apron"
	websocket := func(path string) bool {
		return path == "github.com/coder/websocket" || strings.HasPrefix(path, "github.com/coder/websocket/")
	}
	allowed := func(path string) bool {
		return path == apron ||
			strings.HasPrefix(path, apron+"/internal/") || strings.HasPrefix(path, apron+"/ext/") || path == apron+"/sharecheck" || path == apron+"/feed" || websocket(path)
	}
	for _, pkg := range programPackages {
		client := slices.Contains(clientPackages, pkg)
		cmd := exec.Command(gobin, "list", "-deps", "-f", "{{.ImportPath}} {{.Standard}}", pkg)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list -deps %s: %v", pkg, err)
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		// The last one is the package itself.
		self, _, _ := strings.Cut(lines[len(lines)-1], " ")
		for _, line := range lines[:len(lines)-1] {
			path, standard, _ := strings.Cut(line, " ")
			if path == "testing" || client && standard != "true" && !allowed(path) {
				t.Errorf("%s imports %s", self, path)
			}
		}
	}
	// With -test, so that the test helpers' and the tests' own imports
	// count too.
	args := append([]string{"list", "-deps", "-test", "-f", "{{.ImportPath}} {{.Standard}}"}, embeddedPackages...)
	out, err := exec.Command(gobin, args...).Output()
	if err != nil {
		t.Fatalf("go list -deps -test %v: %v", embeddedPackages, err)
	}
	for line := range strings.Lines(strings.TrimSpace(string(out))) {
		path, standard, _ := strings.Cut(strings.TrimSpace(line), " ")
		// A package as its tests build it lists as "p [p.test]", its test
		// binary as "p.test", and its external tests as "p_test".
		path, _, _ = strings.Cut(path, " ")
		path = strings.TrimSuffix(strings.TrimSuffix(path, ".test"), "_test")
		if standard != "true" && path != apron && !strings.HasPrefix(path, apron+"/") && !websocket(path) {
			t.Errorf("a package under apron/ imports %s", path)
		}
	}
}
