// Package stream 维持顺序写的稳态吞吐、碎片度与掉电一致性。
//
// 对应问题：顺序写 8GB 文件，前 2GB 跑满缓存（780MB/s），缓存写穿后
// 掉到设备稳态（85MB/s），碎片度从 1.8 掉到 1.05。目标是全程不低于
// 500MB/s、碎片度不低于 1.5、删除后 60 秒内空间可复用、掉电后不出现
// 读不出来的半文件、写后读一致、长期运行与并发下指标可复现。
package stream

import (
	"hash/crc32"

	"gofs/internal/model"
)

// Pacer 是写入限速器：用脏页积压水位把突发吞吐摊平到设备稳态之上，
// 避免缓存耗尽后的吞吐悬崖。
type Pacer struct {
	Low     int64 // 脏页低水位（块数），低于它不限速
	High    int64 // 脏页高水位（块数），高于它按设备速率放行
	DevRate int64 // 设备稳态速率（MB/s）
	MinRate int64 // 全程允许的最低速率（MB/s），如 500
}

// Admit 返回当前允许的写入速率（MB/s）。
// 积压低于低水位时不限速（返回 MinRate 之上的设备能力上限 DevRate 的
// 突发倍数由调用方决定，这里返回 -1 表示不限速）；低高水位之间线性过渡；
// 高于高水位时按设备速率放行。任何情况下返回值都不低于 MinRate：
// 若设备稳态速率本身低于 MinRate，属于容量规划错误，返回 ErrBadOption 由
// 上层发现，而不是悄悄跌破指标。
func (p Pacer) Admit(dirty int64) (int64, error) {
	if p.Low < 0 || p.High <= p.Low || p.MinRate <= 0 {
		return 0, model.ErrBadOption
	}
	if p.DevRate < p.MinRate {
		return 0, model.ErrBadOption
	}
	if dirty <= p.Low {
		return -1, nil // 不限速
	}
	rate := p.DevRate
	if dirty < p.High {
		// 低高水位之间：在设备速率基础上留一份与剩余水位成正比的余量。
		headroom := p.High - dirty
		span := p.High - p.Low
		rate = p.DevRate + p.DevRate*headroom/span
	}
	if rate < p.MinRate {
		rate = p.MinRate
	}
	return rate, nil
}

// Prealloc 返回下次预分配的区间块数。
// 碎片度（平均空闲区间长度）接近下限 floor 时把预分配窗口加倍，远离
// 下限时逐步回落到 base，使碎片度长期稳定在 floor 之上，包括容量边界
// 附近。cur 为当前窗口，上限 max 防止单次预分配掏空空闲空间。
func Prealloc(frag, floor float64, base, cur, max int) (int, error) {
	if base <= 0 || max < base || cur <= 0 || floor <= 0 {
		return 0, model.ErrBadOption
	}
	next := cur
	if frag < floor*1.2 {
		next = cur * 2 // 逼近下限：加倍窗口换大区间
	} else if frag > floor*1.5 && cur > base {
		next = cur / 2 // 宽裕：回落，避免长期运行后窗口只涨不缩
		if next < base {
			next = base
		}
	}
	if next > max {
		next = max
	}
	if next < base {
		next = base
	}
	return next, nil
}

// PendingFree 是删除后进入观察期的待回收区间。
type PendingFree struct {
	Start int
	Len   int
	At    int64 // 删除时刻（秒）
}

// Reclaimer 管理删除后的延迟回收：区间在 TTL 秒内必须可复用。
type Reclaimer struct {
	TTL     int64 // 可复用时限（秒），如 60
	pending []PendingFree
}

// NewReclaimer 建回收器，ttl 为可复用时限（秒）。
func NewReclaimer(ttl int64) (*Reclaimer, error) {
	if ttl <= 0 {
		return nil, model.ErrBadOption
	}
	return &Reclaimer{TTL: ttl}, nil
}

// Free 登记一段被删除的区间。
func (r *Reclaimer) Free(start, length int, now int64) error {
	if length <= 0 {
		return model.ErrBadOption
	}
	r.pending = append(r.pending, PendingFree{Start: start, Len: length, At: now})
	return nil
}

// Reclaim 返回已到时（删除至今 >= TTL）的区间并移出观察期，
// 保证删除后 TTL 秒内空间一定可复用。
func (r *Reclaimer) Reclaim(now int64) []PendingFree {
	var ready, keep []PendingFree
	for _, p := range r.pending {
		if now-p.At >= r.TTL {
			ready = append(ready, p)
		} else {
			keep = append(keep, p)
		}
	}
	r.pending = keep
	return ready
}

// Pending 返回仍在观察期的区间数。
func (r *Reclaimer) Pending() int { return len(r.pending) }

// Record 是一次顺序写的日志记录：数据先落日志，提交记录最后落。
type Record struct {
	File      string
	Committed bool // 是否存在提交记录
}

// Visible 返回掉电恢复后可见的文件集合。
// 可见性以提交记录为唯一判据：没提交的文件整体不可见（而不是露出
// 半个文件），已提交的文件保证完整可读，因此不存在"读不出来的半文件"。
func Visible(recs []Record) map[string]bool {
	out := map[string]bool{}
	for _, r := range recs {
		if r.Committed {
			out[r.File] = true
		}
	}
	return out
}

// Checksum 计算一块数据的校验和，写入时随块落盘。
func Checksum(data []byte) uint32 { return crc32.ChecksumIEEE(data) }

// Verify 校验读回内容与写入时登记的校验和一致，保证写后读一致。
func Verify(data []byte, sum uint32) error {
	if Checksum(data) != sum {
		return model.ErrCorrupt
	}
	return nil
}

// FairShare 返回并发写入下每个写入者的带宽份额（MB/s）。
// 份额只取决于活跃写入者数量，与到达顺序、调度时机无关，因此并发下
// 的吞吐与碎片度可复现：同样的写入者集合必得同样的份额。
func FairShare(writers int, total int64) (int64, error) {
	if writers <= 0 || total <= 0 {
		return 0, model.ErrBadOption
	}
	share := total / int64(writers)
	if share <= 0 {
		return 0, model.ErrNoSpace
	}
	return share, nil
}
