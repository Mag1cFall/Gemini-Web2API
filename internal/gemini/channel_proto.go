package gemini

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

type protoField struct {
	num    protowire.Number
	typ    protowire.Type
	varint uint64
	bytes  []byte
}

func parseProtoFields(data []byte) ([]protoField, bool) {
	var fields []protoField
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return nil, false
		}
		data = data[n:]
		switch typ {
		case protowire.VarintType:
			val, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return nil, false
			}
			fields = append(fields, protoField{num: num, typ: typ, varint: val})
			data = data[m:]
		case protowire.BytesType:
			val, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return nil, false
			}
			fields = append(fields, protoField{num: num, typ: typ, bytes: val})
			data = data[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return nil, false
			}
			data = data[m:]
		}
	}
	return fields, true
}

func protoFirstString(data []byte) string {
	if fields, ok := parseProtoFields(data); ok {
		for _, field := range fields {
			if field.num == 1 && field.typ == protowire.BytesType && utf8.Valid(field.bytes) {
				return string(field.bytes)
			}
		}
	}
	if utf8.Valid(data) {
		return string(data)
	}
	return ""
}

func protoNestedInt(data []byte, path ...protowire.Number) (uint64, bool) {
	cur := data
	for i, target := range path {
		fields, ok := parseProtoFields(cur)
		if !ok {
			return 0, false
		}
		last := i == len(path)-1
		var matched *protoField
		for idx := range fields {
			if fields[idx].num == target {
				matched = &fields[idx]
				break
			}
		}
		if matched == nil {
			return 0, false
		}
		if last {
			if matched.typ == protowire.VarintType {
				return matched.varint, true
			}
			if matched.typ == protowire.BytesType {
				if val, m := protowire.ConsumeVarint(matched.bytes); m > 0 {
					return val, true
				}
			}
			return 0, false
		}
		if matched.typ != protowire.BytesType {
			return 0, false
		}
		cur = matched.bytes
	}
	return 0, false
}

func (ch *channel) handleBinaryFrame(ctx context.Context, raw []byte, yield func(streamRecord) error) (bool, error) {
	fields, ok := parseProtoFields(raw)
	if !ok {
		return false, fmt.Errorf("解析二进制官网回答失败: 无效的 protobuf 帧")
	}
	var endFrame bool
	var listData [][]byte
	for _, field := range fields {
		switch field.num {
		case 2:
			if field.typ == protowire.BytesType {
				listData = append(listData, field.bytes)
			}
		case 4:
			endFrame = true
		}
	}
	for _, listBytes := range listData {
		listFields, ok := parseProtoFields(listBytes)
		if !ok {
			continue
		}
		for _, item := range listFields {
			if item.num != 7 || item.typ != protowire.BytesType {
				continue
			}
			for _, rootBytes := range extractBinaryRoots(item.bytes) {
				root, hasHeartbeat, heartbeatNum := decodeBinaryRoot(rootBytes)
				if hasHeartbeat {
					if err := yield(streamRecord{payload: []any{map[string]any{"37": []any{float64(heartbeatNum)}}}}); err != nil {
						return false, err
					}
				}
				if root != nil {
					if err := yield(streamRecord{payload: root}); err != nil {
						return false, err
					}
				}
				switch token, ok := jspbString(root, 25); {
				case ok && token == channelCommitted:
					if err := ch.end(ctx); err != nil {
						return false, err
					}
				case ok:
					return true, yield(streamRecord{end: true})
				}
			}
		}
	}
	if endFrame {
		return true, yield(streamRecord{end: true})
	}
	return false, nil
}

func extractBinaryRoots(f7Bytes []byte) [][]byte {
	fields, ok := parseProtoFields(f7Bytes)
	if !ok {
		return nil
	}
	var roots [][]byte
	for _, f := range fields {
		if f.typ != protowire.BytesType {
			continue
		}
		switch f.num {
		case 1:
			if root := extractBinaryRootFromItem(f.bytes); len(root) > 0 {
				roots = append(roots, root)
			}
		case 4:
			innerFields, ok := parseProtoFields(f.bytes)
			if !ok {
				continue
			}
			for _, inf := range innerFields {
				if inf.num == 4 && inf.typ == protowire.BytesType && len(inf.bytes) > 0 {
					roots = append(roots, inf.bytes)
					break
				}
			}
		}
	}
	return roots
}

func extractBinaryRootFromItem(itemBytes []byte) []byte {
	itemFields, ok := parseProtoFields(itemBytes)
	if !ok {
		return nil
	}
	for _, f := range itemFields {
		if f.num != 4 || f.typ != protowire.BytesType {
			continue
		}
		innerFields, ok := parseProtoFields(f.bytes)
		if !ok {
			continue
		}
		for _, inf := range innerFields {
			if inf.num == 4 && inf.typ == protowire.BytesType {
				return inf.bytes
			}
		}
	}
	return nil
}

func decodeBinaryRoot(data []byte) (root []any, hasHeartbeat bool, heartbeatNum uint64) {
	fields, ok := parseProtoFields(data)
	if !ok {
		return nil, false, 0
	}
	root = make([]any, 53)
	var candidates []any
	hasContent := false
	for _, field := range fields {
		switch field.num {
		case 2:
			if field.typ != protowire.BytesType {
				continue
			}
			if session := decodeBinarySession(field.bytes); session != nil {
				root[1] = session
				hasContent = true
			}
		case 5:
			if field.typ != protowire.BytesType {
				continue
			}
			if candidate := decodeBinaryCandidate(field.bytes); candidate != nil {
				candidates = append(candidates, candidate)
				hasContent = true
			}
		case 7:
			if field.typ != protowire.BytesType {
				continue
			}
			if progress := decodeBinaryProgress(field.bytes); progress != nil {
				root[6] = progress
				hasContent = true
			}
		case 11:
			if field.typ != protowire.BytesType {
				continue
			}
			if s := protoFirstString(field.bytes); s != "" {
				root[10] = []any{s}
				hasContent = true
			}
		case 21:
			if field.typ != protowire.BytesType {
				continue
			}
			if s := protoFirstString(field.bytes); s != "" {
				root[20] = []any{s}
				hasContent = true
			}
		case 26:
			if field.typ == protowire.BytesType && utf8.Valid(field.bytes) {
				root[25] = string(field.bytes)
				hasContent = true
			}
		case 32:
			if field.typ == protowire.VarintType {
				root[31] = float64(field.varint)
				hasContent = true
			}
		case 38:
			if field.typ == protowire.VarintType {
				hasHeartbeat, heartbeatNum = true, field.varint
			} else if field.typ == protowire.BytesType {
				if n, ok := protoNestedInt(field.bytes, 1); ok {
					hasHeartbeat, heartbeatNum = true, n
				}
			}
		case 40:
			if field.typ == protowire.BytesType && utf8.Valid(field.bytes) {
				root[39] = string(field.bytes)
				hasContent = true
			}
		case 43:
			if field.typ == protowire.BytesType && utf8.Valid(field.bytes) {
				root[42] = string(field.bytes)
				hasContent = true
			}
		case 53:
			if field.typ != protowire.BytesType {
				continue
			}
			if notice := decodeBinaryLimitNotice(field.bytes); notice != nil {
				root[52] = notice
				hasContent = true
			}
		}
	}
	if len(candidates) > 0 {
		root[4] = candidates
	}
	if !hasContent {
		return nil, hasHeartbeat, heartbeatNum
	}
	return root, hasHeartbeat, heartbeatNum
}

func decodeBinarySession(data []byte) []any {
	fields, ok := parseProtoFields(data)
	if !ok {
		return nil
	}
	var cid, rid string
	for _, f := range fields {
		if f.typ != protowire.BytesType || !utf8.Valid(f.bytes) {
			continue
		}
		switch f.num {
		case 1:
			cid = string(f.bytes)
		case 2:
			rid = string(f.bytes)
		}
	}
	if cid == "" && rid == "" {
		return nil
	}
	return []any{cid, rid}
}

func decodeBinaryCandidate(data []byte) []any {
	fields, ok := parseProtoFields(data)
	if !ok {
		return nil
	}
	candidate := make([]any, 38)
	var texts []any
	for _, f := range fields {
		switch f.num {
		case 1:
			if f.typ == protowire.BytesType && utf8.Valid(f.bytes) {
				candidate[0] = string(f.bytes)
			}
		case 2:
			if f.typ == protowire.BytesType {
				if s := protoFirstString(f.bytes); s != "" {
					texts = append(texts, s)
				}
			}
		case 9:
			if f.typ == protowire.VarintType {
				candidate[8] = []any{float64(f.varint)}
			} else if f.typ == protowire.BytesType {
				if phase, ok := protoNestedInt(f.bytes, 1); ok {
					candidate[8] = []any{float64(phase)}
				}
			}
		case 38:
			if f.typ == protowire.BytesType {
				if sub, ok := parseProtoFields(f.bytes); ok {
					for _, sf := range sub {
						if sf.num == 1 && sf.typ == protowire.BytesType {
							if thought := protoFirstString(sf.bytes); thought != "" {
								candidate[37] = []any{[]any{thought}}
								break
							}
						}
					}
				}
			}
		}
	}
	if len(texts) > 0 {
		candidate[1] = texts
	}
	return candidate
}

func decodeBinaryProgress(data []byte) []any {
	fields, ok := parseProtoFields(data)
	if !ok {
		return nil
	}
	raw := make([]any, 13)
	set := false
	for _, f := range fields {
		switch f.num {
		case 2:
			if f.typ != protowire.BytesType {
				continue
			}
			sub, ok := parseProtoFields(f.bytes)
			if !ok {
				continue
			}
			entry := make([]any, 4)
			for _, sf := range sub {
				switch sf.num {
				case 1:
					if sf.typ == protowire.BytesType && utf8.Valid(sf.bytes) {
						entry[0] = string(sf.bytes)
					}
				case 3:
					if sf.typ == protowire.VarintType {
						entry[2] = float64(sf.varint)
					}
				case 4:
					if sf.typ == protowire.BytesType {
						if cat, ok := protoNestedInt(sf.bytes, 2, 8, 1); ok {
							cSlice := make([]any, 8)
							cSlice[7] = []any{float64(cat)}
							entry[3] = []any{nil, cSlice}
						}
					}
				}
			}
			raw[1] = entry
			set = true
		case 13:
			if f.typ == protowire.BytesType {
				if task, ok := protoNestedInt(f.bytes, 5, 1); ok {
					tSlice := make([]any, 5)
					tSlice[4] = []any{float64(task)}
					raw[12] = tSlice
					set = true
				}
			}
		}
	}
	if !set {
		return nil
	}
	return raw
}

func decodeBinaryLimitNotice(data []byte) []any {
	fields, ok := parseProtoFields(data)
	if !ok {
		return nil
	}
	var title, detail string
	for _, f := range fields {
		if f.typ != protowire.BytesType {
			continue
		}
		switch f.num {
		case 1:
			title = protoFirstString(f.bytes)
		case 2:
			detail = protoFirstString(f.bytes)
		}
	}
	if title == "" && detail == "" {
		return nil
	}
	return []any{[]any{title}, []any{detail}}
}

func channelBinaryStatus(encoded string) streamRecord {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return streamRecord{err: retryableProtocolError(fmt.Sprintf("解析生成会话错误状态失败: %v", err), nil)}
	}
	fields, ok := parseProtoFields(raw)
	if !ok {
		return streamRecord{err: retryableProtocolError("解析生成会话错误状态失败: 无效 protobuf", nil)}
	}
	var code uint64
	var message string
	for _, f := range fields {
		switch f.num {
		case 1:
			if f.typ == protowire.VarintType {
				code = f.varint
			}
		case 2:
			if f.typ == protowire.BytesType && utf8.Valid(f.bytes) {
				message = string(f.bytes)
			}
		case 3:
			if f.typ != protowire.BytesType {
				continue
			}
			detailFields, ok := parseProtoFields(f.bytes)
			if !ok {
				continue
			}
			var typeURL string
			var valueBytes []byte
			for _, df := range detailFields {
				switch df.num {
				case 1:
					if df.typ == protowire.BytesType {
						typeURL = string(df.bytes)
					}
				case 2:
					if df.typ == protowire.BytesType {
						valueBytes = df.bytes
					}
				}
			}
			if len(valueBytes) > 0 && (typeURL == "" || strings.Contains(typeURL, "Bard")) {
				if bardCode, ok := protoNestedInt(valueBytes, 1); ok && bardCode > 0 {
					return streamRecord{bardCode: int(bardCode)}
				}
			}
		}
	}
	if code == 16 {
		return streamRecord{err: &ProtocolError{
			HTTPStatus: 401, Code: 401, Retryable: true, Cause: ErrSignedOut,
			Message: fmt.Sprintf("生成会话显示未登录（状态 16）: %s", message),
		}}
	}
	return streamRecord{err: retryableProtocolError(fmt.Sprintf("生成会话返回错误状态 %d: %s", code, message), nil)}
}
