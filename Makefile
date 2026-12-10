test:
	go test ./...

race:
	go test -race ./...

# 预留空间模块的专项门禁测试（并发/1% 边界 soak/8ms 延迟/读回一致）
reserve-test:
	go test -race -count=1 ./internal/reserve/

# 重放“5% 余量吃光预留 → 300 次紧急写入失败 → 监控失真”事故并输出 JSON 门禁报告
reserve-check:
	go run ./cmd/reservecheck

reserve-bench:
	go test -bench=. -run='^$$' -benchtime=300ms ./internal/reserve/
