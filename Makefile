.PHONY: test race vet verify-sparse test-sparse

test:
	go test -count=1 ./...

race:
	go test -race -count=1 ./...

vet:
	go vet ./...

# 空洞文件空间统计六项硬性验收（占用真实/删除 5s 回收/统计≤10ms/读一致/
# 0.95 边界长稳/并发删除计数），打印中文闸门报告并写 artifacts/sparse-verify.json，
# 全过退出码 0。
verify-sparse:
	go run ./cmd/sparsecheck

# 只跑空洞统计与位图区间模块的用例（含验收闸门与并发测试）。
test-sparse:
	go test -count=1 -v ./internal/sparse ./internal/bitmap
