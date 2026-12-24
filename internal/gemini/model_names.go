package gemini

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

// DefaultModelID 是解析为各账号官方默认模型的公开 ID
const DefaultModelID = "gemini-default"

// CatalogEntry 是账号目录中一个位置键上的公开 ID 与模型 hash
type CatalogEntry struct {
	Position string `json:"position"`
	ID       string `json:"id"`
	Hash     string `json:"hash,omitempty"`
}

// AccountCatalog 是账号最近一次读取的目录：层级、各位置键上的公开 ID、上锁的公开 ID 与最近一次临时对话回报的型号名
type AccountCatalog struct {
	Tier           string         `json:"tier"`
	Entries        []CatalogEntry `json:"entries"`
	Locked         []string       `json:"locked,omitempty"`
	TemporaryModel string         `json:"temporary_model,omitempty"`
}

// ModelRename 是一条改名记录：同一账号前后两次同层级目录中同一位置模型 hash 相同而公开 ID 变化，Current 是改名后的当前 ID
type ModelRename struct {
	Current string `json:"current"`
}

// ModelNameStore 保存公开 ID 的改名记录与各账号最近一次读取的目录
type ModelNameStore interface {
	LoadModelNames() (renames map[string]ModelRename, catalogs map[string]AccountCatalog, err error)
	SaveModelNames(accountID string, catalog AccountCatalog, renames map[string]ModelRename) error
}

// modelNames 是进程内的改名记录（旧 ID 到当前 ID）、各账号最近一次读取的目录与由两者算出的同一模型名字分组
var modelNames struct {
	sync.RWMutex
	renames  map[string]ModelRename
	catalogs map[string]AccountCatalog
	// groups 是每个公开 ID 所在分组的全部 ID（已排序）：改名记录两端，以及各账号目录中层级、位置与 hash 都相同的 ID 在同一组
	groups map[string][]string
	store  ModelNameStore
}

// LoadModelNames 从 store 读入改名记录与各账号最近的目录，之后读到的目录写回 store
func LoadModelNames(store ModelNameStore) error {
	loaded, catalogs, err := store.LoadModelNames()
	if err != nil {
		return err
	}
	renames := make(map[string]ModelRename, len(loaded))
	for old, rename := range loaded {
		if rename.Current != "" {
			renames[old] = rename
		}
	}
	modelNames.Lock()
	defer modelNames.Unlock()
	modelNames.renames, modelNames.catalogs, modelNames.store = renames, catalogs, store
	rebuildGroups()
	return nil
}

// rebuildGroups 按改名记录与各账号目录重算 modelNames.groups
//
// 调用方持有 modelNames 的写锁
func rebuildGroups() {
	parent := make(map[string]string)
	var find func(string) string
	find = func(id string) string {
		if parent[id] == "" || parent[id] == id {
			parent[id] = id
			return id
		}
		root := find(parent[id])
		parent[id] = root
		return root
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[max(ra, rb)] = min(ra, rb)
		}
	}
	for old, rename := range modelNames.renames {
		union(old, rename.Current)
	}
	first := make(map[string]string)
	for _, catalog := range modelNames.catalogs {
		for _, entry := range catalog.Entries {
			if entry.Hash == "" {
				continue
			}
			key := catalog.Tier + "\x00" + entry.Position + "\x00" + entry.Hash
			if seen, ok := first[key]; ok {
				union(seen, entry.ID)
			} else {
				first[key] = entry.ID
			}
		}
	}
	members := make(map[string][]string)
	for id := range parent {
		root := find(id)
		members[root] = append(members[root], id)
	}
	modelNames.groups = make(map[string][]string)
	for _, ids := range members {
		if len(ids) < 2 {
			continue
		}
		slices.Sort(ids)
		for _, id := range ids {
			modelNames.groups[id] = ids
		}
	}
}

// NormalizeModelID 返回去掉首尾空白、Gemini API 的 models/ 前缀、社区通用的 google/ 前缀与 Claude Code 1M 上下文模式的 [1m] 后缀并转为小写的模型 ID
func NormalizeModelID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.TrimSuffix(value, "[1m]")
	value = strings.TrimPrefix(value, "models/")
	return strings.TrimPrefix(value, "google/")
}

// CanonicalModelID 返回规范化后的模型 ID，有改名记录时为改名后的当前 ID
func CanonicalModelID(value string) string {
	id := NormalizeModelID(value)
	if rename, ok := renamedModel(id); ok {
		return rename.Current
	}
	return id
}

// SameModelIDs 返回与 value 指同一模型的全部公开 ID（含它自己，已排序）：改名记录两端，以及各账号目录中层级、位置与 hash 都相同的 ID
func SameModelIDs(value string) []string {
	id := NormalizeModelID(value)
	modelNames.RLock()
	defer modelNames.RUnlock()
	if ids, ok := modelNames.groups[id]; ok {
		return slices.Clone(ids)
	}
	return []string{id}
}

// ModelGroup 返回 value 所在同一模型分组的标识，即 SameModelIDs 中最小的 ID
func ModelGroup(value string) string {
	return SameModelIDs(value)[0]
}

// renamedModel 返回旧 ID 改名后的当前 ID
func renamedModel(id string) (ModelRename, bool) {
	modelNames.RLock()
	defer modelNames.RUnlock()
	rename, ok := modelNames.renames[id]
	return rename, ok
}

// ModelRenames 返回改名记录的副本，键为旧 ID，值为当前 ID
func ModelRenames() map[string]ModelRename {
	modelNames.RLock()
	defer modelNames.RUnlock()
	return maps.Clone(modelNames.renames)
}

// AccountCatalogs 返回各账号最近一次读取的目录副本
func AccountCatalogs() map[string]AccountCatalog {
	modelNames.RLock()
	defer modelNames.RUnlock()
	return maps.Clone(modelNames.catalogs)
}

// ObserveCatalog 把账号当前的目录与层级交给 observeCatalog，尚未初始化时不做任何事
func (c *Client) ObserveCatalog() {
	bootstrap, err := c.bootstrapSnapshot()
	if err != nil {
		return
	}
	observeCatalog(c.accountID, c.tierFor(bootstrap), bootstrap.Catalog)
}

// RememberedTemporaryModel 返回 accountID 最近一次持久化记录的临时对话回报型号名，没有时为空
func RememberedTemporaryModel(accountID string) string {
	modelNames.RLock()
	defer modelNames.RUnlock()
	return modelNames.catalogs[accountID].TemporaryModel
}

// SaveTemporaryModel 记录 accountID 最近一次临时对话回报的型号名并持久化到 store
func SaveTemporaryModel(accountID, name string) {
	name = strings.TrimSpace(name)
	if accountID == "" || name == "" {
		return
	}
	modelNames.Lock()
	defer modelNames.Unlock()
	if modelNames.renames == nil {
		modelNames.renames = make(map[string]ModelRename)
	}
	if modelNames.catalogs == nil {
		modelNames.catalogs = make(map[string]AccountCatalog)
	}
	current := modelNames.catalogs[accountID]
	if current.TemporaryModel == name {
		return
	}
	current.TemporaryModel = name
	modelNames.catalogs[accountID] = current
	if modelNames.store != nil {
		if err := modelNames.store.SaveModelNames(accountID, current, modelNames.renames); err != nil {
			logging.Warn(accountID, "保存模型目录与改名记录失败", "错误", err)
		}
	}
}

// observeCatalog 记录账号读到的目录并重算同一模型的名字分组
//
// 只与该账号上次同层级的目录比较：同一位置 hash 相同、ID 由 A 变为 B、A 不在新目录且 B 不在旧目录时记 A 改名为 B，指向 A 的记录改指 B；两端已指向同一当前 ID（含 B 已记为改名到 A 的名称交替）时不改记录
func observeCatalog(accountID, tier string, catalog ModelCatalog) {
	current := AccountCatalog{Tier: tier, Locked: slices.Clone(catalog.locked)}
	ids := make(map[string]bool)
	for _, model := range catalog.models {
		if model.Position == "" || model.Gem != "" || model.TemporaryChat {
			continue
		}
		id := strings.ToLower(model.ID)
		current.Entries = append(current.Entries, CatalogEntry{Position: model.Position, ID: id, Hash: model.Hash})
		ids[id] = true
	}
	modelNames.Lock()
	defer modelNames.Unlock()
	if modelNames.renames == nil {
		modelNames.renames = make(map[string]ModelRename)
	}
	if modelNames.catalogs == nil {
		modelNames.catalogs = make(map[string]AccountCatalog)
	}
	if previous, seen := modelNames.catalogs[accountID]; seen {
		current.TemporaryModel = previous.TemporaryModel
		if previous.Tier == tier {
			recordRenames(accountID, previous, current, ids)
		}
	}
	modelNames.catalogs[accountID] = current
	rebuildGroups()
	if modelNames.store != nil {
		if err := modelNames.store.SaveModelNames(accountID, current, modelNames.renames); err != nil {
			logging.Warn(accountID, "保存模型目录与改名记录失败", "错误", err)
		}
	}
}

// recordRenames 按 observeCatalog 的规则比较该账号上次的目录 previous 与本次目录 current 并记下改名，ids 是本次目录的公开 ID
//
// 调用方持有 modelNames 的写锁
func recordRenames(accountID string, previous AccountCatalog, current AccountCatalog, ids map[string]bool) {
	previousIDs := make(map[string]bool)
	for _, entry := range previous.Entries {
		previousIDs[entry.ID] = true
	}
	target := func(id string) string {
		if rename, ok := modelNames.renames[id]; ok {
			return rename.Current
		}
		return id
	}
	for _, entry := range previous.Entries {
		index := slices.IndexFunc(current.Entries, func(next CatalogEntry) bool { return next.Position == entry.Position })
		if index < 0 {
			continue
		}
		next := current.Entries[index]
		if next.ID == entry.ID || entry.Hash == "" || entry.Hash != next.Hash || ids[entry.ID] || previousIDs[next.ID] {
			continue
		}
		if target(entry.ID) == target(next.ID) {
			continue
		}
		for old, rename := range modelNames.renames {
			if rename.Current == entry.ID {
				modelNames.renames[old] = ModelRename{Current: next.ID}
			}
		}
		modelNames.renames[entry.ID] = ModelRename{Current: next.ID}
		delete(modelNames.renames, next.ID)
		logging.Info(accountID, "模型改名", "旧 ID", entry.ID, "新 ID", next.ID, "hash", next.Hash)
	}
}
