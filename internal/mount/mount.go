// Package mount 管理挂载参数与只读切换。
package mount

import "gofs/internal/model"

// Options 是挂载选项。
type Options struct {
	ReadOnly bool
	Sync     bool
	UID      int
}

// State 是挂载状态。
type State struct {
	mounted bool
	opts    Options
	pending int
}

// Mount 挂载，已挂载返回错误。
func (s *State) Mount(o Options) error {
	if s.mounted {
		return model.ErrBadOption
	}
	if o.UID < 0 {
		return model.ErrBadOption
	}
	s.mounted = true
	s.opts = o
	return nil
}

// Remount 变更选项，只允许在无未完成写时切换只读。
func (s *State) Remount(o Options) error {
	if !s.mounted {
		return model.ErrNotFound
	}
	if o.ReadOnly && !s.opts.ReadOnly && s.pending > 0 {
		return model.ErrInUse
	}
	s.opts = o
	return nil
}

// TrackWrite 记录未完成写。
func (s *State) TrackWrite(n int) {
	if n > 0 {
		s.pending += n
	}
}

// DoneWrite 减少未完成写。
func (s *State) DoneWrite(n int) {
	s.pending -= n
	if s.pending < 0 {
		s.pending = 0
	}
}

// Options 返回当前选项。
func (s *State) Options() Options { return s.opts }

// Mounted 报告是否已挂载。
func (s *State) Mounted() bool { return s.mounted }
