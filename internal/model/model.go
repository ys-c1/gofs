// Package model 放文件系统共用的类型与错误。
package model

import "errors"

var (
	ErrBadOption = errors.New("参数非法")
	ErrNotFound  = errors.New("不存在")
	ErrNoSpace   = errors.New("空间不足")
	ErrCorrupt   = errors.New("元数据损坏")
	ErrInUse     = errors.New("仍被引用")
	ErrExist     = errors.New("已存在")
)
