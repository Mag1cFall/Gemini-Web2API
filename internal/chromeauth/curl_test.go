package chromeauth

import "testing"

// TestParseCookiesCopyAsCurl 验证开发者工具 Copy as cURL 的 bash（-b 与 -H 'cookie: …'）和 cmd（^" 引号与 ^ 转义）命令解析出其中的 Cookie，其余请求头不计入
func TestParseCookiesCopyAsCurl(t *testing.T) {
	for name, input := range map[string]string{
		"bash -b":       "curl 'https://gemini.google.com/app' \\\n  -H 'accept: text/html' \\\n  -b 'SAPISID=sapisid/value; __Secure-1PSID=g.a000-psid; NID=nid=1' \\\n  -H 'user-agent: Mozilla/5.0'",
		"bash -H":       "curl 'https://gemini.google.com/app' \\\n  -H 'accept: text/html' \\\n  -H 'cookie: SAPISID=sapisid/value; __Secure-1PSID=g.a000-psid; NID=nid=1' \\\n  --compressed",
		"bash --header": "curl 'https://gemini.google.com/app' \\\n  --header 'Cookie: SAPISID=sapisid/value; __Secure-1PSID=g.a000-psid; NID=nid=1'",
		"cmd -b":        "curl ^\"https://gemini.google.com/app^\" ^\r\n  -H ^\"accept: text/html^\" ^\r\n  -b ^\"SAPISID=sapisid/value; __Secure-1PSID=g.a000-psid; NID=nid^=1^\" ^\r\n  -H ^\"user-agent: Mozilla/5.0^\"",
	} {
		cookies, err := parseCookies(input)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		values := map[string]string{}
		for _, cookie := range cookies {
			values[cookie.Name] = cookie.Value
		}
		if len(values) != 3 || values["SAPISID"] != "sapisid/value" || values["__Secure-1PSID"] != "g.a000-psid" || values["NID"] != "nid=1" {
			t.Errorf("%s: cookies = %v", name, values)
		}
	}
}
