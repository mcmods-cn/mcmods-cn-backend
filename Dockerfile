FROM --platform=$BUILDPLATFORM golang:1.26.12-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=proxy_ca --mount=type=tmpfs,target=/run/go-trust \
    if [ -f /run/secrets/proxy_ca ]; then \
        cat /etc/ssl/certs/ca-certificates.crt /run/secrets/proxy_ca > /run/go-trust/ca-bundle.crt && \
        export SSL_CERT_FILE=/run/go-trust/ca-bundle.crt; \
    fi && \
    go mod download
COPY main.go ./
COPY internal/ internal/
COPY cmd/db-initialize/ cmd/db-initialize/
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/mcmods-cn-backend . && \
    go build -trimpath -ldflags="-s -w" -o /out/db-initialize ./cmd/db-initialize && \
    install -d -m 1777 /out/tmp

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/mcmods-cn-backend /out/db-initialize /app/
COPY --from=build --chown=65532:65532 /out/tmp /tmp
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /usr/share/zoneinfo/Asia/Shanghai /usr/share/zoneinfo/Asia/Shanghai
ENV TMPDIR=/tmp TZ=Asia/Shanghai MCMODS_SKIP_DOTENV=true
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/app/mcmods-cn-backend"]
