// Package scrub 做后台巡检与坏块登记。
package scrub

import "gofs/internal/model"

// Block 是巡检块。
type Block struct {
	ID   int
	Bad  bool
}

// Scan 返回坏块编号。
func Scan(blocks []Block) []int {
	var out []int
	for _, b := range blocks {
		if b.Bad {
			out = append(out, b.ID)
		}
	}
	return out
}

// Migrate 把坏块数据迁到新块，返回迁移数。
func Migrate(blocks []Block, from, to int) (int, error) {
	if from == to {
		return 0, model.ErrBadOption
	}
	n := 0
	for i := range blocks {
		if blocks[i].ID == from && blocks[i].Bad {
			blocks[i].ID = to
			blocks[i].Bad = false
			n++
		}
	}
	return n, nil
}

// BadRatio 返回坏块比例。
func BadRatio(blocks []Block) float64 {
	if len(blocks) == 0 {
		return 0
	}
	return float64(len(Scan(blocks))) / float64(len(blocks))
}
