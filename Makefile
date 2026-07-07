# minidock — developer convenience targets.
# (On Windows without make, run the `go` commands directly.)
#
# minidock builds TWO binaries:
#   minidock   the CLI client
#   minidockd  the daemon (engine)

.PHONY: build build-linux run-daemon test vet fmt clean tidy

# Build both binaries for the current OS into ./bin
build:
	go build -o bin/minidock ./cmd/minidock
	go build -o bin/minidockd ./cmd/minidockd

# Cross-compile both for Linux from any OS (handy on Windows -> copy into WSL2).
build-linux:
	GOOS=linux GOARCH=amd64 go build -o bin/minidock-linux ./cmd/minidock
	GOOS=linux GOARCH=amd64 go build -o bin/minidockd-linux ./cmd/minidockd

# Start the daemon (needs root on Linux for namespaces/cgroups).
run-daemon: build
	sudo ./bin/minidockd

test:
	go test ./...

vet:
	go vet ./...

fmt:
	go fmt ./...

tidy:
	go mod tidy

clean:
	rm -rf bin
