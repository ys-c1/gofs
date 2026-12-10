test:
	go test -count=1 ./...

race:
	go test -race -count=1 ./...

vet:
	go vet ./...

build:
	go build ./...

defrag-test:
	go test -count=1 -v ./internal/defrag/

defrag-race:
	go test -race -count=1 ./internal/defrag/

defrag-bench:
	go test -bench=BenchmarkStory -benchtime=200x -run='^$$' ./internal/defrag/

defrag-check:
	go run ./cmd/defragcheck accept --json reports/defrag/accept.json

defrag-verify:
	bash scripts/verify_defrag.sh

.PHONY: test race vet build defrag-test defrag-race defrag-bench defrag-check defrag-verify
