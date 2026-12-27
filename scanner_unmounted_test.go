package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestScanKeepsCatalogWhenRootIsEmpty(t *testing.T) {
	srv, _, designsDir, _ := setupTestServer(t, "")
	ctx := context.Background()
	dir := filepath.Join(designsDir, "bracket")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.stl"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.scanner.ScanAll(ctx); err != nil {
		t.Fatal(err)
	}

	// An unmounted share leaves an empty mount point behind.
	if err := os.Rename(designsDir, designsDir+".unmounted"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(designsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rep, err := srv.scanner.ScanAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := srv.store.ListModels(ctx, ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ModelsRemoved != 0 || res.Total != 1 {
		t.Fatalf("empty root hid models: removed=%d total=%d", rep.ModelsRemoved, res.Total)
	}
}
