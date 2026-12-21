package gemini

import (
	"testing"
)

// TestObserveCatalogPreservesMultiTierRenameHashes 验证同一公开 ID 在 Pro 与 Ultra 上 hash 不同时两个层级都改名后，旧 ID 在两个层级的目录中都解析到各自的当前模型，目录还是旧 ID 的账号用新 ID 也能解析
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

	// Pro 账号的 gemini-4-neon（hash e6fa609c3fa255c0）改名为 gemini-neon
	observeCatalog("pro-acc", "pro", makeCatalog("gemini-4-neon", "e6fa609c3fa255c0"))
	observeCatalog("pro-acc", "pro", makeCatalog("gemini-neon", "e6fa609c3fa255c0"))

	// Ultra 账号的 gemini-4-neon（hash 797f3d0293f288ad）改名为 gemini-neon
	observeCatalog("ultra-acc", "ultra", makeCatalog("gemini-4-neon", "797f3d0293f288ad"))
	observeCatalog("ultra-acc", "ultra", makeCatalog("gemini-neon", "797f3d0293f288ad"))

	proCatalog := makeCatalog("gemini-neon", "e6fa609c3fa255c0")
	ultraCatalog := makeCatalog("gemini-neon", "797f3d0293f288ad")
	staleCatalog := makeCatalog("gemini-4-neon", "e6fa609c3fa255c0")

	if got, err := proCatalog.Resolve("gemini-4-neon"); err != nil || got.Hash != "e6fa609c3fa255c0" {
		t.Fatalf("pro Resolve(gemini-4-neon) = (%+v, %v), want hash e6fa609c3fa255c0", got, err)
	}
	if got, err := ultraCatalog.Resolve("gemini-4-neon"); err != nil || got.Hash != "797f3d0293f288ad" {
		t.Fatalf("ultra Resolve(gemini-4-neon) = (%+v, %v), want hash 797f3d0293f288ad", got, err)
	}
	if got, err := staleCatalog.Resolve("gemini-neon"); err != nil || got.ID != "gemini-4-neon" {
		t.Fatalf("stale Resolve(gemini-neon) = (%+v, %v), want gemini-4-neon", got, err)
	}
}
