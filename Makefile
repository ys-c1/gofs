test:
	go test -count=1 ./...

race:
	go test -race -count=1 ./...

vet:
	go vet ./...

audit-test:
	go test -count=1 -v ./internal/audit/

audit-race:
	go test -race -count=1 ./internal/audit/

audit-bench:
	go test -bench=BenchmarkRecord -benchtime=300000x -run='^$$' ./internal/audit/

audit-verify:
	go test -race -count=1 ./internal/audit/
	go run ./cmd/auditcheck --json artifacts/audit-acceptance.json

audit-soak:
	go run ./cmd/auditcheck --ops=100000 --workers=16 --probe=5000 \
		--soak-ops=1560000 --soak-kind-bytes=4090 \
		--dir=$(HOME)/auditcheck-soak --cleanup --json artifacts/audit-soak.json

build:
	go build ./...
