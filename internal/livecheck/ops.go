// Package livecheck 提供把业务写入落成元数据事务的高层操作。
//
// 这些操作模拟业务写入：创建、链接、改名、删除都只做元数据变更，每次操作是
// 一个事务，因此检查器在任何时刻看到的都是某个完整提交之后的状态。
package livecheck

import "gofs/internal/model"

// CreateFile 新建一个文件：分配 inode（Refs=1）并建目录项。
func (s *Store) CreateFile(id int, path string) error {
	if id < 0 || path == "" {
		return model.ErrBadOption
	}
	t := s.Begin()
	if err := t.SetInode(id, 1, true); err != nil {
		t.Abort()
		return err
	}
	if err := t.PutEntry(path, id); err != nil {
		t.Abort()
		return err
	}
	return t.Commit()
}

// Link 增加硬链接：inode 引用计数置为 refs，并在新路径建目录项。
func (s *Store) Link(path string, ino, refs int) error {
	if path == "" || ino < 0 || refs < 0 {
		return model.ErrBadOption
	}
	t := s.Begin()
	if err := t.SetInode(ino, refs, true); err != nil {
		t.Abort()
		return err
	}
	if err := t.PutEntry(path, ino); err != nil {
		t.Abort()
		return err
	}
	return t.Commit()
}

// Rename 把目录项 from 挪到 to：inode 记录不变，两个目录项同一事务提交。
func (s *Store) Rename(from, to string) error {
	if from == "" || to == "" || from == to {
		return model.ErrBadOption
	}
	ino, ok := s.getEntry(from)
	if !ok {
		return model.ErrNotFound
	}
	t := s.Begin()
	if err := t.DeleteEntry(from); err != nil {
		t.Abort()
		return err
	}
	if err := t.PutEntry(to, ino); err != nil {
		t.Abort()
		return err
	}
	return t.Commit()
}

// Unlink 删除目录项并把 inode 引用计数置为 refs；refs 为 0 时一并释放。
func (s *Store) Unlink(path string, refs int) error {
	if refs < 0 {
		return model.ErrBadOption
	}
	rec, ok := s.getEntryRec(path)
	if !ok {
		return model.ErrNotFound
	}
	t := s.Begin()
	if err := t.DeleteEntry(path); err != nil {
		t.Abort()
		return err
	}
	if err := t.SetInode(rec.Inode, refs, refs > 0); err != nil {
		t.Abort()
		return err
	}
	return t.Commit()
}

// InjectLeak 把 inode 的存储引用计数抬高，制造“引用泄漏”故障。
func (s *Store) InjectLeak(id int) error {
	rec, ok := s.getInode(id)
	if !ok || !rec.InUse {
		return model.ErrNotFound
	}
	return s.SetInode(id, rec.Refs+1, true)
}

// InjectLostRef 把 inode 的存储引用计数压低，制造“引用丢失”故障。
func (s *Store) InjectLostRef(id int) error {
	rec, ok := s.getInode(id)
	if !ok || !rec.InUse || rec.Refs == 0 {
		return model.ErrNotFound
	}
	return s.SetInode(id, rec.Refs-1, true)
}

// InjectDangling 建一个指向不存在 inode 的目录项，制造“悬空项”故障。
func (s *Store) InjectDangling(path string, ino int) error {
	if _, ok := s.getInode(ino); ok {
		return model.ErrInUse
	}
	return s.PutEntry(path, ino)
}

// InjectOrphan 把 inode 设置为在用，并移除它现有的目录项（若有），
// 制造“在用但没有任何目录项引用”的故障。
func (s *Store) InjectOrphan(id int) error {
	if _, ok := s.getInode(id); ok {
		// 已存在：先清掉全部指向它的目录项。
		var paths []string
		s.scanEntries(func(rec entryRec) {
			if rec.Inode == id {
				paths = append(paths, rec.Path)
			}
		})
		for _, p := range paths {
			_ = s.DeleteEntry(p)
		}
		return nil
	}
	return s.SetInode(id, 1, true)
}
