package gemini

import "testing"

// TestUsageWindowRemaining 验证官网用量响应中五小时与每周窗口的剩余点数随窗口一起解析（免费与 Ultra 账号的官网现场）
func TestUsageWindowRemaining(t *testing.T) {
	for name, test := range map[string]struct {
		body            string
		current, weekly float64
	}{
		"free": {
			body:    ")]}'\n\n197\n" + `[["wrb.fr","jSf9Qc","[1,[[12096,0,2,[[1792112990,846427000]]],[600,0,1,[[1791950990,846365000]]]],false,[[true]]]",null,null,null,"generic"],["di",152],["af.httprm",152,"-8411391104097541964",4]]` + "\n25\n" + `[["e",4,null,null,233]]` + "\n",
			current: 600, weekly: 12096,
		},
		"ultra": {
			body:    ")]}'\n\n237\n" + `[["wrb.fr","jSf9Qc","[6,[[10,0,4,null,null,[[1791955052,789245000],2]],[12000,0,1,[[1791955052,789245000]]],[241920,0,2,[[1792541852,789247000]]]],false]",null,null,null,"generic"],["di",173],["af.httprm",172,"-5734398498676736100",6]]` + "\n25\n" + `[["e",4,null,null,273]]` + "\n",
			current: 12000, weekly: 241920,
		},
	} {
		usage, err := decodeUsageResponse([]byte(test.body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if usage.Current == nil || usage.Current.Remaining == nil || *usage.Current.Remaining != test.current {
			t.Errorf("%s: current = %+v, want remaining %v", name, usage.Current, test.current)
		}
		if usage.Weekly == nil || usage.Weekly.Remaining == nil || *usage.Weekly.Remaining != test.weekly {
			t.Errorf("%s: weekly = %+v, want remaining %v", name, usage.Weekly, test.weekly)
		}
	}
}
