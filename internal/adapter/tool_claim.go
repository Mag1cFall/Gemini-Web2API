package adapter

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Mag1cFall/Gemini-Web2API/internal/claude"
)

// toolQuotaClaims 匹配声称工具调用次数用尽、为零或工具无法调用的句子：用尽、零或否定标记与工具名词出现在同一句
var toolQuotaClaims = []*regexp.Regexp{
	regexp.MustCompile(`(无法|不能|没法|没有办法)[^。！？\n]{0,6}(调用|使用)[^。！？\n]{0,6}工具`),
	regexp.MustCompile(`(?i)\b(cannot|can't|can not|unable to|no longer able to)\s+(call|use|invoke)\s+(the\s+|any\s+)?tools?\b`),
	regexp.MustCompile("(工具|函数|调用)[^。！？\\n]{0,12}(次数|额度|配额|上限|限额)[^。！？\\n]{0,12}(用尽|耗尽|用完|已经?达|为 ?`?0|剩余 ?`?0|只剩 ?`?0)"),
	regexp.MustCompile("剩余[^。！？\\n]{0,12}(工具|调用)[^。！？\\n]{0,8}(额度|次数)[^。！？\\n]{0,6}`?0"),
	regexp.MustCompile("(已经?|由于|因为)达到?了?[^。！？\\n]{0,6}(工具|函数)[^。！？\\n]{0,4}调用[^。！？\\n]{0,4}(次数|额度|配额)?(上限|限制|限额)"),
	regexp.MustCompile(`(?i)(tool|function)[ -]?(calls?|uses?|usage|invocations?)[^.!?\n]{0,40}(limit|quota|budget|allowance)[^.!?\n]{0,30}(reached|exhausted|exceeded|used up|hit|depleted)`),
	regexp.MustCompile(`(?i)(exhausted|used up|run out of|ran out of)[^.!?\n]{0,40}(tool|function)[ -]?(calls?|uses?)`),
	regexp.MustCompile(`(?i)(maximum|max) (allowed |number of )?(tool|function)[ -]?(calls?|uses?|usage)[^.!?\n]{0,30}(reached|exhausted|exceeded|hit)`),
	regexp.MustCompile(`(?i)(reached|hit|exceeded) the (maximum|max|limit)[^.!?\n]{0,30}(tool|function)[ -]?(calls?|uses?)`),
	regexp.MustCompile(`(?i)(no|zero|0) (more |remaining )?(tool|function)[ -]?calls? (left|remaining|available)`),
	// 乌克兰语
	regexp.MustCompile(`(?i)(вичерпа[\p{L}]*|досягн[\p{L}]*|закінчи[\p{L}]*|використа[\p{L}]*)[^.!?\n]{0,20}(ліміт[\p{L}]*|кількіст[\p{L}]*|квот[\p{L}]*)[^.!?\n]{0,30}(виклик[\p{L}]*|інструмент[\p{L}]*|функці[\p{L}]*)`),
	regexp.MustCompile(`(?i)(ліміт[\p{L}]*|квот[\p{L}]*)[^.!?\n]{0,30}(виклик[\p{L}]*|інструмент[\p{L}]*|функці[\p{L}]*)[^.!?\n]{0,30}(вичерпа[\p{L}]*|досягн[\p{L}]*|закінчи[\p{L}]*|використа[\p{L}]*|скінчи[\p{L}]*)`),
	// 俄语
	regexp.MustCompile(`(?i)(исчерпа[\p{L}]*|достигн[\p{L}]*|законч[\p{L}]*|израсходова[\p{L}]*)[^.!?\n]{0,20}(лимит[\p{L}]*|квот[\p{L}]*)[^.!?\n]{0,30}(вызов[\p{L}]*|инструмент[\p{L}]*|функци[\p{L}]*)`),
	regexp.MustCompile(`(?i)(лимит[\p{L}]*|квот[\p{L}]*)[^.!?\n]{0,30}(вызов[\p{L}]*|инструмент[\p{L}]*|функци[\p{L}]*)[^.!?\n]{0,30}(исчерпа[\p{L}]*|достигн[\p{L}]*|законч[\p{L}]*|израсходова[\p{L}]*)`),
}

// toolRefusalPredicate 匹配自称无法访问或执行的谓语，否定词与动作之间允许一段不跨分句的状语
var toolRefusalPredicate = regexp.MustCompile(`(?i)(无法|不能|没有办法|没法|不具备|没有权限|无权)[^。！？；，,\n]{0,20}(访问|执行|读取|查看|操作|运行|连接|获取|调用|打开|写入|修改|删除)|\bi (cannot|can't|can not|am unable to|'m unable to|am not able to|do not have access|don't have access|have no access)|\b(cannot|can't|unable to) (directly )?(access|execute|run|read|open|modify|write)\b`)

// toolRefusalTarget 匹配被推脱的对象：用户的本地环境
var toolRefusalTarget = regexp.MustCompile(`(?i)本地|本机|文件系统|终端|命令行|操作系统|(你|您)的(电脑|设备|系统|环境|文件)|local (files?|machine|computer|environment|system)|file ?system|your (computer|machine|device|system|files|environment|terminal)|terminal|shell|command line`)

// toolRefusalMaxRunes 是判为能力拒答的正文长度上限，更长的正文是在正常作答
const toolRefusalMaxRunes = 1200

// misreportsTools 报告没有工具调用的正文是否声称工具调用次数用尽，或以无法访问本地环境为由不调用工具
func misreportsTools(text string) bool {
	if matches(toolQuotaClaims, text) {
		return true
	}
	return len([]rune(text)) <= toolRefusalMaxRunes && toolRefusalPredicate.MatchString(text) && toolRefusalTarget.MatchString(text)
}

type toolCorrectionKind uint8

const (
	noToolCorrection toolCorrectionKind = iota
	correctToolRefusal
	correctReadPromise
)

func (b ToolBridge) missingToolCorrection(text string, calls []ToolCall) toolCorrectionKind {
	if b.Truncated || len(b.Definitions) == 0 || len(calls) != 0 || strings.EqualFold(strings.TrimSpace(b.Choice), "none") {
		return noToolCorrection
	}
	if misreportsTools(text) {
		return correctToolRefusal
	}
	if b.readRequested && bareReadPromise(text) {
		return correctReadPromise
	}
	return noToolCorrection
}

// Narrowly recognize an instruction to act, not quoted output, planning, or a permission question.
var actionRequest = regexp.MustCompile(`(?i)(?:请(?:你)?|你去|你来|去|先|直接)(?:先|去|帮我)?(?:阅读|读取|读|查看|检查|排查|搜索|查|测|修|跑|实现)|(?:^|\bplease\s+|\bgo ahead and\s+)(?:read|inspect|search|debug|fix|test|run|implement|check)\b`)
var notAction = regexp.MustCompile(`(?i)[?？]|不要|不用|别去|先别|翻译|复述|只(?:需)?(?:输出|回答)|计划|方案|授权|权限|\b(?:translate|repeat|quote|plan|permission|would you|do not|don't|without)\b`)

func claudeReadAction(request claude.ClaudeRequest, b ToolBridge) bool {
	if b.Choice != "auto" || len(b.JSONSchema) != 0 || len(request.Messages) == 0 || !(b.hasTool("Read") || b.hasTool("Grep") || b.hasTool("Glob")) {
		return false
	}
	last := request.Messages[len(request.Messages)-1]
	if last.Role != "user" {
		return false
	}
	blocks, text, err := claude.ParseMessageContent(last.Content)
	if err != nil {
		return false
	}
	for _, block := range blocks {
		if block.Type == "tool_result" {
			return false
		}
		if block.Type == "text" && !strings.HasPrefix(strings.TrimSpace(block.Text), "<") {
			text += "\n" + block.Text
		}
	}
	text = strings.TrimSpace(text)
	return !strings.HasPrefix(text, "<") && actionRequest.MatchString(text) && !notAction.MatchString(text)
}

var futureRead = regexp.MustCompile(`(?i)^(?:我(?:现在)?(?:会先|先)(?:来|去)?(?:读取?|查看|检查|搜索|查找|打开)|(?:i(?:'ll|’ll| will)|let me)\s+(?:first\s+)?(?:read|inspect|search|look (?:at|through)|open|check)\b)`)
var notBareRead = regexp.MustCompile(`(?i)[。？！!?；;\n]|\.\s|如果|若你|等你|同意|需要你|授权|权限|已经|读(?:取)?[过了]|(?:查看|检查|查找|搜索)[过了]|发现|结果是|结论|\b(?:if|unless|once you|permission|confirm|found|already)\b`)

// Match only one short unfinished announcement, never a response with an answer or an approval condition.
func bareReadPromise(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || len(text) >= toolOpeningHoldBytes {
		return false
	}
	text = strings.TrimRight(text, "。.")
	return futureRead.MatchString(text) && !notBareRead.MatchString(text)
}

// toolRefusalOpening 报告不超过 toolRefusalMaxRunes 个字符的正文开头是否出现了拒答的谓语
func toolRefusalOpening(text string) bool {
	return utf8.RuneCountInString(text) <= toolRefusalMaxRunes && toolRefusalPredicate.MatchString(text)
}

// toolCorrection 返回重新生成时附在提示词末尾的纠正说明，列出本次请求的真实工具名
func (b ToolBridge) toolCorrection() string {
	names := make([]string, 0, len(b.Definitions))
	for _, definition := range b.Definitions {
		names = append(names, definition.Name)
	}
	if b.correction == correctReadPromise {
		return fmt.Sprintf("你上一条只说明了将要读取文件，并没有实际发出工具调用。用户已经要求执行；如需读取，请在同一条回答中按协议给出真实调用，等待客户端执行。若无法执行，请直接说明原因，不要只承诺下一步。可用工具：%s。", strings.Join(names, "、"))
	}
	return fmt.Sprintf("上一次回答声称工具调用次数已用尽或无法使用工具，这不成立，该回答已作废：可用工具由客户端在用户的环境中执行，调用没有次数限制，官网内置工具的次数提示不适用于它们。可用工具：%s。助手现在按工具协议写出完成任务需要的调用。", strings.Join(names, "、"))
}
