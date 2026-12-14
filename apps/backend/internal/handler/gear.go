package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 拍照识器材的次数规则：
//   - 非会员终身 3 次体验（trial_bonus 预留给后续激励广告，看一次加一次）
//   - 会员每天 20 次
//
// 识别结果按图片 hash 缓存 30 天：同一张图重复识别不再产生模型费用，
// 但次数照扣——否则用户会拿同一张图反复点，账就对不上了。
const (
	gearTrialLimit    = 3
	gearDailyLimit    = 20
	gearImageMax      = 6 << 20
	gearCacheDays     = 30
	gearHistoryKeep   = 5
	gearExerciseLimit = 5
)

var (
	gearZone = time.FixedZone("北京", 8*3600)
	gearHTTP = &http.Client{Timeout: 25 * time.Second}
)

// gearPrompt 是识别的核心。要求模型直接输出 JSON，并且不确定时降置信度、
// 不猜品牌型号，避免一本正经地编造器械名。
const gearPrompt = `你是健身房器材识别助手。请看图里最主要的健身器材，给出它是什么、怎么用。

只输出一个 JSON 对象，不要 markdown、不要多余文字，字段如下：
{
  "is_equipment": true,
  "name": "坐姿推胸机",
  "aliases": ["坐姿推胸器"],
  "category": "固定器械",
  "confidence": 0.92,
  "summary": "练胸的固定器械，轨迹稳定，适合新手找发力",
  "muscles": ["胸大肌", "肱三头肌"],
  "steps": ["调座椅：手柄与胸口齐平", "选重量：插销插稳", "背部贴紧靠垫，双手握把", "推到手肘将直，慢慢回放"],
  "tips": ["肩胛骨向后向下收紧", "发力时呼气，回放时吸气"],
  "mistakes": ["耸肩、用惯性甩重量", "回放太快，胸口失去张力"],
  "exercises": [
    {"name": "坐姿推胸", "muscles": ["胸大肌"], "sets": "3 组 × 10-12 次", "tip": "手肘不要锁死"}
  ],
  "alternatives": []
}

规则：
1. category 只能是：固定器械、自由重量、有氧器械、小工具、其他。
2. steps 3 到 6 条，按真实操作顺序写，每条 30 字以内，用大白话。
3. tips 2 到 4 条，讲发力、呼吸和安全注意事项。
4. mistakes 2 到 4 条，写新手最常见的错误。
5. 不要猜品牌和型号；看不清就只描述器材类型。
6. 图里不是健身器材时：is_equipment 为 false，name 为空字符串，confidence 为 0，所有数组为空。
7. 拿不准具体名称时：confidence 低于 0.5，并在 alternatives 里给 2 到 3 个可能的名字。
8. exercises 给 3 到 4 个，优先用图里这台器材能做的动作；不够时补同一肌群的哑铃或自重替代动作。
   每个动作 name 20 字以内，sets 用「3 组 × 10-12 次」这种格式，tip 20 字以内，不要写品牌。`

type gearAdvice struct {
	IsEquipment  bool     `json:"is_equipment"`
	Name         string   `json:"name"`
	Aliases      []string `json:"aliases"`
	Category     string   `json:"category"`
	Confidence   float64  `json:"confidence"`
	Summary      string   `json:"summary"`
	Muscles      []string `json:"muscles"`
	Steps        []string `json:"steps"`
	Tips         []string `json:"tips"`
	Mistakes     []string `json:"mistakes"`
	Alternatives []string `json:"alternatives"`
	// Exercises 是模型给的动作用作补充；Matched 是「库内动作 + 模型补充」合并后的最终列表。
	// Matched 只写进历史，不写进全局缓存：库里动作 ID 可能变，缓存要能独立复用。
	Exercises []gearModelExercise `json:"exercises"`
	Matched   []gearExerciseBrief `json:"matched,omitempty"`
}

type gearModelExercise struct {
	Name    string   `json:"name"`
	Muscles []string `json:"muscles"`
	Sets    string   `json:"sets"`
	Tip     string   `json:"tip"`
}

// gearExerciseBrief 是页面展示用的一条动作。Source=library 时 ID 可直接进动作详情；
// Source=model 时 ID 为 0，只展示名称、建议组数和一句要点。
type gearExerciseBrief struct {
	ID        uint
	Name      string
	Muscle    string
	SubMuscle string
	Category  string
	Equipment string
	ImageURL  string
	Source    string
	Sets      string
	Tip       string
}

// gearQuotaState 直接下发给小程序，字段名沿用项目里的 PascalCase。
type gearQuotaState struct {
	Member      bool
	Limit       int
	MemberLimit int
	Used        int
	Remaining   int
}

type gearUsage struct{ In, Out int }

type gearQuotaRow struct {
	UserID     uint `gorm:"primaryKey"`
	TrialUsed  int
	TrialBonus int
	Day        time.Time
	DayUsed    int
}

func (gearQuotaRow) TableName() string { return "gear_quotas" }

type gearRecognition struct {
	ID        uint
	ImageHash string
	Name      string
	Payload   string `gorm:"type:json"`
	Model     string
	Hits      int
	CreatedAt time.Time
}

func (gearRecognition) TableName() string { return "gear_recognitions" }

// gearHistory 是用户自己的最近 5 条识别记录。与 gear_recognitions 的区别：
// 前者按图片 hash 全局去重（省钱），后者按用户留档（展示与改名）。
type gearHistory struct {
	ID        uint
	UserID    uint
	Name      string
	Payload   string `gorm:"type:json"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (gearHistory) TableName() string { return "gear_histories" }

func gearModel() string {
	if v := strings.TrimSpace(os.Getenv("ARK_MODEL")); v != "" {
		return v
	}
	return "doubao-seed-2-0-mini-260428"
}

func gearBaseURL() string {
	v := strings.TrimRight(strings.TrimSpace(os.Getenv("ARK_BASE_URL")), "/")
	if v == "" {
		v = "https://ark.cn-beijing.volces.com/api/v3"
	}
	return v
}

func gearDay() string { return time.Now().In(gearZone).Format("2006-01-02") }

// gearQuotaInfo 让页面上来就知道还剩几次，不用等识别失败才提示。
func gearQuotaInfo(c *gin.Context) {
	var u User
	if e := db.First(&u, uid(c)).Error; e != nil {
		save(c, nil, e)
		return
	}
	st, e := gearState(u.ID, u.Expires.After(time.Now()))
	if e != nil {
		save(c, nil, e)
		return
	}
	c.JSON(200, st)
}

// gearHistoryList 返回本人最近 5 条。最多 5 条，直接把全文带下去，
// 展开历史时不用再请求一次。
func gearHistoryList(c *gin.Context) {
	var rows []gearHistory
	if e := db.Where("user_id = ?", uid(c)).Order("id DESC").Limit(gearHistoryKeep).Find(&rows).Error; e != nil {
		save(c, nil, e)
		return
	}
	items := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		var a gearAdvice
		if json.Unmarshal([]byte(r.Payload), &a) != nil {
			continue
		}
		// 旧数据补齐空数组和分类，别让页面的 .length 拿到 null
		normalizeGearAdvice(&a)
		items = append(items, gin.H{
			"ID":           r.ID,
			"Name":         r.Name,
			"Aliases":      a.Aliases,
			"Category":     a.Category,
			"Confidence":   a.Confidence,
			"Summary":      a.Summary,
			"Muscles":      a.Muscles,
			"Steps":        a.Steps,
			"Tips":         a.Tips,
			"Mistakes":     a.Mistakes,
			"Alternatives": a.Alternatives,
			"Exercises":    exercisesOrEmpty(a.Matched),
			"CreatedAt":    r.CreatedAt,
		})
	}
	c.JSON(200, gin.H{"Items": items})
}

// renameGearHistory 只改展示名，识别正文保持不变，也不扣次数。
// 先查再改：MySQL 在「值没变」时 RowsAffected 也是 0，用影响行数判断会把同名提交误报成 404。
func renameGearHistory(c *gin.Context) {
	var in struct{ Name string }
	if c.ShouldBindJSON(&in) != nil {
		fail(c, 400, "请填写器材名称")
		return
	}
	name := strings.TrimSpace(in.Name)
	if n := len([]rune(name)); n < 1 || n > 40 {
		fail(c, 400, "名称请控制在 1 到 40 个字")
		return
	}
	id, e := strconv.ParseUint(c.Param("id"), 10, 32)
	if e != nil || id == 0 {
		fail(c, 404, "记录不存在")
		return
	}
	var row gearHistory
	if e := db.Where("id = ? AND user_id = ?", id, uid(c)).Take(&row).Error; e != nil {
		save(c, nil, e)
		return
	}
	if e := db.Model(&row).Update("name", name).Error; e != nil {
		save(c, nil, e)
		return
	}
	c.JSON(200, gin.H{"ID": row.ID, "Name": name})
}

// ---- 动作库匹配 ----
// 识别名和库里的器材名经常差几个修饰词（「坐姿推胸机」vs「推胸机」），
// 这里先去掉修饰和「机/器」后缀再比，避免为了几个别名去维护一张映射表。

var gearNameNoise = strings.NewReplacer(
	" ", "", "　", "", "（", "(", "）", ")", "·", "", "-", "", "_", "", "/", "",
)

var gearNameModifiers = []string{
	"坐姿", "上斜", "下斜", "平卧", "俯身", "直立", "单臂", "双臂",
	"可调", "多功能", "商用", "家用", "健身房", "专用", "新款",
}

func gearKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = gearNameNoise.Replace(s)
	for _, m := range gearNameModifiers {
		s = strings.ReplaceAll(s, m, "")
	}
	s = strings.TrimSuffix(s, "机")
	s = strings.TrimSuffix(s, "器")
	return s
}

// matchGearEquipment 按「完全一致 → 互相包含 → 去掉修饰后一致」三档匹配，
// 结果保持优先级，调用方按顺序取动作。
func matchGearEquipment(name string, list []string) []string {
	raw := strings.ToLower(strings.TrimSpace(name))
	key := gearKey(name)
	var exact, contains, fuzzy []string
	for _, eq := range list {
		e := strings.ToLower(strings.TrimSpace(eq))
		if e == "" {
			continue
		}
		switch {
		case e == raw:
			exact = append(exact, eq)
		case len([]rune(raw)) >= 2 && len([]rune(e)) >= 2 && (strings.Contains(raw, e) || strings.Contains(e, raw)):
			contains = append(contains, eq)
		case key != "" && gearKey(eq) == key:
			fuzzy = append(fuzzy, eq)
		}
	}
	return append(append(exact, contains...), fuzzy...)
}

func libraryGearExercises(name string) []gearExerciseBrief {
	out := []gearExerciseBrief{}
	var equipment []string
	if e := db.Model(&Exercise{}).Distinct().Pluck("equipment", &equipment).Error; e != nil {
		log.Printf("gear: 读器材列表失败 %v", e)
		return out
	}
	matches := matchGearEquipment(name, equipment)
	if len(matches) == 0 {
		return out
	}
	seen := map[uint]bool{}
	for _, eq := range matches {
		var rows []Exercise
		if e := db.Model(&Exercise{}).
			Select("id, name, muscle, sub_muscle, category, equipment, image_url").
			Where("equipment = ?", eq).Order("id").Find(&rows).Error; e != nil {
			log.Printf("gear: 读器材动作失败 %v", e)
			continue
		}
		for _, r := range rows {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			out = append(out, gearExerciseBrief{
				ID: r.ID, Name: r.Name, Muscle: r.Muscle, SubMuscle: r.SubMuscle,
				Category: r.Category, Equipment: r.Equipment, ImageURL: r.ImageURL,
				Source: "library",
			})
			if len(out) >= gearExerciseLimit {
				return out
			}
		}
	}
	return out
}

func gearExercisesFor(name string, model []gearModelExercise) []gearExerciseBrief {
	return mergeGearExercises(libraryGearExercises(name), model)
}

// mergeGearExercises 库内动作优先，模型建议只补空位，并压掉同名/近名重复。
func mergeGearExercises(lib []gearExerciseBrief, model []gearModelExercise) []gearExerciseBrief {
	out := append([]gearExerciseBrief{}, lib...)
	if len(out) > gearExerciseLimit {
		out = out[:gearExerciseLimit]
	}
	seen := make(map[string]bool, len(out))
	for _, e := range out {
		if k := gearKey(e.Name); k != "" {
			seen[k] = true
		}
	}
	for _, m := range model {
		if len(out) >= gearExerciseLimit {
			break
		}
		key := gearKey(m.Name)
		if key == "" {
			continue
		}
		dup := false
		for k := range seen {
			if k == key || strings.Contains(k, key) || strings.Contains(key, k) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		seen[key] = true
		out = append(out, gearExerciseBrief{
			Name: m.Name, Muscle: strings.Join(m.Muscles, "、"),
			Source: "model", Sets: m.Sets, Tip: m.Tip,
		})
	}
	return out
}

func normalizeModelExercises(in []gearModelExercise) []gearModelExercise {
	out := make([]gearModelExercise, 0, 4)
	for _, e := range in {
		e.Name = truncateText(strings.TrimSpace(e.Name), 40)
		if e.Name == "" {
			continue
		}
		e.Sets = truncateText(strings.TrimSpace(e.Sets), 30)
		e.Tip = truncateText(strings.TrimSpace(e.Tip), 40)
		e.Muscles = cleanList(e.Muscles, 3, 20)
		out = append(out, e)
		if len(out) == 4 {
			break
		}
	}
	return out
}

func exercisesOrEmpty(v []gearExerciseBrief) []gearExerciseBrief {
	if v == nil {
		return []gearExerciseBrief{}
	}
	return v
}

// saveGearHistory 每次识别成功都留一条（缓存命中也算），再顺手裁到 5 条。
// 历史写失败不影响本次识别结果，只是这次没法改名。
func saveGearHistory(userID uint, a gearAdvice) uint {
	payload, e := json.Marshal(a)
	if e != nil {
		return 0
	}
	row := gearHistory{UserID: userID, Name: a.Name, Payload: string(payload), CreatedAt: time.Now().UTC()}
	if e := db.Create(&row).Error; e != nil {
		log.Printf("gear: 写历史失败 %v", e)
		return 0
	}
	trimGearHistory(userID)
	return row.ID
}

func trimGearHistory(userID uint) {
	var ids []uint
	if e := db.Model(&gearHistory{}).Where("user_id = ?", userID).
		Order("id DESC").Offset(gearHistoryKeep).Limit(50).Pluck("id", &ids).Error; e != nil {
		log.Printf("gear: 清理历史失败 %v", e)
		return
	}
	if len(ids) == 0 {
		return
	}
	if e := db.Where("user_id = ? AND id IN ?", userID, ids).Delete(&gearHistory{}).Error; e != nil {
		log.Printf("gear: 清理历史失败 %v", e)
	}
}

// recognizeGear 接收 multipart 图片，调用豆包视觉模型，返回器材用法文案。
// 配额先扣、失败再退：并发下不会超发，识别失败也不白扣用户次数。
func recognizeGear(c *gin.Context) {
	key := strings.TrimSpace(os.Getenv("ARK_API_KEY"))
	if key == "" {
		fail(c, 503, "识别服务还没配置，请联系管理员")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, gearImageMax+(1<<20))
	f, e := c.FormFile("image")
	if e != nil || f.Size <= 0 {
		fail(c, 400, "请选择一张器材照片")
		return
	}
	if f.Size > gearImageMax {
		fail(c, 400, "图片太大了，请重拍一张")
		return
	}
	src, e := f.Open()
	if e != nil {
		fail(c, 400, "图片读取失败，请重试")
		return
	}
	defer src.Close()
	raw, e := io.ReadAll(io.LimitReader(src, gearImageMax+1))
	if e != nil || len(raw) == 0 {
		fail(c, 400, "图片读取失败，请重试")
		return
	}
	mime := http.DetectContentType(raw)
	if mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" {
		fail(c, 400, "图片格式不支持，请用 JPG 或 PNG")
		return
	}

	var u User
	if e := db.First(&u, uid(c)).Error; e != nil {
		save(c, nil, e)
		return
	}
	member := u.Expires.After(time.Now())
	day := gearDay()
	st, ok, e := takeGearQuota(u.ID, member, day)
	if e != nil {
		save(c, nil, e)
		return
	}
	if !ok {
		c.AbortWithStatusJSON(429, gin.H{"error": gearQuotaMessage(member), "Quota": st})
		return
	}

	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	if cached, hit := lookupGear(hash); hit {
		cached.Matched = gearExercisesFor(cached.Name, cached.Exercises)
		c.JSON(200, gearResponse(cached, st, true, saveGearHistory(u.ID, cached)))
		return
	}

	start := time.Now()
	advice, usage, e := callGearModel(c.Request.Context(), key, mime, raw)
	if e != nil {
		refundGearQuota(u.ID, member, day)
		log.Printf("gear: 识别失败 %v", e)
		fail(c, 502, "识别服务暂时不可用，请稍后再试")
		return
	}
	normalizeGearAdvice(&advice)
	if !advice.IsEquipment || advice.Name == "" {
		refundGearQuota(u.ID, member, day)
		fail(c, 422, "没认出健身器材，换个角度再拍一张")
		return
	}
	storeGear(hash, advice)
	advice.Matched = gearExercisesFor(advice.Name, advice.Exercises)
	historyID := saveGearHistory(u.ID, advice)
	log.Printf("gear: %s %dms in=%d out=%d", advice.Name, time.Since(start).Milliseconds(), usage.In, usage.Out)
	c.JSON(200, gearResponse(advice, st, false, historyID))
}

func gearResponse(a gearAdvice, q gearQuotaState, cached bool, historyID uint) gin.H {
	return gin.H{
		"Name":         a.Name,
		"Aliases":      a.Aliases,
		"Category":     a.Category,
		"Confidence":   a.Confidence,
		"Summary":      a.Summary,
		"Muscles":      a.Muscles,
		"Steps":        a.Steps,
		"Tips":         a.Tips,
		"Mistakes":     a.Mistakes,
		"Alternatives": a.Alternatives,
		"Exercises":    exercisesOrEmpty(a.Matched),
		"Cached":       cached,
		"HistoryID":    historyID,
		"Quota":        q,
	}
}

func gearQuotaMessage(member bool) string {
	if member {
		return fmt.Sprintf("今天的 %d 次已经用完了，明天再来", gearDailyLimit)
	}
	return fmt.Sprintf("3 次免费体验已经用完，开通会员每天可识别 %d 次", gearDailyLimit)
}

func gearState(userID uint, member bool) (gearQuotaState, error) {
	var row gearQuotaRow
	// 用 Find 不用 Take：没扣过次数的用户本来就没有行，这不是错误，
	// 用 Take 会让 GORM 每次打一条 "record not found" 日志。
	if e := db.Where("user_id = ?", userID).Limit(1).Find(&row).Error; e != nil {
		return gearQuotaState{}, e
	}
	if member {
		used := 0
		if !row.Day.IsZero() && row.Day.In(gearZone).Format("2006-01-02") == gearDay() {
			used = row.DayUsed
		}
		return gearQuotaState{Member: true, Limit: gearDailyLimit, MemberLimit: gearDailyLimit, Used: used, Remaining: max(gearDailyLimit-used, 0)}, nil
	}
	limit := gearTrialLimit + max(row.TrialBonus, 0)
	return gearQuotaState{Member: false, Limit: limit, MemberLimit: gearDailyLimit, Used: row.TrialUsed, Remaining: max(limit-row.TrialUsed, 0)}, nil
}

// takeGearQuota 用条件 UPDATE 扣次数：并发请求里只有一个能拿到最后 1 次，
// 不需要显式事务和行锁。
func takeGearQuota(userID uint, member bool, day string) (gearQuotaState, bool, error) {
	if e := db.Exec("INSERT IGNORE INTO gear_quotas (user_id) VALUES (?)", userID).Error; e != nil {
		return gearQuotaState{}, false, e
	}
	var res *gorm.DB
	if member {
		res = db.Exec(`UPDATE gear_quotas SET day_used = IF(day = ?, day_used + 1, 1), day = ?
			WHERE user_id = ? AND (day <> ? OR day_used < ?)`, day, day, userID, day, gearDailyLimit)
	} else {
		var row gearQuotaRow
		if e := db.Where("user_id = ?", userID).Limit(1).Find(&row).Error; e != nil {
			return gearQuotaState{}, false, e
		}
		limit := gearTrialLimit + max(row.TrialBonus, 0)
		res = db.Exec("UPDATE gear_quotas SET trial_used = trial_used + 1 WHERE user_id = ? AND trial_used < ?", userID, limit)
	}
	if res.Error != nil {
		return gearQuotaState{}, false, res.Error
	}
	st, e := gearState(userID, member)
	if e != nil {
		return gearQuotaState{}, false, e
	}
	return st, res.RowsAffected > 0, nil
}

func refundGearQuota(userID uint, member bool, day string) {
	var e error
	if member {
		e = db.Exec("UPDATE gear_quotas SET day_used = GREATEST(day_used - 1, 0) WHERE user_id = ? AND day = ?", userID, day).Error
	} else {
		e = db.Exec("UPDATE gear_quotas SET trial_used = GREATEST(trial_used - 1, 0) WHERE user_id = ?", userID).Error
	}
	if e != nil {
		log.Printf("gear: 退还次数失败 %v", e)
	}
}

func lookupGear(hash string) (gearAdvice, bool) {
	var rec gearRecognition
	e := db.Where("image_hash = ? AND created_at > ?", hash, time.Now().AddDate(0, 0, -gearCacheDays)).Limit(1).Find(&rec).Error
	if e != nil || rec.ID == 0 {
		return gearAdvice{}, false
	}
	var a gearAdvice
	if json.Unmarshal([]byte(rec.Payload), &a) != nil {
		return gearAdvice{}, false
	}
	db.Model(&gearRecognition{}).Where("id = ?", rec.ID).UpdateColumn("hits", gorm.Expr("hits + 1"))
	return a, true
}

func storeGear(hash string, a gearAdvice) {
	payload, e := json.Marshal(a)
	if e != nil {
		return
	}
	rec := gearRecognition{ImageHash: hash, Name: a.Name, Payload: string(payload), Model: gearModel(), Hits: 1}
	if e := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "image_hash"}},
		DoUpdates: clause.Assignments(map[string]any{"hits": gorm.Expr("hits + 1")}),
	}).Create(&rec).Error; e != nil {
		log.Printf("gear: 写缓存失败 %v", e)
	}
}

func callGearModel(ctx context.Context, key, mime string, raw []byte) (gearAdvice, gearUsage, error) {
	var out gearAdvice
	var usage gearUsage
	content := []any{
		map[string]any{"type": "image_url", "image_url": map[string]string{
			"url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw),
		}},
		map[string]any{"type": "text", "text": "识别这张照片里的健身器材，并按约定 JSON 返回使用说明。"},
	}
	body, e := json.Marshal(map[string]any{
		"model": gearModel(),
		"messages": []any{
			map[string]string{"role": "system", "content": gearPrompt},
			map[string]any{"role": "user", "content": content},
		},
		// 识别器材不需要深度思考，关掉能把响应从十几秒压到几秒
		"thinking":        map[string]string{"type": "disabled"},
		"response_format": map[string]string{"type": "json_object"},
		"temperature":     0.2,
		"max_tokens":      1600,
	})
	if e != nil {
		return out, usage, e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, gearBaseURL()+"/chat/completions", bytes.NewReader(body))
	if e != nil {
		return out, usage, e
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	res, e := gearHTTP.Do(req)
	if e != nil {
		return out, usage, e
	}
	defer res.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if res.StatusCode != http.StatusOK {
		return out, usage, fmt.Errorf("ark %d: %s", res.StatusCode, truncateText(string(reply), 300))
	}
	var env struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if e := json.Unmarshal(reply, &env); e != nil {
		return out, usage, fmt.Errorf("解析模型响应失败: %w", e)
	}
	if env.Error != nil {
		return out, usage, errors.New(env.Error.Message)
	}
	if len(env.Choices) == 0 {
		return out, usage, errors.New("模型没有返回内容")
	}
	text := cleanJSON(env.Choices[0].Message.Content)
	if e := json.Unmarshal([]byte(text), &out); e != nil {
		return out, usage, fmt.Errorf("解析识别结果失败: %w", e)
	}
	usage = gearUsage{In: env.Usage.PromptTokens, Out: env.Usage.CompletionTokens}
	return out, usage, nil
}

// cleanJSON 容忍模型偶尔套的 ```json 围栏或前后解释文字，只取最外层对象。
func cleanJSON(s string) string {
	s = strings.TrimSpace(s)
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

// normalizeGearAdvice 把模型输出收进可控范围：字段限长、数量封顶、
// 分类只认约定值，避免把脏数据写进缓存再反复下发给用户。
func normalizeGearAdvice(a *gearAdvice) {
	a.Name = truncateText(strings.TrimSpace(a.Name), 60)
	a.Summary = truncateText(strings.TrimSpace(a.Summary), 120)
	a.Category = strings.TrimSpace(a.Category)
	switch a.Category {
	case "固定器械", "自由重量", "有氧器械", "小工具", "其他":
	default:
		a.Category = "其他"
	}
	if a.Confidence < 0 {
		a.Confidence = 0
	}
	if a.Confidence > 1 {
		a.Confidence = 1
	}
	a.Aliases = cleanList(a.Aliases, 3, 30)
	a.Muscles = cleanList(a.Muscles, 6, 20)
	a.Steps = cleanList(a.Steps, 8, 60)
	a.Tips = cleanList(a.Tips, 5, 60)
	a.Mistakes = cleanList(a.Mistakes, 5, 60)
	a.Alternatives = cleanList(a.Alternatives, 3, 40)
	a.Exercises = normalizeModelExercises(a.Exercises)
	// 模型偶尔漏 summary，用目标肌群兜一句，别让卡片中间空一块
	if a.Summary == "" && len(a.Muscles) > 0 {
		a.Summary = truncateText("主要练"+strings.Join(a.Muscles, "、"), 120)
	}
}

func cleanList(in []string, maxItems, maxRunes int) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = truncateText(strings.TrimSpace(v), maxRunes)
		if v == "" {
			continue
		}
		out = append(out, v)
		if len(out) == maxItems {
			break
		}
	}
	return out
}

func truncateText(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes])
	}
	return s
}
