// Package scrubfault 注入坏块未迁移。
package scrubfault

// Block 是巡检块。
type Block struct {
	ID      int
	Bad     bool
	Migrated bool
}

// Pending 返回应迁移但未迁移的块数。
func Pending(bs []Block) int {
	n := 0
	for _, b := range bs {
		if b.Bad && !b.Migrated {
			n++
		}
	}
	return n
}

// Migrate 迁移指定块，返回成功数。
func Migrate(bs []Block, ids []int) int {
	want := map[int]bool{}
	for _, id := range ids {
		want[id] = true
	}
	n := 0
	for i := range bs {
		if bs[i].Bad && want[bs[i].ID] {
			bs[i].Migrated = true
			bs[i].Bad = false
			n++
		}
	}
	return n
}

// Coverage 返回迁移覆盖率。
func Coverage(bs []Block) float64 {
	total, done := 0, 0
	for _, b := range bs {
		if b.Bad || b.Migrated {
			total++
		}
		if b.Migrated {
			done++
		}
	}
	if total == 0 {
		return 1
	}
	return float64(done) / float64(total)
}
