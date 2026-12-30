FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal
COPY media/prepare.c /prepare.c
RUN gcc -O2 -Wall -Werror -static -o /prepare-audio /prepare.c
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -mod=readonly -tags sqlite_omit_load_extension -ldflags="-s -w" -o /server ./cmd/server

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates=20250419+deb13u1 netcat-openbsd=1.229-1 ffmpeg=7:7.1.6-0+deb13u1 \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -o 10001 -g 10001 -m 0700 /data
COPY --from=build /server /usr/local/bin/connector
COPY --from=build /prepare-audio /usr/local/bin/prepare-audio
LABEL org.opencontainers.image.licenses="GPL-3.0-only" \
      org.opencontainers.image.source="https://github.com/mrahmadt/yana-whatsapp"
COPY LICENSE NOTICE README.md THIRD_PARTY_NOTICES.txt /usr/share/doc/yana-whatsapp/
COPY media/prepare.c /usr/share/doc/yana-whatsapp/media/
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/connector"]
