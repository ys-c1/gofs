// Package path 做路径规范化与符号链接解析。
package path

import (
	"strings"

	"gofs/internal/model"
)

// Normalize 合并多余分隔符与 . / ..
func Normalize(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", model.ErrBadOption
	}
	parts := strings.Split(p, "/")
	var out []string
	for _, s := range parts {
		switch s {
		case "", ".":
			continue
		case "..":
			if len(out) == 0 {
				return "", model.ErrBadOption
			}
			out = out[:len(out)-1]
		default:
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return "/", nil
	}
	return "/" + strings.Join(out, "/"), nil
}

// Resolve 解析符号链接，超出最大深度或成环报错。
func Resolve(p string, links map[string]string, maxDepth int) (string, error) {
	if maxDepth <= 0 {
		return "", model.ErrBadOption
	}
	cur, err := Normalize(p)
	if err != nil {
		return "", err
	}
	for i := 0; i < maxDepth; i++ {
		target, ok := links[cur]
		if !ok {
			return cur, nil
		}
		cur, err = Normalize(target)
		if err != nil {
			return "", err
		}
	}
	return "", model.ErrCorrupt
}
