// Package acl 做权限检查与多层继承合并。
//
// 继承语义：标记 Inherit 的规则对其全部后代目录生效，而不只是直接子节点；
// 节点自身的直接规则无论是否标记继承都生效。合并按位或，通配 UID -1 对所有用户生效。
package acl

import (
	"strings"
	"sync"

	"gofs/internal/model"
)

// 权限位。
const (
	PermRead  = 4
	PermWrite = 2
	PermExec  = 1
)

// Rule 是一条权限规则。
type Rule struct {
	Path    string
	UID     int
	Perm    int // 4 读 2 写 1 执行
	Inherit bool
}

// Check 判断用户在路径上是否具备权限，沿整条继承链合并祖先规则。
func Check(rules []Rule, path string, uid, want int) bool {
	return Effective(rules, path, uid)&want == want
}

// Effective 返回 path 自身规则与全部祖先继承规则合并后的权限。
// 根目录 "/" 是所有绝对路径的祖先；祖先只按目录边界匹配，"/a" 不会作用于 "/ab"。
func Effective(rules []Rule, path string, uid int) int {
	perm := 0
	for _, r := range rules {
		if r.UID != uid && r.UID != -1 {
			continue
		}
		if r.Path == path {
			perm |= r.Perm // 直接规则
			continue
		}
		if r.Inherit && isAncestor(r.Path, path) {
			perm |= r.Perm // 祖先继承规则
		}
	}
	return perm
}

// isAncestor 判断 ancestor 是否为 path 的祖先目录（不含自身）。
func isAncestor(ancestor, path string) bool {
	if ancestor == "" || path == "" || ancestor == path {
		return false
	}
	if ancestor == "/" {
		return strings.HasPrefix(path, "/")
	}
	return strings.HasPrefix(path, ancestor+"/")
}

// grant 是某节点上针对一个 UID 的合并授权。
type grant struct {
	perm    int
	inherit bool
}

// node 是目录树中的一个节点，保存按 UID 索引的授权。
type node struct {
	rules map[int]*grant
}

// Manager 是并发安全的权限管理器，按目录树组织规则，检查沿祖先链合并，
// 检查复杂度只与路径深度有关，与规则总数无关。
type Manager struct {
	mu    sync.RWMutex
	nodes map[string]*node
}

// NewManager 建管理器，预置根目录。
func NewManager() *Manager {
	return &Manager{nodes: map[string]*node{
		"/": {rules: map[int]*grant{}},
	}}
}

// Create 在 parent 下新建名为 name 的节点，返回完整路径。
// 父目录不存在、名字非法或同名节点已存在时返回错误。
func (m *Manager) Create(parent, name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return "", model.ErrBadOption
	}
	if parent == "" || !strings.HasPrefix(parent, "/") {
		return "", model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.nodes[parent]; !ok {
		return "", model.ErrNotFound
	}
	path := joinPath(parent, name)
	if _, exists := m.nodes[path]; exists {
		return "", model.ErrInUse
	}
	m.nodes[path] = &node{rules: map[int]*grant{}}
	return path, nil
}

// Grant 在已存在的节点上授权。uid 为 -1 表示对所有用户生效；
// 同一节点同一 UID 的多次授权按位或合并，inherit 只要给过一次就保留。
func (m *Manager) Grant(path string, uid, perm int, inherit bool) error {
	if uid < -1 || perm < 0 || perm > PermRead|PermWrite|PermExec {
		return model.ErrBadOption
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[path]
	if !ok {
		return model.ErrNotFound
	}
	g := n.rules[uid]
	if g == nil {
		g = &grant{}
		n.rules[uid] = g
	}
	g.perm |= perm
	g.inherit = g.inherit || inherit
	return nil
}

// Check 判断用户在路径上是否具备 want 权限，路径不存在返回错误。
func (m *Manager) Check(path string, uid, want int) (bool, error) {
	perm, err := m.Effective(path, uid)
	if err != nil {
		return false, err
	}
	return perm&want == want, nil
}

// Effective 返回 path 自身与全部祖先（含根目录）合并后的有效权限，
// 祖先授权仅在标记继承时生效，直接授权始终生效。
func (m *Manager) Effective(path string, uid int) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.nodes[path]; !ok {
		return 0, model.ErrNotFound
	}
	perm := 0
	for cur := path; ; cur = parentOf(cur) {
		direct := cur == path
		if n := m.nodes[cur]; n != nil {
			if g, ok := n.rules[uid]; ok && (direct || g.inherit) {
				perm |= g.perm
			}
			if uid != -1 {
				if g, ok := n.rules[-1]; ok && (direct || g.inherit) {
					perm |= g.perm
				}
			}
		}
		if cur == "/" {
			break
		}
	}
	return perm, nil
}

// Exist 报告路径是否已注册。
func (m *Manager) Exist(path string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.nodes[path]
	return ok
}

// Rules 返回当前全部规则的快照，顺序不保证。
func (m *Manager) Rules() []Rule {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Rule, 0, len(m.nodes))
	for path, n := range m.nodes {
		for uid, g := range n.rules {
			out = append(out, Rule{Path: path, UID: uid, Perm: g.perm, Inherit: g.inherit})
		}
	}
	return out
}

// joinPath 拼目录与节点名，parent 保证以 "/" 开头。
func joinPath(parent, name string) string {
	if parent == "/" {
		return "/" + name
	}
	return parent + "/" + name
}

// parentOf 返回父目录路径，根目录的父目录仍是自身。
func parentOf(p string) string {
	if p == "/" || p == "" {
		return "/"
	}
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return "/"
	}
	return p[:i]
}
