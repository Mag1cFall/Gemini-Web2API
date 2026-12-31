package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/Gemini-Web2API/internal/logging"
)

// turnPollInterval 是读取会话中后台生成回答的轮询间隔
var turnPollInterval = 30 * time.Second

// turnPollMaxWait 是普通对话断流恢复后台轮询的总时长上限，防止上游残缺/中止轮次永久停留在非 PhaseComplete 状态引发无限轮询
var turnPollMaxWait = 3 * time.Minute

// turnPollLongMaxWait 是 Deep Research、视频生成与 Task 等真正长后台任务的总轮询时长上限
var turnPollLongMaxWait = 35 * time.Minute

// turnStallPolls 是普通对话断流恢复轮询中，候选内容与阶段连续毫无变化达到该次数后判定停滞并退出
var turnStallPolls = 4

// turnMissingPolls 是会话中连续读不到本轮回答时放弃等待的轮询次数
const turnMissingPolls = 4

// turnPollDelay 返回第 polls 次后台轮询前的等待时长：标准长周期下按 1/10、1/6、1/3、1/2 渐进收敛到 base（30s 下为 3s、5s、10s、15s、30s），加快断流恢复与短任务收尾
func turnPollDelay(polls int, base time.Duration) time.Duration {
	if base < time.Second {
		return base
	}
	switch polls {
	case 1:
		return base / 10
	case 2:
		return base / 6
	case 3:
		return base / 3
	case 4:
		return base / 2
	default:
		return base
	}
}

// deepResearch 按官网流程发送研究计划轮，以计划卡片的确认按钮文字发送确认轮，再轮询会话直到报告完成；计划、确认回复与研究进度作为思考输出，完成后的回答与报告作为正文输出；计划轮没有计划卡片时该轮回答即为结果
func (c *Client) deepResearch(ctx context.Context, request GenerateRequest, model Model, emit func(Event) error) error {
	if request.Conversation == nil {
		request.Conversation = NewConversationState()
	}
	var confirmLabel string
	var planEvents []Event
	plan := request
	plan.researchPlan = &confirmLabel
	if err := c.stream(ctx, plan, func(event Event) error {
		planEvents = append(planEvents, event)
		return nil
	}, true); err != nil {
		return err
	}
	output := emit
	thoughts := &researchThoughts{emit: emit}
	if confirmLabel != "" {
		output = thoughts.turn
	}
	for _, event := range planEvents {
		if err := output(event); err != nil {
			return err
		}
	}
	if confirmLabel == "" {
		return nil
	}
	confirm := request
	confirm.Prompt, confirm.Files, confirm.Branch, confirm.researchConfirm = confirmLabel, nil, false, true
	if err := c.stream(ctx, confirm, thoughts.turn, true); err != nil {
		return err
	}
	return c.awaitTurn(ctx, request.Conversation, nil, model, model.thinkingLevel(request.ThinkingLevel), true, thoughts.progress, nil, newReportFailureTextGuard(emit).Emit)
}

// researchThoughts 把 Deep Research 计划轮与确认轮的正文、研究进度转成思考增量
type researchThoughts struct {
	emit    func(Event) error
	written bool
	pending bool
	seen    map[string]struct{}
}

// turn 转发计划轮与确认轮的会话与元数据事件，正文改为思考，轮次之间以空行分隔
func (r *researchThoughts) turn(event Event) error {
	switch event.Kind {
	case EventText:
		if event.Operation != SnapshotAppend || event.Delta == "" {
			return nil
		}
		delta := event.Delta
		if r.written && !r.pending {
			delta = "\n\n" + delta
		}
		r.written, r.pending = true, true
		return r.emit(Event{Kind: EventThought, Candidate: event.Candidate, Operation: SnapshotAppend, Delta: delta})
	case EventDone:
		r.pending = false
		return nil
	case EventSession, EventMetadata, EventError:
		return r.emit(event)
	}
	return nil
}

// progress 把研究卡片 candidate[12]["58"] 中新出现的步骤与来源标题作为思考输出
func (r *researchThoughts) progress(candidate []any) error {
	if r.seen == nil {
		r.seen = make(map[string]struct{})
	}
	card, ok := richContentField(candidate, 57)
	if !ok {
		return nil
	}
	stepsValue, _ := valueAt(card, 1, 4, 2)
	steps, _ := stepsValue.([]any)
	for _, step := range steps {
		line, _ := stringAt(step, 4, 1)
		if line == "" {
			line, _ = stringAt(step, 4, 2, 2)
		}
		if _, seen := r.seen[line]; line == "" || seen {
			continue
		}
		r.seen[line] = struct{}{}
		if err := r.emit(Event{Kind: EventThought, Operation: SnapshotAppend, Delta: "\n\n" + line}); err != nil {
			return err
		}
	}
	return nil
}

// turnDecodedError 表示 hNvQHb 已取回本轮回答，但在解码或模型核对阶段返回了明确错误
type turnDecodedError struct {
	err error
}

func (e *turnDecodedError) Error() string { return e.err.Error() }
func (e *turnDecodedError) Unwrap() error { return e.err }

// candidatePollFingerprint 返回后台轮询中候选回答的进展指纹，用于识别上游残缺/冻结轮次
func candidatePollFingerprint(values []any, phase int) string {
	text, _ := stringAt(values, 1, 0)
	thought, _ := stringAt(values, 37, 0, 0)
	rcid, _ := stringAt(values, 0)
	rawLen := 0
	if len(values) > 0 {
		if encoded, err := json.Marshal(values); err == nil {
			rawLen = len(encoded)
		}
	}
	return rcid + "|" + strconv.Itoa(phase) + "|" + strconv.Itoa(len(text)) + ":" + strconv.Itoa(len(thought)) + ":" + strconv.Itoa(rawLen)
}

// awaitTurn 以 hNvQHb 轮询会话中本轮回答，读到后按生成流解析该回答：调用方仍持有账号请求槽时轮询期间让出、返回前重新占用并调用让出协调器的恢复函数，请求槽已被首事件等待让出时保持让出；longBackground 为真表示视频/深度研究/Task 长后台任务，为假表示普通对话断流恢复（受 turnPollMaxWait 与停滞检测保护，杜绝无限轮询）
func (c *Client) awaitTurn(ctx context.Context, state *ConversationState, decoder *FrameDecoder, model Model, level ThinkingLevel, longBackground bool, progress func([]any) error, researchConfirm *string, emit func(Event) error) error {
	trace := logging.FromContext(ctx)
	trace.Background(model.ID)
	maxWait := turnPollMaxWait
	if longBackground {
		maxWait = turnPollLongMaxWait
	}
	pollCtx := ctx
	cancelPoll := func() {}
	if maxWait > 0 {
		pollCtx, cancelPoll = context.WithTimeout(ctx, maxWait)
	}
	defer cancelPoll()
	alreadyReleased := false
	hasCtrl := false
	restore := func() {}
	if ctrl, ok := ctx.Value(slotYieldContextKey{}).(SlotYieldController); ok {
		restore, alreadyReleased = ctrl()
		hasCtrl = true
	}
	if !alreadyReleased {
		c.releaseRequest()
		defer func() {
			if hasCtrl {
				if ctx.Err() != nil {
					return
				}
				c.busy.Add(1)
				if err := c.requestSlot.Acquire(ctx, 1); err != nil {
					c.busy.Add(-1)
					return
				}
				restore()
				return
			}
			c.busy.Add(1)
			_ = c.requestSlot.Acquire(context.Background(), 1)
		}()
	}
	session := state.Snapshot()
	request, err := json.Marshal([]any{session.CID, 10, nil, 1, []any{0}, []any{4, 12}, nil, 1})
	if err != nil {
		return err
	}
	timer := time.NewTimer(turnPollDelay(1, turnPollInterval))
	defer timer.Stop()
	const maxTurnTransportErrors = 12
	started := time.Now()
	missing := 0
	transportErrors := 0
	stalled := 0
	lastFingerprint := ""
	for polls := 1; ; polls++ {
		if polls > 1 {
			timer.Reset(turnPollDelay(polls, turnPollInterval))
		}
		select {
		case <-pollCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return retryableProtocolError("后台生成轮询超时未完成，终止等待", pollCtx.Err())
		case <-timer.C:
		}
		bootstrap, err := c.bootstrapSnapshot()
		if err != nil {
			return err
		}
		payload, err := c.batchExecute(pollCtx, bootstrap, batchRequest{
			rpcID: "hNvQHb", payload: string(request), sourcePath: "/app/" + strings.TrimPrefix(session.CID, "c_"),
			language: bootstrap.Language, extension: "[0]", mode: model.Mode, variant: model.Variant, level: level,
		})
		if err != nil && errors.Is(err, ErrTransport) && pollCtx.Err() == nil {
			transportErrors++
			if transportErrors >= maxTurnTransportErrors {
				return err
			}
			trace.Stage("后台生成轮询网络错误，下次重试", "次数", polls, "原因", err)
			continue
		}
		if err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return retryableProtocolError("后台生成轮询超时未完成，终止等待", err)
			}
			return err
		}
		transportErrors = 0
		turns, _ := arrayAt(payload, 0)
		if !slices.ContainsFunc(turns, func(turn any) bool { rid, _ := stringAt(turn, 0, 1); return rid == session.RID }) {
			if missing++; missing >= turnMissingPolls {
				return retryableProtocolError("官网会话中没有本次请求的回答", nil)
			}
			continue
		}
		missing = 0
		for _, turn := range turns {
			if rid, _ := stringAt(turn, 0, 1); rid != session.RID {
				continue
			}
			candidate, _ := valueAt(turn, 3, 0, 0)
			values, _ := candidate.([]any)
			phase, _ := intAt(candidate, 8, 0)
			if Phase(phase) != PhaseComplete {
				trace.Stage("后台生成轮询", "次数", polls, "已等待", time.Since(started).Truncate(time.Second), "阶段", phase)
				if progress != nil {
					if err := progress(values); err != nil {
						return err
					}
				}
				if !longBackground {
					// 非长后台任务下，若上游已落盘终态错误阶段（phase > PhaseComplete 且非工具阶段）或连续多轮内容无任何推进，立即退出防止无限轮询
					if phase > int(PhaseComplete) && Phase(phase) != PhaseToolComplete {
						return retryableProtocolError("上游后台回答已中止未完成，终止轮询", nil)
					}
					fp := candidatePollFingerprint(values, phase)
					if fp == lastFingerprint {
						stalled++
						if turnStallPolls > 0 && stalled >= turnStallPolls {
							return retryableProtocolError("后台生成轮询连续停滞无进展，终止等待", nil)
						}
					} else {
						lastFingerprint = fp
						stalled = 1
					}
				}
				break
			}
			hash, _ := stringAt(turn, 2, 4)
			frame := make([]any, 40)
			frame[1] = []any{session.CID, session.RID}
			frame[4] = []any{values}
			frame[39] = hash
			if decoder == nil {
				decoder = NewFrameDecoder()
				decoder.lastSession = state.Snapshot()
			}
			err := decoder.decodeTurn(frame, state, emit)
			if researchConfirm != nil {
				*researchConfirm = decoder.researchConfirm
			}
			if err != nil {
				return &turnDecodedError{err: err}
			}
			return nil
		}
	}
}
