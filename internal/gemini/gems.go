package gemini

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
)

// GemModelPrefix 是 Gem 在公开模型目录中的 ID 前缀
const GemModelPrefix = "gem-"

// listGemsRPC 是官网读取 Gem 列表的 batchexecute RPC
const listGemsRPC = "CNgdBe"

// Gem 是官网的一个 Gem：系统预置或账号自建
type Gem struct {
	ID          string
	Name        string
	Description string
	Predefined  bool
}

// fetchGems 按官网页面加载并发读取三类 Gem 列表并按 2（账号自建）、1（账号可用的其他 Gem）、3（Google 预置 Gem）顺序合并
func (c *Client) fetchGems(ctx context.Context, bootstrap Bootstrap) ([]Gem, error) {
	kinds := []struct {
		value      int
		predefined bool
	}{{2, false}, {1, false}, {3, true}}
	batches := make([][]Gem, len(kinds))
	errs := make([]error, len(kinds))
	var wg sync.WaitGroup
	wg.Add(len(kinds))
	for index, kind := range kinds {
		go func() {
			defer wg.Done()
			request, err := json.Marshal([]any{kind.value, []any{bootstrap.Language}, 0})
			if err != nil {
				errs[index] = err
				return
			}
			payload, err := c.batchExecute(ctx, bootstrap, batchRequest{
				rpcID: listGemsRPC, payload: string(request), sourcePath: "/app", language: bootstrap.Language, extension: "[0]",
			})
			if err != nil {
				errs[index] = err
				return
			}
			batches[index] = parseGems(payload, kind.predefined)
		}()
	}
	wg.Wait()
	var gems []Gem
	for index := range kinds {
		if errs[index] != nil {
			return nil, errs[index]
		}
		gems = append(gems, batches[index]...)
	}
	return gems, nil
}

// parseGems 解析 CNgdBe 载荷第 3 项的 Gem 行：[ID, [名称, 说明, ...], [指令]]
// 列表迁移状态（payload[4][0]，4=MIGRATED、5=RETIRED）或单条 Gem 状态（meta[16][0]，3=MIGRATED、4=RETIRED，自建 Gem 含 2=READ_ONLY）表示官网已不能对话，对应条目不加入目录
func parseGems(payload []any, predefined bool) []Gem {
	if state, ok := intAt(payload, 4, 0); ok && state >= 4 {
		return nil
	}
	rows, _ := arrayAt(payload, 2)
	gems := make([]Gem, 0, len(rows))
	for _, raw := range rows {
		row, _ := raw.([]any)
		id, _ := stringAt(row, 0)
		meta, _ := arrayAt(row, 1)
		name, _ := stringAt(meta, 0)
		if strings.TrimSpace(id) == "" || strings.TrimSpace(name) == "" {
			continue
		}
		if state, ok := intAt(meta, 16, 0); ok && (state >= 3 || (!predefined && state == 2)) {
			continue
		}
		description, _ := stringAt(meta, 1)
		gems = append(gems, Gem{ID: id, Name: name, Description: description, Predefined: predefined})
	}
	return gems
}

// gems 返回目录中的 Gem
func (c ModelCatalog) gems() []Gem {
	var gems []Gem
	for _, model := range c.models {
		if model.Gem != "" {
			gems = append(gems, Gem{ID: model.Gem, Name: model.DisplayName, Description: model.Description, Predefined: model.PredefinedGem})
		}
	}
	return gems
}

// addGems 以账号默认模型为底把 Gem 加入目录，公开 ID 为 gem-<Gem ID>，同一 Gem 出现在多个列表时只加入第一次
func (c *ModelCatalog) addGems(gems []Gem) {
	base := c.models[c.defaultIndex]
	for _, gem := range gems {
		if _, exists := c.lookup[strings.ToLower(GemModelPrefix+gem.ID)]; exists {
			continue
		}
		entry := base
		entry.ID, entry.DisplayName, entry.Description, entry.Default, entry.Gem, entry.PredefinedGem = GemModelPrefix+gem.ID, gem.Name, gem.Description, false, gem.ID, gem.Predefined
		c.add(entry)
	}
}
