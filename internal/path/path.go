// Package path 做路径规范化与符号链接解析。
//
// 设计目标：
//   - Normalize 单遍扫描、线性时间，不设固定长度上限，超长路径行为一致；
//   - Resolve 用规范化后的已访问集合做环检测，成环在 O(环长) 内返回
//     model.ErrCorrupt，与调用方传入的 maxDepth 大小无关，不会空转卡死；
//   - 包内没有任何可变全局状态，所有工作内存都是单次调用内的临时对象，
//     因此并发调用安全、长期运行内存不增长、延迟不随调用次数退化。
package path

import (
	"gofs/internal/model"
)

// Normalize 合并多余分隔符与 . / ..。
//
// 只接受绝对路径；相对路径或 .. 越过根目录时返回 model.ErrBadOption
// （返回的是哨兵错误本身，调用方可以用 == 直接比较）。
// 路径长度没有人为上限：任意长度都按同一套规则处理，绝不截断。
func Normalize(p string) (string, error) {
	if len(p) == 0 || p[0] != '/' {
		return "", model.ErrBadOption
	}

	// 快速路径：已经是规范形式时原样返回，零分配。
	if isCanonical(p) {
		return p, nil
	}

	// 单遍原地风格构建：b 保存输出，starts 记录每个已保留段的前导 '/'
	// 在 b 中的下标。扫描过程中遇到 ".." 直接回退写指针与段栈。
	b := make([]byte, 0, len(p))
	starts := make([]int, 0, countSegmentsHint(p))

	i := 1
	n := len(p)
	for i <= n {
		j := i
		for j < n && p[j] != '/' {
			j++
		}
		seg := p[i:j]

		switch {
		case len(seg) == 0 || seg == ".":
			// 空段（连续斜杠或末尾斜杠）与当前目录，丢弃。
		case seg == "..":
			if len(starts) == 0 {
				// 已经在根目录，".." 越界。
				return "", model.ErrBadOption
			}
			slashPos := starts[len(starts)-1]
			starts = starts[:len(starts)-1]
			// 截断到该段前导 '/' 之前；slashPos==0 时连根斜杠一起去掉，
			// 下一段写入时会重新补根斜杠。
			b = b[:slashPos]
		default:
			if len(b) == 0 {
				b = append(b, '/')
			}
			if len(starts) == 0 {
				// 第一段：根斜杠就是 b[0]，记录它的位置 0。
				starts = append(starts, 0)
			} else {
				starts = append(starts, len(b))
				b = append(b, '/')
			}
			b = append(b, seg...)
		}

		i = j + 1
	}

	if len(b) == 0 {
		return "/", nil
	}
	return string(b), nil
}

// isCanonical 报告 p 是否已经是 Normalize 的规范结果（此时可直接返回 p）。
// 调用前已确认 p 以 '/' 开头。
func isCanonical(p string) bool {
	if p == "/" {
		return true
	}
	n := len(p)
	if p[n-1] == '/' {
		return false // 末尾斜杠会产生空段
	}
	// 逐段检查：规范路径的每个段都必须是非空、非 "."、非 ".." 的普通名字。
	for i := 1; i < n; {
		j := i
		for j < n && p[j] != '/' {
			j++
		}
		seg := p[i:j]
		if len(seg) == 0 || seg == "." || seg == ".." {
			return false
		}
		i = j + 1
	}
	return true
}

// countSegmentsHint 给出段数的上界提示，用于预分配段栈，避免长路径反复扩容。
// 每个段至少对应一个字节，按斜杠数 +1 估算即可。
func countSegmentsHint(p string) int {
	hint := 1
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			hint++
		}
	}
	return hint
}

// Resolve 解析符号链接，超出最大深度或成环时报 model.ErrCorrupt。
//
// links 是“规范绝对路径 -> 链接目标”的只读映射；目标同样必须是绝对路径
// （与 Normalize 的约定一致）。maxDepth 是最多允许跟随的链接跳数
// （沿用历史语义：需要再多一次迭代确认终点不是链接）。
//
// 环检测基于规范化后的已访问节点集合：无论 maxDepth 多大，一个环都会在
// 绕环一周后立即返回错误，不会按 maxDepth 空转。函数不修改 links，
// 也不依赖任何全局状态，多个 goroutine 可并发调用。
func Resolve(p string, links map[string]string, maxDepth int) (string, error) {
	if maxDepth <= 0 {
		return "", model.ErrBadOption
	}
	cur, err := Normalize(p)
	if err != nil {
		return "", err
	}

	// visited 延迟到第一次真正跟随链接时才分配：纯普通路径（入口就不是链接）
	// 不产生额外堆分配。
	var visited map[string]struct{}

	for hop := 0; hop < maxDepth; hop++ {
		target, ok := links[cur]
		if !ok {
			return cur, nil
		}
		next, err := Normalize(target)
		if err != nil {
			return "", err
		}

		if visited == nil {
			visited = make(map[string]struct{}, 4)
			visited[cur] = struct{}{}
		}
		if _, cyclic := visited[next]; cyclic {
			return "", model.ErrCorrupt
		}
		visited[next] = struct{}{}
		cur = next
	}
	return "", model.ErrCorrupt
}
