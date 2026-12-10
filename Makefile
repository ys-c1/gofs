.PHONY: test race vet verify-truncate test-truncate

test:
	go test -count=1 ./...

race:
	go test -race -count=1 ./...

vet:
	go vet ./...

# 8GB→1MB 截断六项硬性验收（回收率/耗时/内存/边界/读一致/并发计数），
# 打印中文闸门报告并写 artifacts/truncate-verify.json，全过退出码 0。
verify-truncate:
	go run ./cmd/truncverify

# 只跑截断模块的全部用例（含 8GB 验收闸门与 -race 之外的并发测试）。
test-truncate:
	go test -count=1 -v ./internal/truncate
