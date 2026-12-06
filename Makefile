.PHONY: verify e2e

verify:
	test -z "$$(gofmt -l .)" && go vet ./... && go test ./...

e2e:
	go test -tags e2e ./test/e2e/...
