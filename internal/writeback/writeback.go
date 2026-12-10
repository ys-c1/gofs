// Package writeback 管理脏页回写。
package writeback

// Page 是脏页。
type Page struct {
	ID    int
	Dirty bool
}

// Batch 从脏页里取一批回写，返回回写的页号。
func Batch(pages []Page, limit int) []int {
	if limit <= 0 {
		return nil
	}
	var out []int
	for _, p := range pages {
		if !p.Dirty {
			continue
		}
		out = append(out, p.ID)
		if len(out) == limit {
			break
		}
	}
	return out
}

// DirtyCount 返回脏页数。
func DirtyCount(pages []Page) int {
	n := 0
	for _, p := range pages {
		if p.Dirty {
			n++
		}
	}
	return n
}

// Clear 清理已回写页。
func Clear(pages []Page, ids []int) int {
	set := map[int]bool{}
	for _, id := range ids {
		set[id] = true
	}
	n := 0
	for i := range pages {
		if pages[i].Dirty && set[pages[i].ID] {
			pages[i].Dirty = false
			n++
		}
	}
	return n
}
