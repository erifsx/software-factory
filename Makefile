.PHONY: verify

verify:
	test -z "$$(gofmt -l .)" && go vet ./... && go test ./...
