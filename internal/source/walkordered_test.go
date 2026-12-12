package source

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// walkTree builds a tree whose walk order differs from a sort of full paths:
// a directory "Mod" goes before "Mod-1.bsl" and "Mod.bsl".
func walkTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range []string{
		"Catalogs/Mod/Ext/ObjectModule.bsl", "Catalogs/Mod/Forms/Форма/Ext/Form/Module.bsl",
		"Catalogs/Mod.bsl", "Catalogs/Mod-1.bsl", "Catalogs/mod.bsl", "Catalogs/Мод.bsl",
		"Catalogs/dir.bsl/Inner.bsl", "Catalogs/Пустой/.keep", "Configuration.xml",
		"Documents/А/Ext/ObjectModule.bsl", "Documents/Б/Ext/ObjectModule.bsl", "Documents/Б.xml",
		"Documents/а/Ext/ManagerModule.bsl",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(rel), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	for i := 0; i < 40; i++ {
		if err := os.MkdirAll(filepath.Join(root, "Many", fmt.Sprintf("D%02d", i), "Ext"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "Empty"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	return root
}

// TestWalkOrderedCallsLikeWalkDir: walkOrdered makes the same calls as
// filepath.WalkDir, in the same order, with the same result, including the
// SkipDir and SkipAll answers and an error that stops the walk.
func TestWalkOrderedCallsLikeWalkDir(t *testing.T) {
	root := walkTree(t)
	stop := errors.New("stop")
	answer := func(rules map[string]error) func(rel string) error {
		return func(rel string) error { return rules[rel] }
	}
	for _, tc := range []struct {
		name   string
		root   string
		answer func(rel string) error
	}{
		{"whole tree", root, answer(nil)},
		{"skip a directory", root, answer(map[string]error{"Catalogs/Mod": filepath.SkipDir})},
		{"skip from a file", root, answer(map[string]error{"Catalogs/Mod-1.bsl": filepath.SkipDir})},
		{"skip the root", root, answer(map[string]error{".": filepath.SkipDir})},
		{"skip all", root, answer(map[string]error{"Documents/А": filepath.SkipAll})},
		{"error stops", root, answer(map[string]error{"Documents/Б/Ext/ObjectModule.bsl": stop})},
		{"root is a file", filepath.Join(root, "Configuration.xml"), answer(nil)},
		{"root is missing", filepath.Join(root, "Нет"), answer(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := func(calls *[]string) fs.WalkDirFunc {
				return func(path string, d fs.DirEntry, err error) error {
					rel, _ := filepath.Rel(tc.root, path)
					rel = filepath.ToSlash(rel)
					call := fmt.Sprintf("%s dir=%v err=%v", rel, d != nil && d.IsDir(), err)
					if d != nil {
						call += " name=" + d.Name()
					}
					*calls = append(*calls, call)
					if err != nil {
						return err
					}
					return tc.answer(rel)
				}
			}
			var want, got []string
			wantErr := filepath.WalkDir(tc.root, record(&want))
			for _, workers := range []int{1, 2, 16} {
				got = got[:0]
				gotErr := walkOrdered(tc.root, workers, record(&got))
				if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
					t.Fatalf("workers=%d: error %v, want %v", workers, gotErr, wantErr)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("workers=%d: calls differ\n got: %s\nwant: %s", workers, strings.Join(got, "\n      "), strings.Join(want, "\n      "))
				}
			}
		})
	}
}
