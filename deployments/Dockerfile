# The build stage runs on the builder's platform and cross-compiles for the
# target (TARGETOS/TARGETARCH, set by BuildKit), so a multi-platform build
# needs no emulation. Both base digests are multi-platform indexes.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN export CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    && go build -trimpath -ldflags "-X github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo.Version=${VERSION}" -o /out/factoryd ./cmd/factoryd \
    && go build -trimpath -ldflags "-X github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo.Version=${VERSION}" -o /out/kfactory ./cmd/kfactory \
    && go build -trimpath -ldflags "-X github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo.Version=${VERSION}" -o /out/factory-worker ./cmd/factory-worker

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/factoryd /factoryd
COPY --from=build /out/kfactory /kfactory
COPY --from=build /out/factory-worker /factory-worker
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/factoryd"]
