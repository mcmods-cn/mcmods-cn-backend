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
COPY cmd/stream-archive/ cmd/stream-archive/
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/mcmods-cn-backend . && \
    go build -trimpath -ldflags="-s -w" -o /out/db-initialize ./cmd/db-initialize && \
    install -d -m 1777 /out/tmp

FROM build AS archive-build
RUN --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/stream-archive ./cmd/stream-archive

FROM postgres@sha256:5a5a84b19854a9ffaa54082c166ff4ec27473a361e496e5ea167f298f2da9722 AS maintenance
USER root
RUN apt-get update && apt-get install -y --no-install-recommends python3-boto3 python3 ca-certificates && \
    rm -rf /var/lib/apt/lists/*
COPY --from=archive-build /out/db-initialize /out/stream-archive /app/
COPY deploy/backup/objects.py deploy/backup/archive.py /app/
ENV APP_ENV=production MCMODS_SKIP_DOTENV=true PGSSLMODE=verify-full HOME=/tmp
USER 65532:65532
ENTRYPOINT ["/usr/bin/python3", "-B", "/app/archive.py"]

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/mcmods-cn-backend /out/db-initialize /app/
COPY --from=build --chown=65532:65532 /out/tmp /tmp
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /usr/share/zoneinfo/Asia/Shanghai /usr/share/zoneinfo/Asia/Shanghai
ENV TMPDIR=/tmp TZ=Asia/Shanghai MCMODS_SKIP_DOTENV=true
EXPOSE 8080 9090
USER 65532:65532
ENTRYPOINT ["/app/mcmods-cn-backend"]
