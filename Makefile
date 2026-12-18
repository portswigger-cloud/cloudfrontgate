.PHONY: lint test vendor clean update-fallback

export GO111MODULE=on

default: lint test

lint:
	golangci-lint run

test:
	go test -v -cover ./...

vendor:
	go mod vendor

clean:
	rm -rf ./vendor

update-fallback:
	./scripts/update-fallback.sh
