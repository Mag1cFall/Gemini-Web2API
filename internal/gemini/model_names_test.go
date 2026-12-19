package gemini

import (
	"testing"
)

func TestObserveCatalogPreservesMultiTierRenameHashes(t *testing.T) {
	modelNames.Lock()
	savedRenames := modelNames.renames
	savedCatalogs := modelNames.catalogs
	savedStore := modelNames.store
	modelNames.renames = nil
	modelNames.catalogs = nil
	modelNames.store = nil
	modelNames.Unlock()
	t.Cleanup(func() {
		modelNames.Lock()
		modelNames.renames = savedRenames
		modelNames.catalogs = savedCatalogs
		modelNames.store = savedStore
		modelNames.Unlock()
	})

	makeCatalog := func(id, hash string) ModelCatalog {
		m := Model{ID: id, Hash: hash, Mode: 3, Position: "chat/3"}
		return ModelCatalog{
			models: []Model{m},
			lookup: map[string]int{id: 0},
		}
	}

	// Pro account initially has gemini-4-neon (hash e6fa609c3fa255c0), then renames to gemini-neon
	observeCatalog("pro-acc", "pro", makeCatalog("gemini-4-neon", "e6fa609c3fa255c0"))
	observeCatalog("pro-acc", "pro", makeCatalog("gemini-neon", "e6fa609c3fa255c0"))

	// Ultra account initially has gemini-4-neon (hash 797f3d0293f288ad), then renames to gemini-neon
	observeCatalog("ultra-acc", "ultra", makeCatalog("gemini-4-neon", "797f3d0293f288ad"))
	observeCatalog("ultra-acc", "ultra", makeCatalog("gemini-neon", "797f3d0293f288ad"))

	proCatalog := makeCatalog("gemini-neon", "e6fa609c3fa255c0")
	ultraCatalog := makeCatalog("gemini-neon", "797f3d0293f288ad")
	unrelatedCatalog := makeCatalog("gemini-neon", "deadbeef00000000")

	if got, err := proCatalog.Resolve("gemini-4-neon"); err != nil || got.Hash != "e6fa609c3fa255c0" {
		t.Fatalf("pro Resolve(gemini-4-neon) = (%+v, %v), want hash e6fa609c3fa255c0", got, err)
	}
	if got, err := ultraCatalog.Resolve("gemini-4-neon"); err != nil || got.Hash != "797f3d0293f288ad" {
		t.Fatalf("ultra Resolve(gemini-4-neon) = (%+v, %v), want hash 797f3d0293f288ad", got, err)
	}
	if _, err := unrelatedCatalog.Resolve("gemini-4-neon"); err == nil {
		t.Fatalf("unrelated hash should not match rename record")
	}
}
