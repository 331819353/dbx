# 建置與執行皆優先使用本機已有的映像，可用建置參數覆寫。
ARG GO_IMAGE=docker.io/library/golang:1.26.11-bookworm
FROM ${GO_IMAGE} AS build
WORKDIR /src
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -o /out/ ./cmd/...

# 程式為靜態執行檔，只需從建置映像取得 TLS 根憑證。
FROM scratch AS mockiam
COPY --from=build /out/mockiam /mockiam
USER 65532:65532
ENTRYPOINT ["/mockiam"]

FROM scratch AS controller
COPY --from=build /out/controller /controller
ENTRYPOINT ["/controller"]

FROM scratch AS gateway
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/gateway /gateway
USER 65532:65532
ENTRYPOINT ["/gateway"]
