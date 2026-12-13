package main

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestWantSchemaIsNewestMigration(t *testing.T) {
	files, err := filepath.Glob("../../../db/migrations/*.up.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("migrations: %v %d", err, len(files))
	}
	newest := 0
	for _, f := range files {
		n, err := strconv.Atoi(strings.SplitN(filepath.Base(f), "_", 2)[0])
		if err != nil {
			t.Fatal(err)
		}
		newest = max(newest, n)
	}
	if newest != wantSchema {
		t.Fatalf("wantSchema is %d, newest migration is %d", wantSchema, newest)
	}
}
