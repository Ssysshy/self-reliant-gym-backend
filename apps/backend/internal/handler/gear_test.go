package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCleanJSON(t *testing.T) {
	cases := map[string]string{
		"纯 JSON": `{"a":1}`,
		"带围栏":    "```json\n{\"a\":1}\n```",
		"前后有解释":  "结果如下：{\"a\":1} 希望有帮助",
		"没有对象":   "模型挂了",
	}
	for name, in := range cases {
		got := cleanJSON(in)
		if name == "没有对象" {
			if got != in {
				t.Fatalf("%s: 期望原样返回，得到 %q", name, got)
			}
			continue
		}
		var v map[string]int
		if e := json.Unmarshal([]byte(got), &v); e != nil || v["a"] != 1 {
			t.Fatalf("%s: 清洗后不是合法 JSON：%q（%v）", name, got, e)
		}
	}
}

func TestNormalizeGearAdvice(t *testing.T) {
	a := gearAdvice{
		Name:         "  坐姿推胸机  ",
		Category:     "不存在的分类",
		Confidence:   1.8,
		Steps:        []string{"  调座椅  ", "", "推起", "回放", "四", "五", "六", "七", "八", "九"},
		Alternatives: nil,
	}
	normalizeGearAdvice(&a)
	if a.Name != "坐姿推胸机" {
		t.Fatalf("名称没有去掉首尾空格：%q", a.Name)
	}
	if a.Category != "其他" {
		t.Fatalf("未知分类应回落到「其他」，得到 %q", a.Category)
	}
	if a.Confidence != 1 {
		t.Fatalf("置信度没有夹到 1：%v", a.Confidence)
	}
	if len(a.Steps) != 8 {
		t.Fatalf("步骤应封顶 8 条，得到 %d", len(a.Steps))
	}
	if a.Alternatives == nil || len(a.Alternatives) != 0 {
		t.Fatalf("空数组应保持为空数组，不能是 null：%#v", a.Alternatives)
	}
}

func TestCallGearModel(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("请求路径不对：%s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("Authorization 不对：%q", r.Header.Get("Authorization"))
		}
		if e := json.NewDecoder(r.Body).Decode(&body); e != nil {
			t.Errorf("请求体不是 JSON：%v", e)
		}
		w.Header().Set("Content-Type", "application/json")
		content := "```json\n{\"is_equipment\":true,\"name\":\"坐姿推胸机\",\"aliases\":[\"推胸器\"],\"category\":\"固定器械\",\"confidence\":0.9,\"summary\":\"练胸\",\"muscles\":[\"胸大肌\"],\"steps\":[\"调座椅\",\"推起\",\"回放\"],\"tips\":[\"收紧肩胛\"],\"mistakes\":[\"耸肩\"],\"exercises\":[{\"name\":\"坐姿推胸\",\"muscles\":[\"胸大肌\"],\"sets\":\"3 组 × 10-12 次\",\"tip\":\"手肘不要锁死\"}],\"alternatives\":[]}\n```"
		reply, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
			"usage":   map[string]int{"prompt_tokens": 1200, "completion_tokens": 300},
		})
		_, _ = w.Write(reply)
	}))
	defer srv.Close()

	t.Setenv("ARK_BASE_URL", srv.URL)
	t.Setenv("ARK_MODEL", "test-vision")
	a, u, e := callGearModel(context.Background(), "test-key", "image/jpeg", []byte("fake-image"))
	if e != nil {
		t.Fatalf("调用失败：%v", e)
	}
	if !a.IsEquipment || a.Name != "坐姿推胸机" || len(a.Steps) != 3 {
		t.Fatalf("解析结果不对：%+v", a)
	}
	if len(a.Exercises) != 1 || a.Exercises[0].Name != "坐姿推胸" {
		t.Fatalf("动作建议解析不对：%+v", a.Exercises)
	}
	if u.In != 1200 || u.Out != 300 {
		t.Fatalf("用量解析不对：%+v", u)
	}
	if body["model"] != "test-vision" {
		t.Fatalf("模型没有按环境变量下发：%v", body["model"])
	}
	if thinking, _ := body["thinking"].(map[string]any); thinking["type"] != "disabled" {
		t.Fatalf("应关闭深度思考：%v", body["thinking"])
	}
	if rf, _ := body["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Fatalf("应要求 JSON 输出：%v", body["response_format"])
	}
}

func TestGearDailyLimit(t *testing.T) {
	if gearDailyLimit != 20 {
		t.Fatalf("会员每日次数应为 20，当前 %d", gearDailyLimit)
	}
	if msg := gearQuotaMessage(true); !strings.Contains(msg, "20") {
		t.Fatalf("会员超额提示没带 20：%q", msg)
	}
	if msg := gearQuotaMessage(false); !strings.Contains(msg, "20") {
		t.Fatalf("非会员提示没带会员额度：%q", msg)
	}
}

func TestGearKeyAndMatch(t *testing.T) {
	if gearKey("坐姿推胸机") != gearKey("推胸机") {
		t.Fatalf("修饰词没有归一：%q vs %q", gearKey("坐姿推胸机"), gearKey("推胸机"))
	}
	if gearKey("史密斯机") != "史密斯" {
		t.Fatalf("后缀没有去掉：%q", gearKey("史密斯机"))
	}
	list := []string{"推胸机", "史密斯机", "高位下拉机", "哑铃"}
	got := matchGearEquipment("坐姿推胸机", list)
	if len(got) == 0 || got[0] != "推胸机" {
		t.Fatalf("坐姿推胸机应优先匹配推胸机，得到 %v", got)
	}
	got = matchGearEquipment("史密斯", list)
	if len(got) == 0 || got[0] != "史密斯机" {
		t.Fatalf("史密斯应匹配史密斯机，得到 %v", got)
	}
	if got = matchGearEquipment("跑步机", list); len(got) != 0 {
		t.Fatalf("库里没有的器材不应硬匹配，得到 %v", got)
	}
}

func TestMergeGearExercises(t *testing.T) {
	lib := []gearExerciseBrief{{ID: 1, Name: "坐姿推胸", Source: "library"}}
	model := []gearModelExercise{
		{Name: "坐姿推胸", Sets: "3 组 × 10 次"},
		{Name: "哑铃卧推", Muscles: []string{"胸大肌"}, Sets: "3 组 × 12 次", Tip: "肘部略收"},
		{Name: "上斜俯卧撑", Muscles: []string{"胸大肌"}, Sets: "3 组 × 15 次"},
		{Name: "双杠臂屈伸", Muscles: []string{"胸大肌", "肱三头肌"}, Sets: "3 组 × 8 次"},
		{Name: "绳索夹胸", Muscles: []string{"胸大肌"}, Sets: "3 组 × 12 次"},
		{Name: "第五个补充", Muscles: []string{"胸大肌"}},
		{Name: "第六个补充", Muscles: []string{"胸大肌"}},
	}
	got := mergeGearExercises(lib, model)
	if len(got) != gearExerciseLimit {
		t.Fatalf("动作应封顶 %d 条，得到 %d", gearExerciseLimit, len(got))
	}
	if got[0].Source != "library" || got[1].Source != "model" {
		t.Fatalf("库内动作应排在模型建议前面：%+v", got)
	}
	seen := map[string]bool{}
	for _, e := range got {
		if seen[gearKey(e.Name)] {
			t.Fatalf("出现重复动作：%s", e.Name)
		}
		seen[gearKey(e.Name)] = true
	}
}
