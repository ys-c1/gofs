// Package model 放文件系统共用的类型与错误。
package model

import "errors"

var (
	ErrBadOption = errors.New("参数非法")
	ErrNotFound  = errors.New("不存在")
	ErrNoSpace   = errors.New("空间不足")
	ErrCorrupt   = errors.New("元数据损坏")
	ErrInUse     = errors.New("仍被引用")
	// ErrReadOnly 表示文件系统确实处于只读状态，与“因为还有未完成写而
	// 拒绝切换”的 ErrInUse 区分开，调用方可据此决定重试还是报只读。
	ErrReadOnly = errors.New("只读挂载")
)
