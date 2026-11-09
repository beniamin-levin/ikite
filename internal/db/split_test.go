package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitSQLIgnoresCommentSemicolons(t *testing.T) {
	got := splitSQL("-- by location and\n-- date; without this\nALTER TABLE t ADD x INT;  -- note\nUPDATE t SET x = 1; -- last\n")
	want := []string{"ALTER TABLE t ADD x INT", "UPDATE t SET x = 1"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// Every migration must split into statements that start with SQL, never with
// the tail of a comment or a comment alone.
func TestMigrationsSplitCleanly(t *testing.T) {
	paths, _ := filepath.Glob("../../migrations/*.sql")
	if len(paths) == 0 {
		t.Skip("no migrations dir")
	}
	for _, p := range paths {
		raw, _ := os.ReadFile(p)
		for _, st := range splitSQL(string(raw)) {
			switch w := strings.ToUpper(strings.Fields(st)[0]); w {
			case "CREATE", "ALTER", "INSERT", "UPDATE", "DELETE", "DROP", "SET", "REPLACE", "RENAME", "PREPARE", "EXECUTE", "DEALLOCATE":
			default:
				t.Errorf("%s: statement starts with %q: %.60q", filepath.Base(p), w, st)
			}
		}
	}
}
