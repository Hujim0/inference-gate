# Build-only Dockerfile. The scratch stage exports a binary; it is not the
# deployment image. Use BuildKit's local output to copy the executable out.
FROM --platform=$BUILDPLATFORM golang:1.27.3-alpine AS build

WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags='-s -w' -o /out/inference-gate ./cmd/inference-gate

FROM scratch AS artifact
COPY --from=build /out/inference-gate /inference-gate
