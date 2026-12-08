// SPDX-License-Identifier: AGPL-3.0-only

package sysexec

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The operations are tested against the fake runner, which never consults the allowlist: this scan catches a
// program an operation starts that the real runner would refuse (agent 0.7.0 shipped without smartctl).
func TestOperationsStartOnlyAllowedPrograms(t *testing.T) {
	call := regexp.MustCompile(`\b(Run|Op|run)\(([^"\n]*?)"([a-z][a-z0-9_.-]*)"`)
	root := filepath.Join("..", "..", "ops")
	seen := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range call.FindAllStringSubmatch(string(src), -1) {
			if strings.Contains(m[2], "append(") {
				continue // arguments of a program, as the rclone runner of the cloud operations takes them
			}
			seen++
			if !slices.Contains(Programs, m[3]) {
				t.Errorf("%s starts %q, which is not in Programs", path, m[3])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 10 {
		t.Fatalf("the scan found only %d program calls: the pattern no longer matches the code", seen)
	}
}
