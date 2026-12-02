package migrations

import (
	"io/fs"
	"strings"
	"testing"
)

func TestMigrationNumericPrefixesAreUnique(t *testing.T) {
	entries, err := fs.ReadDir(Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		prefix, _, ok := strings.Cut(name, "_")
		if !ok || len(prefix) != 6 {
			t.Fatalf("invalid migration filename: %s", name)
		}
		// 000006 has two historical migrations whose SHA-256 checksums are frozen in schema_migrations.
		if prev, dup := seen[prefix]; dup && prefix != "000006" {
			t.Fatalf("duplicate migration prefix %s: %s and %s", prefix, prev, name)
		}
		seen[prefix] = name
	}
}
