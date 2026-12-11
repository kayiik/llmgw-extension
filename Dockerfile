# syntax=docker/dockerfile:1@sha256:ecfaec9ed6d810b56388c508f4121597bfbba70d41a6dfeee4d8cad5f295fc32
ARG SOURCE_DATE_EPOCH=0

# Build stage
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown
ARG TARGETOS
ARG TARGETARCH
ARG SOURCE_DATE_EPOCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath \
    -ldflags="-s -w -X=github.com/kayiik/llmgw-extension/internal/buildinfo.Version=${VERSION} -X=github.com/kayiik/llmgw-extension/internal/buildinfo.Commit=${COMMIT} -X=github.com/kayiik/llmgw-extension/internal/buildinfo.BuildTime=${BUILD_TIME}" \
    -o /bin/llmgw-extension ./cmd/llmgw-extension

# Runtime stage
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /bin/llmgw-extension /llmgw-extension
COPY --from=builder /src/pkg/providers/antigravity_oauth_profile.LICENSE /licenses/antigravity-auth.LICENSE
COPY --from=builder /src/third_party/utls.LICENSE /licenses/utls.LICENSE

EXPOSE 18888

ENTRYPOINT ["/llmgw-extension"]
CMD ["-port", "18888", "-host", "0.0.0.0"]
