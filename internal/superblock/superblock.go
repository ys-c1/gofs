// Package superblock 校验超级块与挂载参数。
package superblock

import "gofs/internal/model"

// Block 是超级块内容。
type Block struct {
	Magic      uint32
	BlockSize  int
	Total      int64
	Free       int64
	Version    int
}

// Check 校验超级块。
func Check(sb Block, magic uint32) error {
	if sb.Magic != magic {
		return model.ErrCorrupt
	}
	if sb.BlockSize <= 0 || sb.Total <= 0 {
		return model.ErrCorrupt
	}
	if sb.Free < 0 || sb.Free > sb.Total {
		return model.ErrCorrupt
	}
	return nil
}

// UsedRatio 返回已用比例。
func UsedRatio(sb Block) float64 {
	if sb.Total <= 0 {
		return 0
	}
	return float64(sb.Total-sb.Free) / float64(sb.Total)
}
