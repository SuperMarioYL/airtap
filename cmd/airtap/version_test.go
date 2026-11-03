package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestVersionSurfacesAgree is the drift guard for every version surface this
// repo ships (fix-airtapd-version-surface-and-lockstep). Version drift — VERSION
// bumped while a binary constant, the site's product-version key or one README
// locale lags behind — is the recurring release defect; this test makes it a red
// build instead of a live inconsistency. It reads the surfaces from the repo
// root (two levels up from cmd/airtap) and fails on the first disagreement.
func TestVersionSurfacesAgree(t *testing.T) {
	root := filepath.Join("..", "..")
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(b)
	}

	// 1. VERSION is the release's single source of truth.
	fileVersion := strings.TrimSpace(read("VERSION"))
	if fileVersion == "" {
		t.Fatal("VERSION is empty")
	}

	// 2. The thin client's stamped constant.
	if version != fileVersion {
		t.Fatalf("cmd/airtap main.version = %q, VERSION = %q", version, fileVersion)
	}

	// 3. The daemon's stamped constant (it had none before v0.8.0, which made
	//    the goreleaser -X main.version ldflag a silent no-op).
	daemonSrc := read(filepath.Join("cmd", "airtapd", "main.go"))
	if m := regexp.MustCompile(`(?m)^var version = "([^"]+)"$`).FindStringSubmatch(daemonSrc); m == nil {
		t.Fatal("cmd/airtapd/main.go has no `var version = \"...\"` declaration for the release ldflag to stamp")
	} else if m[1] != fileVersion {
		t.Fatalf("cmd/airtapd main.version = %q, VERSION = %q", m[1], fileVersion)
	}

	// 4. The site's product-version keys, in this repo's v-prefixed style.
	var site struct {
		ContentVersion string `json:"content_version"`
		Meta           struct {
			ContentVersion string `json:"content_version"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(read(filepath.Join("web", "site.json"))), &site); err != nil {
		t.Fatalf("parse web/site.json: %v", err)
	}
	for name, got := range map[string]string{
		"web/site.json content_version":      site.ContentVersion,
		"web/site.json meta.content_version": site.Meta.ContentVersion,
	} {
		if got != "v"+fileVersion {
			t.Fatalf("%s = %q, want %q", name, got, "v"+fileVersion)
		}
	}

	// 5. Every README locale describes the current release (a stale non-default
	//    locale is the classic miss).
	for _, f := range []string{"README.md", "README.en.md"} {
		if !strings.Contains(read(f), "v"+fileVersion) {
			t.Fatalf("%s does not mention the current release %q (stale locale)", f, "v"+fileVersion)
		}
	}
}
