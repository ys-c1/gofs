package defrag

import "errors"

// 整理模块自身的哨兵错误；参数类错误复用 internal/model。
var (
	// ErrOutOfRange 数据面访问越界。
	ErrOutOfRange = errors.New("defrag: 访问超出数据面范围")
	// ErrShortIO 实际读写字节数与请求不符。
	ErrShortIO = errors.New("defrag: 短 I/O")
	// ErrChecksumMismatch 搬迁后校验和不一致。
	ErrChecksumMismatch = errors.New("defrag: 搬迁内容校验不一致")
	// ErrBudgetExceeded 搬迁字节预算被触发。
	ErrBudgetExceeded = errors.New("defrag: 超过搬迁字节预算")
	// ErrNoBenefit 没有能降低碎片度的可选搬迁。
	ErrNoBenefit = errors.New("defrag: 无有效整理收益")
	// ErrAlreadyRunning 已有整理在运行（单飞内部使用，调用方通常应加入同一次运行）。
	ErrAlreadyRunning = errors.New("defrag: 整理已在运行")
	// ErrNoDataPlane 引擎未配置字节数据面却执行了读。
	ErrNoDataPlane = errors.New("defrag: 未配置数据面")
)
