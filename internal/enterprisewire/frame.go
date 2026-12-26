// Package enterprisewire decodes the task events shared by the direct and browser transports.
package enterprisewire

import (
	"fmt"
	"iter"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const Endpoint = "https://aiplatform.clients6.google.com/ws/google.cloud.aiplatform.v1beta1.TaskService/CreateTaskBidiStream"

type Usage struct {
	PromptTokens     int
	CompletionTokens int
	ThoughtTokens    int
	TotalTokens      int
}

type Frame struct {
	Name, Role, Text, Thought string
	State                     int
	Usage                     *Usage
	Narration                 bool
}

// 重复的文本 part 需要保留顺序。只进入已知的消息字段，忽略其他载荷。
type decoder struct{ err error }

func (d *decoder) fields(data []byte, want protowire.Type) iter.Seq2[protowire.Number, []byte] {
	return func(yield func(protowire.Number, []byte) bool) {
		for len(data) > 0 && d.err == nil {
			num, typ, n := protowire.ConsumeTag(data)
			if n < 0 {
				d.err = protowire.ParseError(n)
				return
			}
			if !num.IsValid() {
				d.err = fmt.Errorf("无效的 Enterprise 字段编号 %d", num)
				return
			}
			data = data[n:]
			size := protowire.ConsumeFieldValue(num, typ, data)
			if size < 0 {
				d.err = protowire.ParseError(size)
				return
			}
			value := data[:size]
			data = data[size:]
			if typ != want {
				continue
			}
			if typ == protowire.BytesType {
				value, _ = protowire.ConsumeBytes(value)
			}
			if !yield(num, value) {
				return
			}
		}
	}
}

func (d *decoder) content(data []byte, role *string) string {
	var text strings.Builder
	for n, part := range d.fields(data, protowire.BytesType) {
		if n == 1 && role != nil {
			*role = string(part)
		}
		if n != 2 {
			continue
		}
		for k, item := range d.fields(part, protowire.BytesType) {
			if k != 10 {
				continue
			}
			for field, value := range d.fields(item, protowire.BytesType) {
				if field == 3 {
					text.Write(value)
				}
			}
		}
	}
	return text.String()
}

func (d *decoder) event(data []byte, frame *Frame) {
	for n, b := range d.fields(data, protowire.BytesType) {
		switch n {
		case 1:
			var answer strings.Builder
			for kind, content := range d.fields(b, protowire.BytesType) {
				switch kind {
				case 12:
					answer.WriteString(d.content(content, &frame.Role))
				case 3: // 页面可见的思考摘要
					if summary := d.content(content, nil); summary != "" {
						frame.Thought = summary
					}
				}
			}
			if answer.Len() > 0 {
				frame.Text = answer.String()
			}
		case 2:
			for k, v := range d.fields(b, protowire.VarintType) {
				if k == 1 {
					state, _ := protowire.ConsumeVarint(v)
					frame.State = int(state)
				}
			}
		case 13:
			u := &Usage{}
			for k, v := range d.fields(b, protowire.VarintType) {
				count, _ := protowire.ConsumeVarint(v)
				switch k {
				case 6:
					u.TotalTokens = int(count)
				case 7:
					u.PromptTokens = int(count)
				case 11:
					u.CompletionTokens = int(count)
				case 16:
					u.ThoughtTokens = int(count)
				}
			}
			frame.Usage = u
		}
	}
}

func DecodeTask(data []byte) (Frame, error) {
	var frame Frame
	var d decoder
	for n, b := range d.fields(data, protowire.BytesType) {
		switch n {
		case 1:
			for k, value := range d.fields(b, protowire.BytesType) {
				if k == 1 {
					frame.Name = string(value)
				}
			}
		case 3:
			d.event(b, &frame)
		}
	}
	if d.err != nil {
		return Frame{}, fmt.Errorf("解析 Enterprise 任务帧: %w", d.err)
	}
	// 未携带用量的帧仍可能是正文，只有显式零用量的模型消息才是旁白。
	u := frame.Usage
	frame.Narration = frame.Role == "model" && u != nil && u.PromptTokens == 0 && u.CompletionTokens == 0 && u.TotalTokens == 0
	return frame, nil
}
