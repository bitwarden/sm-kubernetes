FROM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace

COPY go.mod go.mod
COPY go.sum go.sum

RUN go mod download

# Copy the go source
COPY cmd/main.go cmd/main.go
COPY api/ api/
COPY internal/controller/ internal/controller/
COPY Makefile Makefile

RUN apt update && apt install unzip musl-tools binutils -y

# Strip LLVM LTO bitcode from prebuilt Bitwarden SDK static lib (workaround for newer Go toolchains)
RUN modcache=$(go env GOMODCACHE); \
	find "$modcache/github.com/bitwarden/sdk-go" -type f -name 'libbitwarden_c.a' 2>/dev/null | while read -r lib; do \
		chmod u+w "$(dirname "$lib")" "$lib" 2>/dev/null || true; \
		objcopy -w \
			--remove-section='.llvmbc' \
			--remove-section='.llvmcmd' \
			--remove-section='.llvm.lto*' \
			--remove-section='.gnu.lto_*' \
			--remove-section='.gnu.debuglto_*' \
			"$lib" 2>/dev/null || true; \
	done

RUN mkdir state

RUN CC=musl-gcc CGO_ENABLED=1 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -ldflags '-linkmode external -extldflags "-static -Wl,-unresolved-symbols=ignore-all"' -o manager cmd/main.go

FROM gcr.io/distroless/base-debian13:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
COPY --from=builder --chown=65532:65532 /workspace/state/ ./state/

USER 65532:65532

ENV BW_SECRETS_MANAGER_STATE_PATH='/state'
ENV CGO_ENABLED=1

ENTRYPOINT ["/manager"]
