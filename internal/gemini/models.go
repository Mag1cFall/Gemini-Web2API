package gemini

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Model 表示账号启动时发现的网页模型
type Model struct {
	ID          string
	DisplayName string
	// ServedNames 为上游回报的型号名（不含档位名）：hl=en 目录与账号界面语言目录中的名字，派生条目沿用所派生模型的值
	ServedNames  []string
	Description  string
	Hash         string
	Capabilities []string
	Mode         int
	Default      bool
	// ThinkingLevels 为官网模型菜单中该模型可选的思考强度
	ThinkingLevels []ThinkingLevel
	// Feature 为该 ID 在生成请求中选中的官网工具，普通对话模型为零
	Feature Feature
	// FormatOption 为工具菜单中强制选中的选项 ID（如 GIF 格式 64），零表示使用默认选项
	FormatOption int
	// Gem 为 Gem 条目的 Gem ID，写入生成请求 19 槽
	Gem string
	// PredefinedGem 表示该条目是官网 CNgdBe 类型 3 的 Google 预置 Gem
	PredefinedGem bool
	// Variant 为模型策略中与其他模型共用 mode 的模型的变体键，这类模型的 Hash 也是该键
	Variant string
	// Position 是条目在官网目录中的位置键（界面与 mode、变体键或工具编号），官网改名时不变
	Position string
	// CustomAppID 为该条目挂载的官网自定义 MCP 应用 ID，普通模型为空
	CustomAppID string
	// CustomAppName 为该条目挂载的官网自定义 MCP 应用显示名
	CustomAppName string
	// TemporaryChat 表示该条目是以官网临时对话路径发送并核对实际回报型号名的派生条目
	TemporaryChat bool
	// TextOnly 表示该上游只接受文本输入，不可自动上传文件。
	TextOnly bool
	// AliasOf 为派生条目在公开目录中指向的同路径模型 ID
	AliasOf string
}

// DefaultTemporaryModelName 是官网临时对话当前实际回答的型号名初始值，见 docs/protocol.md 的“Temporary Chat 与普通会话”
const DefaultTemporaryModelName = "3.5 Flash-Lite"

// LocalModelSuffix 是挂载官网自定义 MCP 应用的派生模型 ID 后缀
const LocalModelSuffix = "-local"

// ImageModelID 是官网 Create image 工具的公开模型 ID
const ImageModelID = "gemini-3.1-flash-image"

// GIFModelID 是官网 Create image 工具的 GIF 公开模型 ID
const GIFModelID = "gemini-gif"

// VideoGIFModelID 是官网 Create video 工具的 GIF 公开模型 ID
const VideoGIFModelID = "gemini-video-gif"

// featureTool 是以独立公开 ID 提供、由账户默认模型协调的官网输入框工具
type featureTool struct {
	id          string
	displayName string
	description string
	feature     Feature
	// capabilities 为账户能力表 payload[17] 中启用该工具需要的全部能力号
	capabilities []int
	// formatOption 为工具子菜单中需强制选中的格式选项 ID（0 表示使用官网默认）
	formatOption int
}

// featureTools 是公开为独立模型 ID 的官网工具
var featureTools = []featureTool{
	{ImageModelID, "Nano Banana 2", "Gemini Web image generation and editing", FeatureImage, []int{82}, 0},
	{"gemini-video", "Video", "Gemini Web video generation", FeatureVideo, []int{71, 140}, 0},
	{GIFModelID, "GIF", "Gemini Web animated GIF generation", FeatureImage, []int{82}, 64},
	{VideoGIFModelID, "Video GIF", "Gemini Web video-to-GIF generation", FeatureVideo, []int{71, 140}, 66},
	{"gemini-music", "Music", "Gemini Web music generation", FeatureMusic, []int{139}, 0},
	{"gemini-canvas", "Canvas", "Gemini Web Canvas documents and code", FeatureCanvas, []int{51}, 0},
	{"gemini-deep-research", "Deep Research", "Gemini Web Deep Research reports", FeatureDeepResearch, []int{50}, 0},
	{"gemini-guided-learning", "Guided Learning", "Gemini Web Guided Learning", FeatureLearning, []int{117}, 0},
}

// ModelCatalog 表示单个账号当前可用的模型目录
type ModelCatalog struct {
	models       []Model
	lookup       map[string]int
	defaultIndex int
	// options 为 payload[19] 中各工具的选项组
	options map[Feature][]toolOption
	// personalIntelligence 表示 payload[21] 给出了 Personal Intelligence 开关，访客与未开放该功能的账号没有
	personalIntelligence bool
	// locked 为模型策略中上锁、需要更高层级的模型公开 ID
	locked []string
}

// toolOption 是官网工具选项组中的一项，id 写入生成请求 55 槽；source 表示属于 Sources 多选组（组槽 2 为 2）
type toolOption struct {
	id       int
	group    string
	label    string
	selected bool
	source   bool
}

// aspectRatioPattern 匹配文本中第一个 16:9、1536x1024 形式的宽高比
var aspectRatioPattern = regexp.MustCompile(`(\d+)\s*[:xX×]\s*(\d+)`)

// exactSizePattern 匹配完整的 1536x1024、16:9 形式尺寸或宽高比
var exactSizePattern = regexp.MustCompile(`^(\d+)\s*[:xX×]\s*(\d+)$`)

// exactRatioPattern 匹配完整的 16:9 形式宽高比
var exactRatioPattern = regexp.MustCompile(`^(\d+)\s*:\s*(\d+)$`)

// parseToolOptions 读取 payload[19] 中各工具的选项组
func parseToolOptions(payload []any) map[Feature][]toolOption {
	options := make(map[Feature][]toolOption)
	groups, _ := arrayAt(payload, 19)
	for _, rawGroup := range groups {
		group, _ := rawGroup.([]any)
		feature, ok := intAt(group, 0)
		kind, _ := intAt(group, 2)
		name, _ := stringAt(group, 3)
		items, _ := arrayAt(group, 7)
		if !ok {
			continue
		}
		for _, rawItem := range items {
			item, _ := rawItem.([]any)
			id, ok := intAt(item, 0)
			if !ok {
				continue
			}
			label, _ := stringAt(item, 3)
			selected, _ := valueAt(item, 2)
			options[Feature(feature)] = append(options[Feature(feature)], toolOption{id: id, group: name, label: label, selected: selected == true, source: kind == 2})
		}
	}
	return options
}

// nativeImageRatios 是官网菜单之外上游按原值生成的图片宽高比
var nativeImageRatios = []string{"2:3", "21:9", "1:8", "8:1"}

// imageAspectRatios 是生图支持的全部宽高比（官网菜单与原生比例），用于比对 size 与 aspect_ratio 的目标比例
var imageAspectRatios = []string{"1:1", "9:16", "3:4", "4:3", "16:9", "2:3", "21:9", "1:8", "8:1"}

// toolChoice 是生成请求选中的工具选项：options 写入 55 槽，sources 为其中 Sources 组的选项，aspectRatio 为请求宽高比时选中的标签，aspectOrder 与 durationOrder 为选中的宽高比与视频时长在官网菜单中的序号（从 1 起），count 为选中的生图张数
type toolChoice struct {
	options       []int
	sources       []int
	aspectRatio   string
	aspectOrder   int
	durationOrder int
	count         int
}

// toolSelectionWith 返回工具选中的选项：各组默认项，请求宽高比时 Aspect ratio 组换成比例最接近的一项，指定 formatOption 时强制选中对应格式选项，指定 imageCount 且目录含 Count 组时选中对应张数选项；工具没有选项组时为 nil
func (c ModelCatalog) toolSelectionWith(feature Feature, aspectRatio string, formatOption int, imageCount int) *toolChoice {
	options, ok := c.options[feature]
	if !ok {
		return nil
	}
	overrideGroup := ""
	if formatOption > 0 {
		for _, option := range options {
			if option.id == formatOption {
				overrideGroup = option.group
				break
			}
		}
	}
	countOptionID := 0
	countGroup := ""
	if feature == FeatureImage && formatOption == 0 && imageCount >= 1 && imageCount <= 10 {
		targetID := 69 + imageCount
		for _, option := range options {
			if option.id == targetID {
				countOptionID = option.id
				countGroup = option.group
				break
			}
		}
	}
	requested, hasRatio := parseAspectRatio(aspectRatio)
	choice := &toolChoice{options: make([]int, 0)}
	closest, closestDistance, closestOrder := toolOption{id: -1}, math.Inf(1), 0
	order := make(map[string]int)
	for _, option := range options {
		order[option.group]++
		if formatOption > 0 && option.id == formatOption {
			choice.options = append(choice.options, option.id)
			continue
		}
		if overrideGroup != "" && option.group == overrideGroup {
			continue
		}
		if formatOption == 66 && option.group == "Duration" {
			continue
		}
		if formatOption == 64 && option.group == "Count" {
			continue
		}
		if countOptionID > 0 && option.id == countOptionID {
			choice.options = append(choice.options, option.id)
			choice.count = imageCount
			continue
		}
		if countGroup != "" && option.group == countGroup {
			continue
		}
		ratio, isRatio := parseAspectRatio(option.label)
		if hasRatio && option.group == "Aspect ratio" && isRatio {
			if formatOption == 64 && option.id != 59 && option.id != 63 {
				continue
			}
			if distance := math.Abs(math.Log(ratio / requested)); distance < closestDistance {
				closest, closestDistance, closestOrder = option, distance, order[option.group]
			}
			continue
		}
		if formatOption == 64 && option.group == "Aspect ratio" && option.id != 59 && option.id != 63 {
			continue
		}
		if option.selected {
			choice.options = append(choice.options, option.id)
			if option.source {
				choice.sources = append(choice.sources, option.id)
			}
			switch option.group {
			case "Aspect ratio":
				choice.aspectOrder = order[option.group]
			case "Duration":
				choice.durationOrder = order[option.group]
			}
		}
	}
	if closest.id >= 0 {
		choice.options = append(choice.options, closest.id)
		choice.aspectRatio, choice.aspectOrder = closest.label, closestOrder
		if formatOption == 0 && slices.Contains(nativeImageRatios, aspectRatio) {
			choice.aspectRatio = aspectRatio
		}
	}
	return choice
}

// parseAspectRatio 解析文本中第一个宽高比
func parseAspectRatio(value string) (float64, bool) {
	match := aspectRatioPattern.FindStringSubmatch(value)
	if match == nil {
		return 0, false
	}
	width, _ := strconv.ParseFloat(match[1], 64)
	height, _ := strconv.ParseFloat(match[2], 64)
	if width == 0 || height == 0 {
		return 0, false
	}
	return width / height, true
}

// ParseAspectRatio 解析完整字符串中的宽高比，requireColon 为真时只接受 W:H，否则接受 WxH 与 W:H；返回浮点比例、约分后的 W:H 写法与是否有效
func ParseAspectRatio(value string, requireColon bool) (float64, string, bool) {
	trimmed := strings.TrimSpace(value)
	pattern := exactSizePattern
	if requireColon {
		pattern = exactRatioPattern
	}
	match := pattern.FindStringSubmatch(trimmed)
	if match == nil {
		return 0, "", false
	}
	width, errW := strconv.ParseInt(match[1], 10, 64)
	height, errH := strconv.ParseInt(match[2], 10, 64)
	if errW != nil || errH != nil || width <= 0 || height <= 0 {
		return 0, "", false
	}
	divisor, rest := width, height
	for rest != 0 {
		divisor, rest = rest, divisor%rest
	}
	return float64(width) / float64(height), fmt.Sprintf("%d:%d", width/divisor, height/divisor), true
}

// NearestImageAspectRatio 返回生图支持比例中对数距离最接近 ratio 的一项
func NearestImageAspectRatio(ratio float64) string {
	best, bestDistance := "", math.Inf(1)
	for _, label := range imageAspectRatios {
		candidate, _ := parseAspectRatio(label)
		if distance := math.Abs(math.Log(candidate / ratio)); distance < bestDistance {
			best, bestDistance = label, distance
		}
	}
	return best
}

// List 返回稳定排序的模型副本
func (c ModelCatalog) List() []Model {
	models := append([]Model(nil), c.models...)
	for index := range models {
		models[index].Capabilities = append([]string(nil), models[index].Capabilities...)
	}
	return models
}

// Resolve 依次按当前目录（公开 ID、官方名称或 hash）、与它指同一模型的其他公开 ID（SameModelIDs）与 gemini-default 查找模型，ID 可带 models/ 或 google/ 前缀
func (c ModelCatalog) Resolve(value string) (Model, error) {
	id := NormalizeModelID(value)
	if index, ok := c.lookup[id]; ok {
		return c.models[index], nil
	}
	for _, same := range SameModelIDs(id) {
		if index, ok := c.lookup[same]; ok {
			return c.models[index], nil
		}
	}
	if id == DefaultModelID {
		return c.Default()
	}
	return Model{}, fmt.Errorf("该账号的模型目录中没有 %q", value)
}

// Locked 返回模型策略中上锁、需要更高层级的模型公开 ID
func (c ModelCatalog) Locked() []string {
	return slices.Clone(c.locked)
}

// Default 返回官方标记的默认模型
func (c ModelCatalog) Default() (Model, error) {
	if c.defaultIndex < 0 || c.defaultIndex >= len(c.models) {
		return Model{}, fmt.Errorf("官网模型目录没有默认模型")
	}
	return c.models[c.defaultIndex], nil
}

var modelSlugPattern = regexp.MustCompile(`[^a-z0-9.]+`)

// catalogLanguage 是模型目录请求的界面语言，使模型名与公开 ID 不随账户界面语言变化
const catalogLanguage = "en"

// modelID 从官方显示名生成稳定公开 ID
func modelID(displayName string) string {
	slug := strings.Trim(modelSlugPattern.ReplaceAllString(strings.ToLower(displayName), "-"), "-")
	if strings.HasPrefix(slug, "gemini-") {
		return slug
	}
	return "gemini-" + slug
}

// modelName 返回官网菜单项的型号名与说明：标题与副标题中含短名（如 Flash）的一项是型号名，另一项是说明，副标题不含短名时标题是型号名
func modelName(short, title, subtitle string) (name, description string) {
	if strings.Contains(subtitle, short) && !strings.Contains(title, short) {
		return subtitle, title
	}
	return title, subtitle
}

// parseModelCatalog 从 otAQ7b 响应生成唯一模型目录：payload[15] 的模型行加上 payload[24] 策略中带变体键的模型，默认模型为 payload[0] 指定 mode 的行，没有该行时为首行
func parseModelCatalog(payload []any) (ModelCatalog, error) {
	rows, ok := arrayAt(payload, 15)
	if !ok || len(rows) == 0 {
		return ModelCatalog{}, fmt.Errorf("官网模型目录为空")
	}

	defaultMode, _ := intAt(payload, 0)
	chatPolicy := parsePolicy(payload, 1)
	models := make([]Model, 0, len(rows))
	for _, rawRow := range rows {
		row, ok := rawRow.([]any)
		if !ok {
			continue
		}
		hash, _ := stringAt(row, 0)
		short, _ := stringAt(row, 1)
		title, _ := stringAt(row, 11)
		if title == "" {
			title, _ = stringAt(row, 19)
		}
		mode, _ := intAt(row, 17)
		if hash == "" || title == "" || mode == 0 {
			continue
		}
		subtitle, _ := stringAt(row, 12)
		displayName, description := modelName(short, title, subtitle)
		levels, _ := policyLevels(chatPolicy, mode, "")
		models = append(models, Model{
			ID:             modelID(displayName),
			DisplayName:    displayName,
			ServedNames:    []string{displayName},
			Description:    description,
			Hash:           hash,
			Capabilities:   []string{"generateContent", "streamGenerateContent"},
			Mode:           mode,
			Default:        mode == defaultMode,
			ThinkingLevels: levels,
			Position:       fmt.Sprintf("chat/%d", mode),
		})
	}
	if len(models) == 0 {
		return ModelCatalog{}, fmt.Errorf("官网模型目录格式无法识别")
	}
	if !slices.ContainsFunc(models, func(model Model) bool { return model.Default }) {
		models[0].Default = true
	}
	var locked []string
	for _, entry := range chatPolicy {
		displayName, description := modelName(entry.short, entry.title, entry.subtitle)
		if entry.upgrade {
			locked = append(locked, strings.ToLower(modelID(displayName)))
			continue
		}
		if entry.variant == "" {
			continue
		}
		models = append(models, Model{
			ID:             modelID(displayName),
			DisplayName:    displayName,
			ServedNames:    []string{displayName},
			Description:    description,
			Hash:           entry.variant,
			Capabilities:   []string{"generateContent", "streamGenerateContent"},
			Mode:           entry.mode,
			ThinkingLevels: entry.levels,
			Variant:        entry.variant,
			Position:       fmt.Sprintf("chat/%d/%s", entry.mode, entry.variant),
		})
	}

	sort.SliceStable(models, func(left, right int) bool {
		return models[left].ID < models[right].ID
	})
	_, personalIntelligence := arrayAt(payload, 21)
	catalog := ModelCatalog{models: models, lookup: make(map[string]int), defaultIndex: -1, options: parseToolOptions(payload), personalIntelligence: personalIntelligence, locked: locked}
	for index, model := range models {
		catalog.lookup[strings.ToLower(model.ID)] = index
		catalog.lookup[strings.ToLower(model.DisplayName)] = index
		catalog.lookup[strings.ToLower(model.Hash)] = index
		if model.Default {
			if catalog.defaultIndex >= 0 {
				return ModelCatalog{}, fmt.Errorf("官网模型目录有多个默认模型")
			}
			catalog.defaultIndex = index
		}
	}
	defaultModel := models[catalog.defaultIndex]
	accountCapabilities, _ := arrayAt(payload, 17)
	for _, tool := range featureTools {
		if slices.ContainsFunc(tool.capabilities, func(capability int) bool { return !slices.Contains(accountCapabilities, any(float64(capability))) }) {
			continue
		}
		if tool.formatOption > 0 && !slices.ContainsFunc(catalog.options[tool.feature], func(option toolOption) bool { return option.id == tool.formatOption }) {
			continue
		}
		entry := defaultModel
		pos := fmt.Sprintf("tool/%d", tool.feature)
		if tool.formatOption > 0 {
			pos = fmt.Sprintf("tool/%d/%d", tool.feature, tool.formatOption)
		}
		entry.ID, entry.DisplayName, entry.Description, entry.Default, entry.Feature, entry.FormatOption, entry.Position = tool.id, tool.displayName, tool.description, false, tool.feature, tool.formatOption, pos
		if tool.feature == FeatureImage || tool.feature == FeatureVideo || tool.feature == FeatureMusic {
			entry.ThinkingLevels = nil
		}
		if tool.feature == FeatureVideo && tool.formatOption == 0 {
			entry.Capabilities = append(slices.Clone(entry.Capabilities), "predictLongRunning")
		}
		catalog.add(entry)
	}
	if slices.Contains(accountCapabilities, any(float64(50))) {
		for _, entry := range models {
			entry.ID = entry.ID + "-deep-research"
			entry.DisplayName = entry.DisplayName + " Deep Research"
			entry.Description = "Gemini Web Deep Research reports"
			entry.Default = false
			entry.Feature = FeatureDeepResearch
			entry.Position = "research/" + strings.TrimPrefix(entry.Position, "chat/")
			catalog.add(entry)
		}
	}
	taskPolicy := parsePolicy(payload, 2)
	for _, entry := range models {
		levels, ok := policyLevels(taskPolicy, entry.Mode, entry.Variant)
		if !ok {
			continue
		}
		entry.ID, entry.DisplayName, entry.Default, entry.Feature, entry.ThinkingLevels, entry.Position = entry.ID+"-task", entry.DisplayName+" Task", false, FeatureTask, levels, "task/"+strings.TrimPrefix(entry.Position, "chat/")
		catalog.add(entry)
	}
	return catalog, nil
}

// localize 把账号界面语言下的目录 local 中各对话模型的名字加入同一 mode 与变体键条目的 ServedNames
func (c *ModelCatalog) localize(local ModelCatalog) {
	names := make(map[string]string)
	for _, model := range local.models {
		if model.Feature == 0 && model.Gem == "" {
			names[fmt.Sprintf("%d/%s", model.Mode, model.Variant)] = model.DisplayName
		}
	}
	for index, model := range c.models {
		if name, ok := names[fmt.Sprintf("%d/%s", model.Mode, model.Variant)]; ok && !slices.Contains(model.ServedNames, name) {
			c.models[index].ServedNames = append(slices.Clone(model.ServedNames), name)
		}
	}
}

// ChatThinkingLevels 返回与 model 同一 mode 与变体的普通对话模型可选思考强度
func (c ModelCatalog) ChatThinkingLevels(model Model) []ThinkingLevel {
	for _, entry := range c.models {
		if entry.Feature == 0 && entry.Gem == "" && entry.CustomAppID == "" && entry.Mode == model.Mode && entry.Variant == model.Variant {
			return entry.ThinkingLevels
		}
	}
	return nil
}

// removeTools 去掉目录末尾的官网工具与 Task 条目，用于官网工具菜单全部禁用的访客会话
func (c *ModelCatalog) removeTools() {
	for index := len(c.models) - 1; index >= 0 && c.models[index].Feature != 0; index-- {
		delete(c.lookup, strings.ToLower(c.models[index].ID))
		c.models = c.models[:index]
	}
}

// withTemporaryModel 返回更新临时对话派生模型后的目录副本：name 为空时使用 DefaultTemporaryModelName；name 与账号菜单中任一对话模型同名时移除该条目，否则派生同请求形状的条目（优先取 gemini-auto）
func (c ModelCatalog) withTemporaryModel(name string) ModelCatalog {
	name = strings.TrimSpace(name)
	if name == "" {
		name = DefaultTemporaryModelName
	}
	base := make([]Model, 0, len(c.models)+1)
	lookup := make(map[string]int, len(c.lookup)+2)
	defaultIndex := -1
	baseIndex := -1
	id := modelID(name)
	sameAsMenu := false
	for _, model := range c.models {
		if model.TemporaryChat {
			continue
		}
		index := len(base)
		model.Capabilities = append([]string(nil), model.Capabilities...)
		base = append(base, model)
		lookup[strings.ToLower(model.ID)] = index
		if model.Default {
			defaultIndex = index
		}
		if model.Feature == 0 && model.Gem == "" && model.CustomAppID == "" {
			lookup[strings.ToLower(model.DisplayName)] = index
			lookup[strings.ToLower(model.Hash)] = index
			if model.Mode == autoMode {
				baseIndex = index
			}
			if strings.EqualFold(model.ID, id) || slices.ContainsFunc(model.ServedNames, func(s string) bool { return strings.EqualFold(s, name) }) {
				sameAsMenu = true
			}
		}
	}
	next := ModelCatalog{
		models:               base,
		lookup:               lookup,
		defaultIndex:         defaultIndex,
		options:              c.options,
		personalIntelligence: c.personalIntelligence,
		locked:               slices.Clone(c.locked),
	}
	if sameAsMenu || len(base) == 0 {
		return next
	}
	if baseIndex < 0 {
		if defaultIndex >= 0 {
			baseIndex = defaultIndex
		} else {
			baseIndex = 0
		}
	}
	source := base[baseIndex]
	entry := Model{
		ID:            id,
		DisplayName:   name,
		ServedNames:   []string{name},
		Description:   "Gemini Web Temporary Chat model (not saved to website history)",
		Hash:          source.Hash,
		Capabilities:  []string{"generateContent", "streamGenerateContent"},
		Mode:          source.Mode,
		Variant:       source.Variant,
		Position:      "temporary",
		TemporaryChat: true,
		AliasOf:       source.ID,
	}
	next.add(entry)
	if _, exists := next.lookup[strings.ToLower(entry.DisplayName)]; !exists {
		next.lookup[strings.ToLower(entry.DisplayName)] = len(next.models) - 1
	}
	return next
}

// withCustomApp 返回基于当前目录副本派生自定义 MCP 模型后的新目录：app.ID 为空时移除全部自定义应用派生条目，非空时仅为 Task 模型派生 <模型>-local（即 <模型>-task-local）
func (c ModelCatalog) withCustomApp(app CustomApp) ModelCatalog {
	base := make([]Model, 0, len(c.models))
	lookup := make(map[string]int, len(c.lookup))
	for _, model := range c.models {
		if model.CustomAppID != "" {
			continue
		}
		index := len(base)
		model.Capabilities = append([]string(nil), model.Capabilities...)
		base = append(base, model)
		lookup[strings.ToLower(model.ID)] = index
		if model.Feature == 0 && model.Gem == "" && !model.TemporaryChat {
			lookup[strings.ToLower(model.DisplayName)] = index
			lookup[strings.ToLower(model.Hash)] = index
		} else if model.TemporaryChat {
			if _, exists := lookup[strings.ToLower(model.DisplayName)]; !exists {
				lookup[strings.ToLower(model.DisplayName)] = index
			}
		}
	}
	next := ModelCatalog{
		models:               base,
		lookup:               lookup,
		defaultIndex:         c.defaultIndex,
		options:              c.options,
		personalIntelligence: c.personalIntelligence,
		locked:               slices.Clone(c.locked),
	}
	if app.ID == "" {
		return next
	}
	for _, model := range base {
		if model.Gem != "" || model.TemporaryChat || model.Feature != FeatureTask {
			continue
		}
		derived := model
		derived.ID = model.ID + LocalModelSuffix
		derived.DisplayName = model.DisplayName + " Local"
		derived.Default = false
		derived.CustomAppID = app.ID
		derived.CustomAppName = app.Name
		derived.Position = "local/" + model.Position
		if derived.Description == "" {
			derived.Description = "Local workspace tools via Gemini Custom MCP"
		}
		next.add(derived)
	}
	return next
}

// add 追加只按公开 ID 查找的官网工具条目
func (c *ModelCatalog) add(model Model) {
	model.Capabilities = append([]string(nil), model.Capabilities...)
	c.models = append(c.models, model)
	c.lookup[strings.ToLower(model.ID)] = len(c.models) - 1
}

// policyEntry 是 payload[24] 模型策略在一个界面下的一项：mode、同一 mode 下区分模型的变体键、菜单名称与可选的思考强度
type policyEntry struct {
	mode    int
	variant string
	// upgrade 表示该项是升级入口，账号层级不含该模型，官网点击后弹出升级对话框
	upgrade                bool
	short, title, subtitle string
	levels                 []ThinkingLevel
}

// parsePolicy 读取 payload[24] 的模型策略在指定界面（1 为 Chat，2 为 Task）下的各项
func parsePolicy(payload []any, surface int) []policyEntry {
	var entries []policyEntry
	policy, _ := arrayAt(payload, 24)
	rawEntries, _ := arrayAt(policy, 1)
	for _, rawEntry := range rawEntries {
		entry, _ := rawEntry.([]any)
		header, _ := arrayAt(entry, 0)
		mode, ok := intAt(header, 1)
		surfaces, _ := arrayAt(entry, 3)
		if value, _ := intAt(surfaces, 0); !ok || value != surface {
			continue
		}
		item := policyEntry{mode: mode}
		item.variant, _ = stringAt(header, 3)
		item.short, _ = stringAt(header, 4)
		item.subtitle, _ = stringAt(header, 5)
		item.title, _ = stringAt(header, 12)
		_, item.upgrade = arrayAt(header, 14)
		options, _ := arrayAt(entry, 1)
		for _, rawOption := range options {
			option, _ := rawOption.([]any)
			if level, ok := intAt(option, 0); ok {
				item.levels = append(item.levels, ThinkingLevel(level))
			}
		}
		entries = append(entries, item)
	}
	return entries
}

// policyLevels 返回策略中指定 mode 与变体键的一项的思考强度，没有该项时 ok 为 false
func policyLevels(entries []policyEntry, mode int, variant string) (levels []ThinkingLevel, ok bool) {
	for _, entry := range entries {
		if entry.mode == mode && entry.variant == variant {
			return entry.levels, true
		}
	}
	return nil, false
}

// thinkingRank 按 Low、Medium、High 的强弱顺序返回思考强度序号
func thinkingRank(level ThinkingLevel) int {
	switch level {
	case ThinkingMedium:
		return 1
	case ThinkingHigh:
		return 2
	default:
		return 0
	}
}

// thinkingLevel 返回模型可选思考强度中不高于请求强度的最强一档，都高于请求时取最弱一档
func (m Model) thinkingLevel(requested ThinkingLevel) ThinkingLevel {
	if len(m.ThinkingLevels) == 0 || slices.Contains(m.ThinkingLevels, requested) {
		return requested
	}
	selected, found := m.ThinkingLevels[0], false
	for _, level := range m.ThinkingLevels {
		if thinkingRank(level) <= thinkingRank(requested) && (!found || thinkingRank(level) > thinkingRank(selected)) {
			selected, found = level, true
		}
		if !found && thinkingRank(level) < thinkingRank(selected) {
			selected = level
		}
	}
	return selected
}

// clientFeatures 是登录页面在客户端扩展头第 8 槽声明的功能编号
var clientFeatures = []int{4, 33, 22, 5, 6, 8, 16, 19, 20, 38, 41, 43, 52}

// guestClientFeatures 是访客页面在客户端扩展头第 8 槽声明的功能编号
var guestClientFeatures = []int{4, 33, 22, 6, 16, 19, 20, 38}

// fallbackTimezone 是读不到本机时区名时写入客户端扩展头的时区
const fallbackTimezone = "UTC"

// hostTimezone 是客户端扩展头计时槽末尾与第 27 槽写入的本机 IANA 时区名
var hostTimezone = localTimezone()

// buildModelHeader 构造生成会话的模型扩展头 protobuf：模型、界面语言、会话类型、功能编号、账号层级编码、思考强度、客户端标识、构建标签、请求计时与第 27 槽本机时区，chatMode 为 Temporary Chat 1、普通会话 0，确认 Deep Research 计划时为空
func buildModelHeader(features []int, model Model, language string, chatMode any, tier int, thinkingLevel ThinkingLevel, clientID string, buildLabel string, timing []any) []byte {
	return buildAccountModelHeader(features, model, language, chatMode, tier, 0, thinkingLevel, clientID, buildLabel, timing)
}

// withVariantAndTimezone 返回在第 24 槽写入变体键（非空时）并在第 27 槽写入本机 IANA 时区的客户端头
func withVariantAndTimezone(header []any, variant string) []any {
	for len(header) < 27 {
		header = append(header, nil)
	}
	if variant != "" {
		header[24] = variant
	}
	return append(header, hostTimezone)
}

// buildGenericHeader 构造 batchexecute 请求使用的客户端头，不含第 19 槽计时，mode 与 level 为零时对应槽为空，variant 非空时写在第 24 槽，第 27 槽写入本机时区
func buildGenericHeader(features []int, language string, clientID string, buildLabel string, mode int, variant string, level ThinkingLevel) string {
	var modeSlot, levelSlot any
	if mode != 0 {
		modeSlot = mode
	}
	if level != 0 {
		levelSlot = int(level)
	}
	header, _ := json.Marshal(withVariantAndTimezone([]any{1, nil, nil, nil, nil, nil, language, nil, features, nil, nil, nil, nil, nil, modeSlot, levelSlot, clientID, []string{buildLabel}}, variant))
	return string(header)
}

// buildConversationHeader 构造会话内 batchexecute 请求的客户端头，第 7 槽为 Temporary Chat 状态，不写模型 hash、层级与第 19 槽计时，第 27 槽写入本机时区
func buildConversationHeader(features []int, language string, clientID string, buildLabel string, temporaryChat bool, mode int, variant string, level ThinkingLevel) string {
	chatMode := 0
	if temporaryChat {
		chatMode = 1
	}
	header, _ := json.Marshal(withVariantAndTimezone([]any{
		1, nil, nil, nil, nil, nil, language, chatMode, slices.Concat(features, features),
		nil, nil, nil, nil, nil, mode, int(level), clientID, []string{buildLabel},
	}, variant))
	return string(header)
}

// requestTiming 返回网页客户端头末尾的耗时、发送时间与本机时区，elapsed 为毫秒，发送时间取 now 的整毫秒
func requestTiming(elapsed float64, now time.Time) []any {
	return []any{pageDuration(elapsed), pageDuration(float64(now.UnixMilli())), hostTimezone}
}

// pageDuration 按官网页面脚本把毫秒数拆为 [秒,纳秒]，值为 0 的项写 null，末尾的 null 省略
func pageDuration(milliseconds float64) []any {
	seconds := math.Trunc(milliseconds / 1000)
	value := []any{int64(seconds), int64(math.Trunc((milliseconds - seconds*1000) * 1e6))}
	for index, item := range value {
		if item == int64(0) {
			value[index] = nil
		}
	}
	for len(value) > 0 && value[len(value)-1] == nil {
		value = value[:len(value)-1]
	}
	return value
}

// valueAt 沿下标路径取出 JSPB 嵌套数组中的元素，某一层不是数组或下标越界时 ok 为假
func valueAt(value any, path ...int) (any, bool) {
	for _, index := range path {
		values, ok := value.([]any)
		if !ok || index < 0 || index >= len(values) {
			return nil, false
		}
		value = values[index]
	}
	return value, true
}

// arrayAt 沿下标路径取出数组元素
func arrayAt(value any, path ...int) ([]any, bool) {
	value, _ = valueAt(value, path...)
	result, ok := value.([]any)
	return result, ok
}

// stringAt 沿下标路径取出字符串元素
func stringAt(value any, path ...int) (string, bool) {
	value, _ = valueAt(value, path...)
	result, ok := value.(string)
	return result, ok
}

// intAt 沿下标路径取出数字元素并截断为整数
func intAt(value any, path ...int) (int, bool) {
	value, _ = valueAt(value, path...)
	result, ok := value.(float64)
	return int(result), ok
}

// numberAt 沿下标路径取出数字元素
func numberAt(value any, path ...int) (float64, bool) {
	value, _ = valueAt(value, path...)
	result, ok := value.(float64)
	return result, ok
}

// boolAt 沿下标路径取出布尔元素
func boolAt(value any, path ...int) (bool, bool) {
	value, _ = valueAt(value, path...)
	result, ok := value.(bool)
	return result, ok
}
