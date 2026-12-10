// Package superfault 注入超级块损坏并分类错误。
package superfault

// Kind 是损坏类型。
type Kind int

const (
	OK Kind = iota
	BadMagic
	BadVersion
	BadRange
)

// Block 是超级块。
type Block struct {
	Magic   uint32
	Version int
	Total   int64
	Free    int64
}

// Classify 返回损坏类型。
func Classify(b Block, magic uint32, maxVersion int) Kind {
	if b.Magic != magic {
		return BadMagic
	}
	if b.Version <= 0 || (maxVersion > 0 && b.Version > maxVersion) {
		return BadVersion
	}
	if b.Free < 0 || b.Free > b.Total || b.Total <= 0 {
		return BadRange
	}
	return OK
}

// Name 返回类型的可读名。
func Name(k Kind) string {
	switch k {
	case BadMagic:
		return "magic"
	case BadVersion:
		return "version"
	case BadRange:
		return "range"
	}
	return "ok"
}
