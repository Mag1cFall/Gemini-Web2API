package chromeauth

import (
	"regexp"
	"strings"
)

// curlCookiePattern 匹配开发者工具 Copy as cURL 命令中的 Cookie：-b、--cookie、-H 或 --header 'cookie: …'，引号为 bash 的单引号、$'…' 或 cmd 的 ^"…^"
var curlCookiePattern = regexp.MustCompile(`(?i)(?:\s(?:-b|--cookie)\s+|\s(?:-H|--header)\s+(\$?'|\^?")cookie:\s*)`)

// isCurlCommand 报告文本是否为 curl 命令
func isCurlCommand(text string) bool {
	return len(text) > 5 && strings.EqualFold(text[:5], "curl ")
}

// curlCookie 返回 Copy as cURL 命令中的 Cookie Header 值，命令不带 Cookie 时为空
func curlCookie(command string) string {
	location := curlCookiePattern.FindStringSubmatchIndex(command)
	if location == nil {
		return ""
	}
	rest := command[location[1]:]
	quote := ""
	if location[2] >= 0 {
		quote = command[location[2]:location[3]]
	} else {
		for _, candidate := range []string{"$'", "'", `^"`, `"`} {
			if strings.HasPrefix(rest, candidate) {
				quote, rest = candidate, rest[len(candidate):]
				break
			}
		}
	}
	switch quote {
	case "$'", "'":
		value, _, _ := strings.Cut(rest, "'")
		return value
	case `^"`:
		var value strings.Builder
		for index := 0; index < len(rest); index++ {
			if rest[index] == '^' && index+1 < len(rest) {
				if rest[index+1] == '"' {
					break
				}
				index++
			}
			value.WriteByte(rest[index])
		}
		return value.String()
	case `"`:
		value, _, _ := strings.Cut(rest, `"`)
		return value
	}
	return ""
}
