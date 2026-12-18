.PHONY: lint test test-update-fallback vendor clean update-fallback

export GO111MODULE=on

default: lint test test-update-fallback

lint:
	golangci-lint run

test:
	go test -v -cover ./...

# Offline regression checks for the snapshot generator; needs jq and curl.
test-update-fallback:
	./scripts/test-update-fallback.sh

vendor:
	go mod vendor

clean:
	rm -rf ./vendor

update-fallback:
	./scripts/update-fallback.sh
