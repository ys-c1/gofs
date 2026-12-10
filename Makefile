.PHONY: test race build verify bench e2e repro

test:
	go test ./...

race:
	go test -race ./...

build:
	go build -o bin/dualwrite ./cmd/dualwrite

# 完整验收：事故复现 + 对照 + 真实子进程 SIGKILL + 长稳 soak + 性能闸门，
# 结果写入 artifacts/dualwrite-migration/results.json
verify: build
	./bin/dualwrite verify

# 仅跑单实例 vs 双写吞吐与读 p99 基准，写 artifacts/dualwrite-migration/bench.json
bench: build
	./bin/dualwrite bench

# 仅跑真实子进程 SIGKILL 的 E2E 测试
e2e:
	go test ./internal/dual -run TestVerifySubprocessE2E -v -count=1

# 快速事故复现（无性能段）
repro: build
	./bin/dualwrite verify --quick --skip-perf
