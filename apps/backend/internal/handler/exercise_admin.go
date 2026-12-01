package handler

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 动作资料的后台写操作：新增/编辑（含改名）、删除、删除前的影响面查询。
// 读接口在 catalog.go，这里只放会改动数据或引用关系的。

var dupExerciseName = errors.New("已有同名动作")

func parseExerciseID(c *gin.Context) (uint, bool) {
	id, e := strconv.ParseUint(c.Param("id"), 10, 32)
	if e != nil || id == 0 {
		fail(c, 400, "动作无效")
		return 0, false
	}
	return uint(id), true
}

func exerciseAdminRoutes(g *gin.RouterGroup) {
	g.POST("/exercises", saveExercise)
	g.GET("/exercises/:id/references", exerciseReferences)
	g.DELETE("/exercises/:id", deleteExercise)
	// 批量操作走 POST 子路径而不是 /exercises/batch：Gin 的树不允许
	// 同一个路径段既是静态值（batch）又是通配（:id），会直接 panic
	g.POST("/exercises/batch-references", batchExerciseReferences)
	g.POST("/exercises/batch-delete", batchDeleteExercises)
}

// 一次批量操作的上限。后台一页 20 条，200 足够跨页选，也能兜住误操作。
const maxBatchExercises = 200

// parseExerciseIDs 解析批量操作的 ID 列表：去重、挡掉 0 和脏值。
func parseExerciseIDs(c *gin.Context) ([]uint, bool) {
	var in struct{ IDs []uint }
	if c.ShouldBindJSON(&in) != nil || len(in.IDs) == 0 {
		fail(c, 400, "请先选择动作")
		return nil, false
	}
	if len(in.IDs) > maxBatchExercises {
		fail(c, 400, fmt.Sprintf("一次最多处理 %d 条", maxBatchExercises))
		return nil, false
	}
	out := make([]uint, 0, len(in.IDs))
	seen := make(map[uint]bool, len(in.IDs))
	for _, id := range in.IDs {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		fail(c, 400, "请先选择动作")
		return nil, false
	}
	return out, true
}

// batchExerciseReferences 给批量删除的确认弹窗用：一次算清这批动作各自的影响面，
// 前端据此提示「会解绑多少模板/计划」，而不是逐个动作发一次请求。
func batchExerciseReferences(c *gin.Context) {
	ids, ok := parseExerciseIDs(c)
	if !ok {
		return
	}
	var xs []Exercise
	if e := db.Select("id", "name").Where("id IN ?", ids).Find(&xs).Error; e != nil {
		save(c, nil, e)
		return
	}
	impact, e := batchExerciseImpact(db, ids)
	if e != nil {
		save(c, nil, e)
		return
	}
	type row struct {
		ID        uint
		Name      string
		Templates int // 引用它的模板数
		Published int // 其中已发布的
		Plans     int // 引用它的个人计划数
		Drafts    int // 引用它的模板草稿数
	}
	rows := make([]row, 0, len(xs))
	for _, x := range xs {
		i := impact[x.ID]
		published := 0
		for _, t := range i.Templates {
			if t.Published {
				published++
			}
		}
		rows = append(rows, row{ID: x.ID, Name: x.Name, Templates: len(i.Templates), Published: published, Plans: i.Plans, Drafts: i.Drafts})
	}
	c.JSON(200, rows)
}

// batchExerciseImpact 汇总一批动作各自的影响面：plans / drafts 各只读一遍，
// 避免按 id 循环时反复全表扫描。
func batchExerciseImpact(tx *gorm.DB, ids []uint) (map[uint]exerciseImpact, error) {
	out := make(map[uint]exerciseImpact, len(ids))
	for _, id := range ids {
		out[id] = exerciseImpact{Templates: []exerciseRefTemplate{}}
	}
	var plans []Plan
	if e := tx.Select("id", "owner", "name", "published", "days").Find(&plans).Error; e != nil {
		return out, e
	}
	var drafts []TemplateDraft
	if e := tx.Select("id", "days").Find(&drafts).Error; e != nil {
		return out, e
	}
	for _, id := range ids {
		i := out[id]
		for _, p := range plans {
			if !hasItemRef(p.Days, id) {
				continue
			}
			if p.Owner == 0 {
				i.Templates = append(i.Templates, exerciseRefTemplate{ID: p.ID, Name: p.Name, Published: p.Published})
			} else {
				i.Plans++
			}
		}
		for _, d := range drafts {
			if hasItemRef(d.Days, id) {
				i.Drafts++
			}
		}
		out[id] = i
	}
	return out, nil
}

// batchDeleteExercises 批量删除：语义和单删一致（引用项降级为自建动作），
// 全部放进一个事务，要么都删要么都不动；审计只写一条，免得刷屏。
func batchDeleteExercises(c *gin.Context) {
	if !c.GetBool("admin") {
		fail(c, 403, "需要管理员权限")
		return
	}
	ids, ok := parseExerciseIDs(c)
	if !ok {
		return
	}
	var xs []Exercise
	if e := db.Select("id", "name").Where("id IN ?", ids).Find(&xs).Error; e != nil {
		save(c, nil, e)
		return
	}
	if len(xs) == 0 {
		fail(c, 404, "动作不存在，可能已被删除")
		return
	}
	var total struct{ Templates, Plans, Drafts int }
	e := db.Transaction(func(tx *gorm.DB) error {
		for _, x := range xs {
			t, p, d, e := detachExerciseRefs(tx, x.ID)
			if e != nil {
				return e
			}
			total.Templates += t
			total.Plans += p
			total.Drafts += d
			if e := tx.Delete(&Exercise{}, x.ID).Error; e != nil {
				return e
			}
		}
		return tx.Create(&Audit{
			Actor:  c.GetString("actor"),
			Action: fmt.Sprintf("批量删除动作 %d 条：模板 %d、个人计划 %d、草稿 %d 转为自建动作（%s）", len(xs), total.Templates, total.Plans, total.Drafts, summarizeExerciseNames(xs)),
			Target: 0,
		}).Error
	})
	if e != nil {
		save(c, nil, e)
		return
	}
	c.JSON(200, gin.H{"deleted": len(xs), "templates": total.Templates, "plans": total.Plans, "drafts": total.Drafts})
}

// summarizeExerciseNames 给审计文案用：列前 10 个名字，再多就只报数量，
// 200 条全列进去没人看，也会把操作记录页撑爆。
func summarizeExerciseNames(xs []Exercise) string {
	const limit = 10
	names := make([]string, 0, limit)
	for i, x := range xs {
		if i == limit {
			return strings.Join(names, "、") + fmt.Sprintf(" 等 %d 条", len(xs))
		}
		names = append(names, x.Name)
	}
	return strings.Join(names, "、")
}

// saveExercise 同时处理新增和编辑。
// 改名不再拦截：引用侧靠 ExerciseID 定位，名称只是一次事务里的快照刷新。
func saveExercise(c *gin.Context) {
	var x Exercise
	if c.ShouldBindJSON(&x) != nil || strings.TrimSpace(x.Name) == "" || x.Guide == "" || x.Equipment == "" || x.Setup == "" {
		fail(c, 400, "请填写完整资料")
		return
	}
	x.Name = strings.TrimSpace(x.Name)
	if msg := taxonomy(x); msg != "" {
		fail(c, 400, msg)
		return
	}
	if !imagePath(x.ImageURL) {
		fail(c, 400, "示范图请填相对路径或 https 地址")
		return
	}
	var moved struct{ Templates, Plans, Drafts int }
	e := db.Transaction(func(tx *gorm.DB) error {
		if x.ID == 0 {
			var n int64
			if e := tx.Model(&Exercise{}).Where("name=?", x.Name).Count(&n).Error; e != nil {
				return e
			}
			if n > 0 {
				return dupExerciseName
			}
			return tx.Create(&x).Error
		}
		var old Exercise
		if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&old, x.ID).Error; e != nil {
			return e
		}
		if old.Name != x.Name {
			var n int64
			if e := tx.Model(&Exercise{}).Where("name=? AND id<>?", x.Name, x.ID).Count(&n).Error; e != nil {
				return e
			}
			if n > 0 {
				return dupExerciseName
			}
		}
		// Save 会写全部字段，空字符串也能清掉（ImageURL / AuxMuscles 允许留空）
		if e := tx.Save(&x).Error; e != nil {
			return e
		}
		if old.Name == x.Name {
			return nil
		}
		t, p, d, e := renameExerciseRefs(tx, x.ID, x.Name)
		if e != nil {
			return e
		}
		moved.Templates, moved.Plans, moved.Drafts = t, p, d
		return tx.Create(&Audit{
			Actor:  c.GetString("actor"),
			Action: fmt.Sprintf("动作改名「%s」→「%s」：同步模板 %d、个人计划 %d、模板草稿 %d", old.Name, x.Name, t, p, d),
			Target: x.ID,
		}).Error
	})
	if errors.Is(e, dupExerciseName) || (e != nil && strings.Contains(e.Error(), "Duplicate entry")) {
		fail(c, 409, "已有同名动作，请先合并或换一个名称")
		return
	}
	result(c, x, e)
}

// exerciseReferences 给删除弹窗用：只统计，不改数据。
func exerciseReferences(c *gin.Context) {
	id, ok := parseExerciseID(c)
	if !ok {
		return
	}
	var x Exercise
	if e := db.Select("id").First(&x, id).Error; e != nil {
		save(c, nil, e)
		return
	}
	out, e := collectExerciseImpact(db, id)
	result(c, out, e)
}

// deleteExercise 删除动作：引用项降级成自建动作（ID 置 0、名称保留），
// 计划/模板照常能练，只是失去教学详情；训练记录本来就不级联。
// 需要管理员：这一步影响面比改一个字段大。
func deleteExercise(c *gin.Context) {
	if !c.GetBool("admin") {
		fail(c, 403, "需要管理员权限")
		return
	}
	id, ok := parseExerciseID(c)
	if !ok {
		return
	}
	var x Exercise
	if e := db.First(&x, id).Error; e != nil {
		save(c, nil, e)
		return
	}
	var out struct{ Templates, Plans, Drafts int }
	e := db.Transaction(func(tx *gorm.DB) error {
		t, p, d, e := detachExerciseRefs(tx, x.ID)
		if e != nil {
			return e
		}
		out.Templates, out.Plans, out.Drafts = t, p, d
		if e := tx.Delete(&Exercise{}, x.ID).Error; e != nil {
			return e
		}
		return tx.Create(&Audit{
			Actor:  c.GetString("actor"),
			Action: fmt.Sprintf("删除动作「%s」：模板 %d、个人计划 %d、草稿 %d 转为自建动作", x.Name, t, p, d),
			Target: x.ID,
		}).Error
	})
	result(c, out, e)
}
