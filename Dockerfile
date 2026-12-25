FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /strandock ./cmd/strandock
FROM alpine:3.23
LABEL org.opencontainers.image.source="https://github.com/neuwcodebox/strandock"
RUN apk add --no-cache ca-certificates && mkdir -p /data /releases && chown -R 65532:65532 /data /releases
COPY --from=build /strandock /usr/local/bin/strandock
COPY releases/ /releases/
USER 65532:65532
VOLUME ["/data"]
EXPOSE 8080
ENV STRANDOCK_DATA=/data STRANDOCK_LISTEN=:8080 STRANDOCK_RELEASES=/releases
ENTRYPOINT ["/usr/local/bin/strandock"]
CMD ["server"]
