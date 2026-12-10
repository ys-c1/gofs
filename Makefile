test:
	go test ./...

race:
	go test -race ./...

rename-test:
	go test -count=1 -v ./internal/rename/...

rename-race:
	go test -race -count=1 ./internal/rename/...

rename-check:
	go run ./cmd/renamecheck -out reports/rename/accept.json

vet:
	go vet ./...

fmt:
	gofmt -w internal cmd
