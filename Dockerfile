# Build stage: CGO is required by go-sqlite3.
FROM golang:1.27-bookworm AS build

RUN apt-get update \
    && apt-get install -y --no-install-recommends libsqlite3-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

ARG VERSION=dev
RUN CGO_ENABLED=1 go build -trimpath -tags libsqlite3 \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/blogfreely ./cmd/blogfreely

FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libsqlite3-0 tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --home-dir /data --shell /usr/sbin/nologin blogfreely

COPY --from=build /out/blogfreely /usr/local/bin/blogfreely

USER blogfreely
WORKDIR /data
VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["blogfreely"]
CMD ["serve", "-config", "/data/blogfreely.json"]
