FROM golang:1.23-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/ghostwire ./cmd/ghostwire

FROM alpine:3.20
RUN addgroup -S ghostwire \
	&& adduser -S -G ghostwire -h /data ghostwire \
	&& mkdir -p /data \
	&& chown ghostwire:ghostwire /data
COPY --from=build /out/ghostwire /usr/local/bin/ghostwire
USER ghostwire
WORKDIR /data
ENV GHOSTWIRE_DB=/data/ghostwire.db \
	GHOSTWIRE_LISTEN=:8080 \
	GHOSTWIRE_ADMIN=:9090
VOLUME /data
EXPOSE 8080 9090
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
	CMD wget -q -O /dev/null http://127.0.0.1:9090/healthz || exit 1
ENTRYPOINT ["ghostwire"]
CMD ["serve"]
