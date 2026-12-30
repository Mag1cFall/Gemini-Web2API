package gemini

import (
	"strings"

	"github.com/Mag1cFall/Gemini-Web2API/internal/enterprisewire"
	"google.golang.org/protobuf/encoding/protowire"
)

type enterpriseFrame struct {
	Name, Role, Text, Thought string
	State                     int
	Usage                     *Usage
	Narration                 bool
}

type enterpriseMessage []byte

func (m enterpriseMessage) field(n protowire.Number, b []byte) enterpriseMessage {
	return protowire.AppendBytes(protowire.AppendTag(m, n, protowire.BytesType), b)
}

func (m enterpriseMessage) str(n protowire.Number, s string) enterpriseMessage {
	return protowire.AppendString(protowire.AppendTag(m, n, protowire.BytesType), s)
}

func (m enterpriseMessage) number(n protowire.Number, v uint64) enterpriseMessage {
	return protowire.AppendVarint(protowire.AppendTag(m, n, protowire.VarintType), v)
}

// encodeEnterpriseTask 只构造文本任务。调用者负责生成本次创建令牌。
func encodeEnterpriseTask(agent, prompt, model, effort, timezone, token string) []byte {
	var empty, urls enterpriseMessage
	for _, url := range []string{
		"https://www.gstatic.com/vertexaisearch/a2ui/v0_9/gemini_enterprise_composite_catalog.json",
		"https://google.com/a2ui/catalogs/internal/google_material/v0_2/google_material_catalog.json",
		"https://a2ui.org/specification/v0_9/basic_catalog.json",
		"https://a2ui.org/specification/v0_9/catalogs/basic/catalog.json",
		"https://a2ui.org/specification/v0_9_1/catalogs/basic/catalog.json",
	} {
		urls = urls.str(1, url)
	}
	// 创建请求和用户内容各声明一份相同的 A2UI 目录。
	catalogs := empty.field(2, empty.field(1, urls))
	part := empty.field(10, empty.str(3, prompt))
	user := empty.str(1, "user").field(2, part)
	content := empty.field(12, user).field(100, empty.field(141, catalogs))
	config := empty.field(7, content)
	if model != "" && model != "auto" && model != "gemini-auto" {
		if !strings.HasPrefix(model, "publishers/") {
			model = "publishers/google/models/" + model
		}
		selection := empty.str(1, model)
		if effort != "" {
			selection = selection.str(3, effort)
		}
		config = config.field(15, selection.number(5, 2)) // USER_SELECTED
	}
	config = config.field(24, empty.number(1, 2))
	label := empty.str(1, "creation_token").str(2, token)
	task := empty.str(4, agent).field(5, config).field(10, label)
	if timezone == "" {
		timezone = "UTC"
	}
	create := empty.str(1, agent).str(2, token).field(3, task).
		field(6, empty.str(3, timezone)).field(7, empty.field(1, catalogs))
	return empty.field(1, create).str(7, agent)
}

func decodeEnterpriseTask(data []byte) (enterpriseFrame, error) {
	f, err := enterprisewire.DecodeTask(data)
	return enterpriseFrame{Name: f.Name, Role: f.Role, Text: f.Text, Thought: f.Thought, State: f.State, Narration: f.Narration, Usage: (*Usage)(f.Usage)}, err
}
